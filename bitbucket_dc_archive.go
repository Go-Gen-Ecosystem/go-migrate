// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"path"
	"sort"
	"strings"
)

const bitbucketDCTarBlock = 512

type bitbucketDCArchiveFile struct {
	name string
	data []byte
}

type bitbucketDCArchiveNode struct {
	directory bool
	explicit  bool
}

// Keep archive/tar responsible for all header, extension and size parsing.
// SQL payload reads are the only bytes excluded from the metadata/other budget.
type bitbucketDCArchiveReader struct {
	ctx          context.Context
	body         io.Reader
	bytes, other int64
	sql          bool
	limit        error
}

func (r *bitbucketDCArchiveReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if r.limit != nil {
		return 0, r.limit
	}
	remaining := bitbucketDCMaxArchiveBytes - r.bytes
	if !r.sql {
		remaining = min(remaining, maxGitTreeBytes-r.other)
	}
	if int64(len(p)) > remaining+1 {
		p = p[:int(remaining+1)]
	}
	n, err := r.body.Read(p)
	r.bytes += int64(n)
	if !r.sql {
		r.other += int64(n)
	}
	if r.bytes > bitbucketDCMaxArchiveBytes || r.other > maxGitTreeBytes {
		r.limit = bitbucketDCArchiveError("archive exceeds byte limits")
		return n, r.limit
	}
	if canceled := r.ctx.Err(); canceled != nil {
		return n, canceled
	}
	return n, err
}

func bitbucketDCArchiveError(reason string) error {
	return errors.New(bitbucketDCOrigin + ": " + reason)
}

func readBitbucketDCArchive(ctx context.Context, body io.Reader, commit, dir string, visit func(string, []byte) error) error {
	if ctx == nil || body == nil || visit == nil || !validGitObjectID(commit) || dir != "" && (!safeRepositoryPath(dir) || hiddenRepositoryPath(dir) || strings.ContainsAny(dir, "*[]")) {
		return bitbucketDCArchiveError("invalid archive input or selected directory")
	}
	r := &bitbucketDCArchiveReader{ctx: ctx, body: body}
	reader := tar.NewReader(r)
	var files []bitbucketDCArchiveFile
	nodes := make(map[string]bitbucketDCArchiveNode)
	var sqlBytes, nextHeader int64
	entries := 0
	commitSeen, selectedSeen := false, dir == ""
	for {
		header, err := reader.Next()
		if r.limit != nil {
			return r.limit
		}
		if errors.Is(err, io.EOF) {
			if err := verifyBitbucketDCEnd(r, nextHeader); err != nil {
				return err
			}
			break
		}
		if err != nil {
			return sourceReadError(r.ctx, err, bitbucketDCOrigin)
		}
		entries++
		if entries > maxGitTreeEntries {
			return bitbucketDCArchiveError("archive exceeds entry limits")
		}
		if header.Typeflag == tar.TypeXGlobalHeader {
			if commitSeen || entries != 1 || !safeRepositoryPath(header.Name) || len(header.PAXRecords) != 1 || !strings.EqualFold(header.PAXRecords["comment"], commit) {
				return bitbucketDCArchiveError("archive has no unique matching global commit header")
			}
			commitSeen = true
			nextHeader = bitbucketDCNextBlock(r.bytes)
			continue
		}
		if !commitSeen {
			return bitbucketDCArchiveError("archive is missing its global commit header")
		}
		if header.Typeflag != tar.TypeReg && header.Typeflag != tar.TypeDir || header.Linkname != "" || !bitbucketDCSafePAX(header.PAXRecords) {
			return bitbucketDCArchiveError("archive contains an unsupported entry or extension")
		}
		isDir := header.Typeflag == tar.TypeDir
		name, err := bitbucketDCArchivePath(header.Name, isDir)
		if err != nil {
			return err
		}
		if !bitbucketDCArchiveScope(name, dir, isDir) {
			return bitbucketDCArchiveError("archive contains an out-of-selected-directory entry")
		}
		if name == dir || dir != "" && strings.HasPrefix(name, dir+"/") {
			selectedSeen = true
		}
		if err := bitbucketDCRegisterNode(nodes, name, isDir); err != nil {
			return err
		}
		if header.Size < 0 || isDir && header.Size != 0 {
			return bitbucketDCArchiveError("archive has an invalid entry size")
		}
		selectedSQL := !isDir && !hiddenRepositoryPath(name) && strings.EqualFold(path.Ext(name), ".sql")
		if selectedSQL {
			if len(files) >= remoteMaxFiles || header.Size > remoteDefaultMaxBytes-sqlBytes {
				return bitbucketDCArchiveError("SQL catalog exceeds file or byte limits")
			}
			data := make([]byte, int(header.Size))
			r.sql = true
			_, err = io.ReadFull(reader, data)
			r.sql = false
			if err != nil {
				return sourceReadError(ctx, err, bitbucketDCOrigin)
			}
			sqlBytes += header.Size
			if dir != "" {
				name = strings.TrimPrefix(name, dir+"/")
			}
			files = append(files, bitbucketDCArchiveFile{name: name, data: data})
		} else {
			if header.Size > maxGitTreeBytes-r.other {
				return bitbucketDCArchiveError("archive exceeds non-SQL byte limits")
			}
			if _, err = io.Copy(io.Discard, reader); err != nil {
				return sourceReadError(ctx, err, bitbucketDCOrigin)
			}
		}
		if r.limit != nil {
			return r.limit
		}
		nextHeader = bitbucketDCNextBlock(r.bytes)
	}
	if !commitSeen || !selectedSeen {
		return bitbucketDCArchiveError("archive does not establish the selected commit and directory")
	}
	return visitBitbucketDCFiles(ctx, files, visit)
}

func verifyBitbucketDCEnd(r *bitbucketDCArchiveReader, nextHeader int64) error {
	// Go also accepts EOF with zero or one footer block. Every payload was
	// consumed, so this boundary excludes only the preceding alignment padding.
	if r.bytes-nextHeader != 2*bitbucketDCTarBlock {
		return bitbucketDCArchiveError("archive has an incomplete end marker")
	}
	// git archive pads its output to larger records than Go's two-block footer.
	// Accept complete zero blocks, but never hidden data, concatenated archives,
	// a partial alignment block, or an unread HTTP/body error after the footer.
	var padding [32 * 1024]byte
	for {
		n, err := r.Read(padding[:])
		if r.limit != nil {
			return r.limit
		}
		for _, b := range padding[:n] {
			if b != 0 {
				return bitbucketDCArchiveError("archive has nonzero data after its end marker")
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return sourceReadError(r.ctx, err, bitbucketDCOrigin)
		}
	}
	if r.bytes%bitbucketDCTarBlock != 0 {
		return bitbucketDCArchiveError("archive has a partial trailing block")
	}
	if err := r.ctx.Err(); err != nil {
		return err
	}
	return nil
}

func visitBitbucketDCFiles(ctx context.Context, files []bitbucketDCArchiveFile, visit func(string, []byte) error) error {
	sort.Slice(files, func(i, j int) bool { return remotePathLess(files[i].name, files[j].name) })
	for i, file := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := visit(file.name, file.data); err != nil {
			return err
		}
		files[i] = bitbucketDCArchiveFile{}
	}
	return nil
}

func bitbucketDCNextBlock(offset int64) int64 {
	return (offset + bitbucketDCTarBlock - 1) / bitbucketDCTarBlock * bitbucketDCTarBlock
}

func bitbucketDCArchivePath(name string, directory bool) (string, error) {
	if directory {
		name = strings.TrimSuffix(name, "/")
	}
	if name == strings.TrimSuffix(bitbucketDCPrefix, "/") && directory {
		return "", nil
	}
	relative, ok := strings.CutPrefix(name, bitbucketDCPrefix)
	if !ok || !safeRepositoryPath(relative) {
		return "", bitbucketDCArchiveError("archive contains an unsafe or unprefixed path")
	}
	return relative, nil
}

func bitbucketDCArchiveScope(name, dir string, directory bool) bool {
	if name == "" {
		return directory
	}
	if dir == "" || strings.HasPrefix(name, dir+"/") {
		return true
	}
	return directory && (name == dir || strings.HasPrefix(dir, name+"/"))
}

func bitbucketDCRegisterNode(nodes map[string]bitbucketDCArchiveNode, name string, directory bool) error {
	if old, exists := nodes[name]; exists && (old.explicit || !old.directory || !directory) {
		return bitbucketDCArchiveError("archive contains duplicate or conflicting paths")
	}
	if !bitbucketDCPutNode(nodes, name, bitbucketDCArchiveNode{directory: directory, explicit: true}) {
		return bitbucketDCArchiveError("archive exceeds path entry limits")
	}
	for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
		if old, exists := nodes[parent]; exists {
			if !old.directory {
				return bitbucketDCArchiveError("archive contains a file in a parent directory path")
			}
			return nil
		} else if !bitbucketDCPutNode(nodes, parent, bitbucketDCArchiveNode{directory: true}) {
			return bitbucketDCArchiveError("archive exceeds path entry limits")
		}
	}
	return nil
}

func bitbucketDCPutNode(nodes map[string]bitbucketDCArchiveNode, name string, node bitbucketDCArchiveNode) bool {
	if _, exists := nodes[name]; !exists && len(nodes) >= maxGitTreeEntries {
		return false
	}
	nodes[name] = node
	return true
}

func bitbucketDCSafePAX(records map[string]string) bool {
	for key := range records {
		switch key {
		case "path", "size", "mtime", "atime", "ctime", "uid", "gid", "uname", "gname":
		default:
			return false
		}
	}
	return true
}

// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strconv"
	"strings"
)

const objectMaxManifestBytes = 8 << 20

func validateObjectManifestIdentity(key, digest, origin string) ([sha256.Size]byte, error) {
	var hash [sha256.Size]byte
	if !fs.ValidPath(key) || key == "." || len(key) > 1024 || strings.ContainsAny(key, "\\%?#:\x00\r\n") {
		return hash, fmt.Errorf("%s: ManifestKey must be a safe relative object key", origin)
	}
	for component := range strings.SplitSeq(key, "/") {
		if strings.HasPrefix(component, ".") {
			return hash, fmt.Errorf("%s: ManifestKey must not contain hidden components", origin)
		}
	}
	if len(digest) != sha256.Size*2 {
		return hash, fmt.Errorf("%s: ManifestSHA256 must be a full SHA-256 hexadecimal digest", origin)
	}
	if _, err := hex.Decode(hash[:], []byte(digest)); err != nil {
		return hash, fmt.Errorf("%s: ManifestSHA256 must be a full SHA-256 hexadecimal digest", origin)
	}
	return hash, nil
}

func objectManifestPrefix(key string, entries []remoteEntry, origin string) (string, error) {
	prefix := ""
	if parent := path.Dir(key); parent != "." {
		prefix = parent + "/"
	}
	for _, entry := range entries {
		if len(prefix)+len(entry.file.Path) > 1024 {
			return "", fmt.Errorf("%s: SQL object key exceeds 1024 bytes", origin)
		}
	}
	return prefix, nil
}

// The caller closes the body. A nil length represents an unknown wire length.
func readObjectManifest(ctx context.Context, body io.Reader, length *int64, hash [sha256.Size]byte, origin string) ([]byte, error) {
	if length != nil && (*length < 0 || *length > objectMaxManifestBytes) {
		return nil, fmt.Errorf("%s: manifest exceeds metadata byte limit or has invalid size", origin)
	}
	data, err := io.ReadAll(io.LimitReader(body, objectMaxManifestBytes+1))
	if err != nil {
		return nil, sourceReadError(ctx, err, origin)
	}
	if len(data) > objectMaxManifestBytes {
		return nil, fmt.Errorf("%s: manifest exceeds metadata byte limit", origin)
	}
	if length != nil && *length != int64(len(data)) {
		return nil, fmt.Errorf("%s: manifest length does not match response", origin)
	}
	if sha256.Sum256(data) != hash {
		return nil, fmt.Errorf("%s: manifest SHA-256 does not match approved digest", origin)
	}
	return data, nil
}

func readVerifiedObject(ctx context.Context, body io.Reader, length int64, entry remoteEntry, origin string) ([]byte, error) {
	data, err := readExactBody(ctx, body, length, entry.file.Size, origin, "manifest")
	if err != nil {
		return nil, err
	}
	if sha256.Sum256(data) != entry.hash {
		return nil, fmt.Errorf("%s: SHA-256 does not match manifest", origin)
	}
	return data, nil
}

// Strict, bounded decoding distinguishes declared zero-byte files from missing
// sizes. Generation-aware stores also require an immutable per-object revision;
// S3's established three-field schema rejects that additional field.
func decodeObjectManifest(data []byte, origin string, requireGeneration bool) ([]RemoteFile, map[string]int64, error) {
	invalid := errors.New(origin + ": invalid or incomplete JSON manifest")
	d := json.NewDecoder(bytes.NewReader(data))
	opening, err := d.Token()
	if err != nil || opening != json.Delim('[') {
		return nil, nil, invalid
	}
	var files []RemoteFile
	var generations map[string]int64
	fields := 3
	if requireGeneration {
		generations = make(map[string]int64)
		fields++
	}
	for d.More() {
		if len(files) >= remoteMaxFiles {
			return nil, nil, fmt.Errorf("%s: manifest exceeds 10000 files", origin)
		}
		opening, err := d.Token()
		if err != nil || opening != json.Delim('{') {
			return nil, nil, invalid
		}
		var file RemoteFile
		var generation int64
		seen := make(map[string]bool, fields)
		for d.More() {
			key, err := d.Token()
			name, ok := key.(string)
			name = strings.ToLower(name)
			if err != nil || !ok || seen[name] {
				return nil, nil, invalid
			}
			seen[name] = true
			switch name {
			case "path":
				err = d.Decode(&file.Path)
			case "size":
				var size *int64
				err = d.Decode(&size)
				if size == nil {
					return nil, nil, invalid
				}
				file.Size = *size
			case "sha256":
				err = d.Decode(&file.SHA256)
			case "generation":
				if !requireGeneration {
					return nil, nil, invalid
				}
				var value string
				err = d.Decode(&value)
				if err == nil {
					generation, err = strconv.ParseInt(value, 10, 64)
				}
				if err != nil || generation <= 0 || strconv.FormatInt(generation, 10) != value {
					return nil, nil, invalid
				}
			default:
				return nil, nil, invalid
			}
			if err != nil {
				return nil, nil, invalid
			}
		}
		if closing, err := d.Token(); err != nil || closing != json.Delim('}') || len(seen) != fields {
			return nil, nil, invalid
		}
		files = append(files, file)
		if requireGeneration {
			generations[file.Path] = generation
		}
	}
	if closing, err := d.Token(); err != nil || closing != json.Delim(']') || len(files) == 0 {
		return nil, nil, invalid
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, nil, invalid
	}
	return files, generations, nil
}

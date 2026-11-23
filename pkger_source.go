// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
)

// WithPkger loads SQL through pkger.Walk and pkger.Open, accepted directly by
// generic inference without a pkger runtime dependency. dir must be a clean,
// slash-absolute pkger path such as "/migrations"; "/" selects the root. A single
// trailing slash is accepted. Relative paths, traversal, backslashes and module
// qualifiers are rejected in dir.
//
// The walker must report the selected root and its descendants with FileInfo.
// Both absolute and pkger's module-qualified callback paths are supported; only
// the selected component-boundary subtree is inspected. Hidden and non-SQL
// assets are not opened. Symlinks, special files and inconsistent trees fail.
// The adapter never returns SkipDir: pkger's memory walker can otherwise omit
// a sibling whose name starts with a skipped directory's name. Readdir and
// pkger.Dir.Open are not used.
//
// The normal SQL collector handles parsing, checksums and migration callbacks
// during New or Lint, in fs.WalkDir order. Each opened handle is closed even on
// failure. Execution uses the compiled catalog. The last SQL source option
// selects the source; compiled callbacks have no CLI source flag.
func WithPkger[F http.File](dir string, walk func(string, filepath.WalkFunc) error, open func(string) (F, error)) Option {
	var openFile func(string) (http.File, error)
	if open != nil {
		openFile = func(name string) (http.File, error) { return open(name) }
	}
	return withCatalogSource(context.Background(), pkgerSource{dir: dir, walkFiles: walk, open: openFile})
}

type pkgerSource struct {
	dir       string
	walkFiles func(string, filepath.WalkFunc) error
	open      func(string) (http.File, error)
}

type pkgerAsset struct {
	name, module string
	directory    bool
	size         int64
}

func (s pkgerSource) walk(_ context.Context, visit func(string, []byte, error) error) error {
	if s.walkFiles == nil || s.open == nil {
		return errors.New("pkger source: walk and open callbacks are required")
	}
	dir := s.dir
	if dir != "/" {
		dir = strings.TrimSuffix(dir, "/")
	}
	if !pkgerAbsolutePath(dir) {
		return fmt.Errorf("pkger source: invalid directory: %w", fs.ErrInvalid)
	}
	prefix := strings.TrimSuffix(dir, "/") + "/"
	records := make(map[string]pkgerAsset)
	err := s.walkFiles(dir, func(raw string, info os.FileInfo, walkErr error) error {
		module, name := pkgerCallbackPath(raw)
		if name != dir && !strings.HasPrefix(name, prefix) {
			return nil
		}
		if walkErr != nil {
			return walkErr
		}
		if !pkgerAbsolutePath(name) || module != "" && (!fs.ValidPath(module) || strings.ContainsAny(module, "\\:\x00\r\n")) || pkgerNil(info) {
			return fmt.Errorf("pkger source: invalid selected walk entry: %w", fs.ErrInvalid)
		}
		if _, exists := records[name]; exists {
			return fmt.Errorf("pkger source: duplicate selected walk entry: %w", fs.ErrInvalid)
		}
		if name != dir && info.Name() != path.Base(name) {
			return fmt.Errorf("pkger source: inconsistent selected entry name: %w", fs.ErrInvalid)
		}
		// pkger's memory directories can have IsDir=true with only permission
		// bits in Mode. IsDir is authoritative for that supported representation.
		typeBits := info.Mode().Type()
		if typeBits != 0 && typeBits != fs.ModeDir || typeBits == fs.ModeDir && !info.IsDir() || !info.IsDir() && info.Size() < 0 {
			return fmt.Errorf("pkger source: symlinks, special files or invalid metadata: %w", fs.ErrInvalid)
		}
		records[name] = pkgerAsset{name: name, module: module, directory: info.IsDir(), size: info.Size()}
		return nil
	})
	if err != nil {
		return err
	}
	root, found := records[dir]
	if !found {
		return fmt.Errorf("pkger source: directory %q: %w", dir, fs.ErrNotExist)
	}
	if !root.directory {
		return fmt.Errorf("pkger source: selected root is not a directory: %w", fs.ErrInvalid)
	}
	var files []pkgerAsset
	for name, record := range records {
		if record.module != root.module {
			return fmt.Errorf("pkger source: selected entries cross module boundaries: %w", fs.ErrInvalid)
		}
		if name == dir {
			continue
		}
		parent, exists := records[path.Dir(name)]
		if !exists || !parent.directory {
			return fmt.Errorf("pkger source: selected entry has no directory parent: %w", fs.ErrInvalid)
		}
		relative := strings.TrimPrefix(name, prefix)
		if record.directory || hiddenRepositoryPath(relative) || !strings.EqualFold(path.Ext(relative), ".sql") {
			continue
		}
		files = append(files, record)
	}
	sort.Slice(files, func(i, j int) bool { return remotePathLess(files[i].name, files[j].name) })
	for _, file := range files {
		data, readErr := s.read(file)
		relative := strings.TrimPrefix(file.name, prefix)
		if err := visit(relative, data, readErr); err != nil {
			return err
		}
	}
	return nil
}

func pkgerAbsolutePath(name string) bool {
	return path.IsAbs(name) && path.Clean(name) == name && !strings.ContainsAny(name, "\\:\x00\r\n") && (name == "/" || fs.ValidPath(strings.TrimPrefix(name, "/")))
}

func pkgerCallbackPath(name string) (module, absolute string) {
	if prefix, suffix, qualified := strings.Cut(name, ":"); qualified && !strings.HasPrefix(name, "/") && strings.HasPrefix(suffix, "/") {
		return prefix, suffix
	}
	return "", name
}

func pkgerNil(value any) bool {
	if value == nil {
		return true
	}
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	}
	return false
}

func (s pkgerSource) read(asset pkgerAsset) (data []byte, err error) {
	// Open only the canonical absolute path below the caller's root. A module
	// qualifier from enumeration is never allowed to change opening authority.
	f, err := s.open(asset.name)
	if err != nil {
		if !pkgerNil(f) {
			err = errors.Join(err, f.Close())
		}
		return nil, err
	}
	if pkgerNil(f) {
		return nil, fmt.Errorf("pkger source: open returned no file: %w", fs.ErrInvalid)
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if pkgerNil(info) || info.IsDir() || info.Mode().Type() != 0 || info.Size() < 0 || info.Size() != asset.size {
		return nil, fmt.Errorf("pkger source: opened file metadata differs from walk: %w", fs.ErrInvalid)
	}
	// pkger v0.17.1 memory files report a read error for empty data instead of
	// EOF. Honor their known zero length so the normal SQL parser sees empty SQL.
	if info.Size() == 0 {
		return []byte{}, nil
	}
	data, err = io.ReadAll(f)
	if err == nil && int64(len(data)) != asset.size {
		return nil, fmt.Errorf("pkger source: file length differs from walk: %w", fs.ErrInvalid)
	}
	return data, err
}

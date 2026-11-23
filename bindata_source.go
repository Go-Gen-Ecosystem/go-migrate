// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
)

// WithGoBindata loads SQL from callbacks compatible with generated go-bindata
// AssetNames and Asset functions, without a go-bindata runtime dependency.
// dir is a slash-separated bundle directory; empty or "." selects the root.
// Names must use io/fs relative-path rules. Backslashes are rejected because
// generated Asset functions canonicalize them to slashes. Only descendants of
// dir are inspected, and hidden paths and non-SQL files are never passed to asset.
// A nonempty missing directory fails, even when the bundle contains other SQL.
//
// The callbacks run during New or Lint, in local fs.WalkDir component order.
// The returned asset-name slice is never modified. Migration parsing, callback
// SQL, checksums and read errors use the same collector as WithFS. Subsequent
// execution uses the compiled catalog. The last SQL source option selects the
// source; compiled Go callbacks have no CLI source URL or flag.
func WithGoBindata(dir string, assetNames func() []string, asset func(string) ([]byte, error)) Option {
	return withCatalogSource(context.Background(), bindataSource{dir: dir, names: assetNames, asset: asset})
}

type bindataSource struct {
	dir   string
	names func() []string
	asset func(string) ([]byte, error)
}

func (s bindataSource) walk(_ context.Context, visit func(string, []byte, error) error) error {
	if s.names == nil || s.asset == nil {
		return errors.New("go-bindata source: assetNames and asset callbacks are required")
	}
	dir := s.dir
	if dir == "." {
		dir = ""
	}
	if dir != "" && (!fs.ValidPath(dir) || strings.Contains(dir, "\\")) {
		return fmt.Errorf("go-bindata source: invalid directory: %w", fs.ErrInvalid)
	}
	prefix := ""
	if dir != "" {
		prefix = dir + "/"
	}
	// Keep a private list; generated bundles can return a shared names slice.
	names := make(map[string]bool)
	var selected []string
	found := dir == ""
	directoryIsFile := false
	for _, fullName := range s.names() {
		name := fullName
		if prefix != "" {
			if fullName == dir {
				directoryIsFile = true
				continue
			}
			var selectedDir bool
			name, selectedDir = strings.CutPrefix(fullName, prefix)
			if !selectedDir {
				continue
			}
		}
		found = true
		if !fs.ValidPath(fullName) || fullName == "." || strings.Contains(fullName, "\\") || !fs.ValidPath(name) || name == "." {
			return fmt.Errorf("go-bindata source: invalid selected asset path: %w", fs.ErrInvalid)
		}
		if names[name] {
			return fmt.Errorf("go-bindata source: duplicate selected asset path: %w", fs.ErrInvalid)
		}
		names[name] = true
		if hiddenRepositoryPath(name) || !strings.EqualFold(path.Ext(name), ".sql") {
			continue
		}
		selected = append(selected, name)
	}
	if !found {
		return fmt.Errorf("go-bindata source: directory %q: %w", dir, fs.ErrNotExist)
	}
	if directoryIsFile {
		return fmt.Errorf("go-bindata source: selected directory is also an asset file: %w", fs.ErrInvalid)
	}
	for name := range names {
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if names[parent] {
				return fmt.Errorf("go-bindata source: selected file/directory collision: %w", fs.ErrInvalid)
			}
		}
	}
	sort.Slice(selected, func(i, j int) bool { return remotePathLess(selected[i], selected[j]) })
	for _, name := range selected {
		data, err := s.asset(prefix + name)
		if err := visit(name, data, err); err != nil {
			return err
		}
	}
	return nil
}

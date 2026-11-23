// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package nativecatalog reads versioned file pairs for native schema compilers.
package nativecatalog

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
)

const (
	// MaxFiles bounds the number of source files, including both directions.
	MaxFiles = 10000
	// MaxFileBytes bounds one statement before its dialect compiler runs.
	MaxFileBytes    = 64 << 10
	maxCatalogBytes = 64 << 20
)

var basename = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)*)_(.+)\.(?i:(up|down))$`)

// Pair holds the compiled directions and their original paths. DownFile is
// empty when the migration is irreversible.
type Pair[T any] struct {
	Version, Description, UpFile, DownFile string
	Up, Down                               T
	stem                                   string
}

// Load compiles each regular migration file as it is read. Sorting, pairing
// and input limits are shared by the native SQL, CQL and Cypher profiles.
// Compiler errors retain the source path and their original identity.
func Load[T any](fsys fs.FS, ext string, compile func([]byte) (T, error)) ([]*Pair[T], error) {
	if fsys == nil || compile == nil || (ext != ".cypher" && ext != ".cql" && ext != ".sql") {
		return nil, migrate.ErrInvalidArgument
	}
	var pairs []*Pair[T]
	index := make(map[string]*Pair[T])
	remaining := maxCatalogBytes
	files := 0
	err := fs.WalkDir(fsys, ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if name != "." && strings.HasPrefix(entry.Name(), ".") {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		fileExt := strings.ToLower(path.Ext(name))
		if fileExt != ext {
			switch fileExt {
			case ".sql", ".json", ".cql", ".cypher":
				return fmt.Errorf("%s: expected %s migrations: %w", name, ext, migrate.ErrInvalidArgument)
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("%s: migration must be a regular file: %w", name, migrate.ErrInvalidArgument)
		}
		file, err := parseName(name, ext)
		if err != nil {
			return err
		}
		pair := index[file.version]
		if pair == nil {
			pair = &Pair[T]{Version: file.version, Description: file.description, stem: file.stem}
			index[file.version] = pair
			pairs = append(pairs, pair)
		}
		if pair.stem != file.stem || (file.up && pair.UpFile != "") || (!file.up && pair.DownFile != "") {
			return fmt.Errorf("%s: conflicting files for version %s: %w", name, file.version, migrate.ErrDuplicateVersion)
		}
		files++
		if files > MaxFiles {
			return fmt.Errorf("%s: catalog file limit exceeded: %w", name, migrate.ErrInvalidArgument)
		}
		data, err := readFile(fsys, name, remaining)
		if err != nil {
			return err
		}
		remaining -= len(data)
		statement, err := compile(data)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if file.up {
			pair.UpFile, pair.Up = name, statement
		} else {
			pair.DownFile, pair.Down = name, statement
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, pair := range pairs {
		if pair.UpFile == "" {
			return nil, fmt.Errorf("%s: %w", pair.DownFile, migrate.ErrMissingUp)
		}
	}
	slices.SortFunc(pairs, func(a, b *Pair[T]) int { return source.Compare(a.Version, b.Version) })
	return pairs, nil
}

type fileName struct {
	version, description, stem string
	up                         bool
}

func parseName(name, ext string) (fileName, error) {
	short := path.Base(name)
	match := basename.FindStringSubmatch(short[:len(short)-len(ext)])
	if match == nil || len(match[1]) > 128 {
		return fileName{}, fmt.Errorf("%s: expected <version>_<description>.up%s or .down%s: %w", name, ext, ext, migrate.ErrBadFileName)
	}
	description := strings.TrimSpace(strings.ReplaceAll(match[2], "_", " "))
	if description == "" {
		return fileName{}, fmt.Errorf("%s: empty description: %w", name, migrate.ErrBadFileName)
	}
	return fileName{
		version:     source.Canonical(match[1]),
		description: description,
		stem:        name[:len(name)-len(ext)-len(match[3])-1],
		up:          strings.EqualFold(match[3], "up"),
	}, nil
}

func readFile(fsys fs.FS, name string, remaining int) (data []byte, err error) {
	file, err := fsys.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	limit := min(MaxFileBytes, remaining)
	data, err = io.ReadAll(io.LimitReader(file, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, fmt.Errorf("%s: migration input size limit exceeded: %w", name, migrate.ErrInvalidArgument)
	}
	return data, nil
}

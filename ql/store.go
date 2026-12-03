// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package ql

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/go-gen-ecosystem/go-migrate/internal/localdbpath"
	engine "modernc.org/ql"
)

type sharedStore struct {
	db       *engine.DB
	file     *os.File
	identity os.FileInfo
	path     string
	gate     chan struct{}
	refs     int
	poisoned atomic.Bool
}

var stores = struct {
	sync.Mutex
	files map[string]*sharedStore
}{files: make(map[string]*sharedStore)}

func storeKey(path string) string {
	return filepath.Clean(path)
}

func acquireStore(ctx context.Context, filename string, create bool) (*sharedStore, error) {
	path, ok := localdbpath.Resolve(filename)
	if !ok {
		return nil, ErrConfig
	}
	// Resolve parent aliases once. A final symlink is rejected rather than
	// permitting its target to change independently of this reviewed filename.
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return nil, dbError(ctx, err)
	}
	path = filepath.Join(parent, filepath.Base(path))
	if path, ok = localdbpath.Resolve(path); !ok {
		return nil, ErrConfig
	}
	key := storeKey(path)
	stores.Lock()
	defer stores.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s := stores.files[key]; s != nil {
		if s.poisoned.Load() {
			return nil, ErrDatabase
		}
		if err := s.verifyFile(); err != nil {
			return nil, err
		}
		s.refs++
		return s, nil
	}
	var before os.FileInfo
	if before, err = os.Lstat(path); err == nil {
		if !before.Mode().IsRegular() || before.Size() == 0 {
			return nil, ErrConfig
		}
		if err := exactBasename(ctx, path); err != nil {
			return nil, err
		}
		// Parent-directory aliases may have different spelling on an
		// insensitive filesystem. Coalesce by the actual open file identity.
		for _, s := range stores.files {
			if os.SameFile(before, s.identity) {
				if s.poisoned.Load() {
					return nil, ErrDatabase
				}
				if err := s.verifyFile(); err != nil {
					return nil, err
				}
				s.refs++
				return s, nil
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) || !create {
		return nil, dbError(ctx, err)
	}
	file, err := os.OpenFile(path, localOpenFlags(), 0600)
	created := false
	if errors.Is(err, os.ErrNotExist) && create {
		file, err = os.OpenFile(path, localOpenFlags()|os.O_CREATE|os.O_EXCL, 0600)
		created = err == nil
	}
	if err != nil {
		return nil, dbError(ctx, err)
	}
	owned := false
	defer func() {
		if !owned {
			_ = file.Close()
		}
	}()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || before != nil && !os.SameFile(before, info) {
		return nil, ErrConfig
	}
	if ok, err := singleLink(file, info); err != nil || !ok {
		return nil, ErrConfig
	}
	if info.Size() == 0 && !created {
		return nil, ErrConfig
	}
	if !created {
		var header [16]byte
		if _, err := file.ReadAt(header[:], 0); err != nil {
			return nil, dbError(ctx, err)
		}
		if bytes.Equal(header[:4], []byte("\x61\xdbql")) {
			return nil, ErrUnsupportedFormat
		}
		if !bytes.Equal(header[:4], []byte("\x60\xdbql")) {
			return nil, ErrConfig
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Format2's interrupted precommit WAL is not recoverable on the pinned
	// upstream release. Reject it before upstream can touch its WAL or locks.
	// All individual history records stay below format1's ~64KiB record bound.
	db, err := engine.OpenFile(path, &engine.Options{OSFile: file, CanCreate: created, FileFormat: 1})
	if err != nil {
		return nil, dbError(ctx, err)
	}
	if err := ctx.Err(); err != nil {
		_ = db.Close()
		return nil, dbError(ctx, err)
	}
	info, err = file.Stat()
	if err != nil {
		_ = db.Close()
		return nil, dbError(ctx, err)
	}
	s := &sharedStore{db: db, file: file, identity: info, path: path, gate: make(chan struct{}, 1), refs: 1}
	if err := s.verifyFile(); err != nil {
		_ = db.Close()
		return nil, err
	}
	stores.files[key] = s
	owned = true
	return s, nil
}

func exactBasename(ctx context.Context, path string) error {
	directory, err := os.Open(filepath.Dir(path))
	if err != nil {
		return dbError(ctx, err)
	}
	defer func() { _ = directory.Close() }()
	want := filepath.Base(path)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		names, err := directory.Readdirnames(256)
		for _, name := range names {
			if name == want {
				return nil
			}
		}
		if err == io.EOF {
			return ErrConfig
		}
		if err != nil {
			return dbError(ctx, err)
		}
	}
}

func (s *sharedStore) verifyFile() error {
	info, err := os.Lstat(s.path)
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(s.identity, info) {
		return ErrConfig
	}
	fdInfo, err := s.file.Stat()
	if err != nil || !os.SameFile(info, fdInfo) {
		return ErrConfig
	}
	if ok, err := singleLink(s.file, fdInfo); err != nil || !ok {
		return ErrConfig
	}
	return nil
}

func releaseStore(s *sharedStore) error {
	stores.Lock()
	defer stores.Unlock()
	s.refs--
	if s.refs != 0 {
		return nil
	}
	err := s.db.Close()
	if err != nil {
		s.poisoned.Store(true)
		return ErrDatabase
	}
	delete(stores.files, storeKey(s.path))
	_ = s.file.Close() // upstream owns this descriptor after successful OpenFile
	return nil
}

type nativeTx struct {
	ctx    context.Context
	store  *sharedStore
	native *engine.TCtx
	dirty  bool
}

func (t *nativeTx) run(query string, args ...any) ([]engine.Recordset, error) {
	if err := t.ctx.Err(); err != nil {
		return nil, err
	}
	rows, _, err := t.store.db.Run(t.native, query, args...)
	if err != nil {
		return nil, dbError(t.ctx, err)
	}
	if err := t.ctx.Err(); err != nil {
		return nil, err
	}
	return rows, nil
}

func (t *nativeTx) exec(query string, args ...any) error {
	t.dirty = true
	_, err := t.run(query, args...)
	return err
}

func (t *nativeTx) each(query string, args []any, consume func([]any) error) error {
	sets, err := t.run(query, args...)
	if err != nil {
		return err
	}
	if len(sets) != 1 {
		return ErrControlState
	}
	err = sets[0].Do(false, func(row []any) (bool, error) {
		if err := t.ctx.Err(); err != nil {
			return false, err
		}
		if err := consume(row); err != nil {
			return false, err
		}
		return true, nil
	})
	if err != nil {
		if errors.Is(err, ErrControlState) || errors.Is(err, ErrEvidence) {
			return err
		}
		return dbError(t.ctx, err)
	}
	return nil
}

func (t *nativeTx) rows(query string, args ...any) ([][]any, error) {
	var rows [][]any
	err := t.each(query, args, func(row []any) error {
		if len(rows) >= 1024 {
			return ErrControlState
		}
		rows = append(rows, append([]any(nil), row...))
		return nil
	})
	return rows, err
}

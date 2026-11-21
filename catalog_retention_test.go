// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

import (
	"database/sql"
	"fmt"
	"io/fs"
	"runtime"
	"testing"
	"testing/fstest"
	"weak"
)

// Each ReadFile returns a fresh, non-tiny allocation. MapFS supplies only
// directory metadata, so the fixture itself cannot retain the returned bytes.
type retentionFS struct {
	fstest.MapFS
	first     weak.Pointer[byte]
	reads     int
	collected bool
}

var _ fs.ReadFileFS = (*retentionFS)(nil)

func (f *retentionFS) ReadFile(name string) ([]byte, error) {
	if _, ok := f.MapFS[name]; !ok {
		return nil, &fs.PathError{Op: "read", Path: name, Err: fs.ErrNotExist}
	}
	f.reads++
	if f.reads == 3 {
		// Discovery is still in progress. A complete earlier migration must
		// no longer keep its original raw input allocation alive.
		runtime.GC()
		f.collected = f.first.Value() == nil
	}
	raw := make([]byte, 64<<10)
	for i := range raw {
		raw[i] = ' '
	}
	copy(raw, "SELECT 1;\n")
	if f.reads == 1 {
		f.first = weak.Make(&raw[0])
	}
	return raw, nil
}

func TestNewReleasesRawSourceBeforeDiscoveryCompletes(t *testing.T) {
	fsys := &retentionFS{MapFS: fstest.MapFS{
		"001_first.sql":  &fstest.MapFile{},
		"002_second.sql": &fstest.MapFile{},
		"003_third.sql":  &fstest.MapFile{},
	}}
	// New only builds the catalogue; no database connection is needed.
	m, err := New(new(sql.DB), "sqlite", WithFS(fsys), WithInstalledBy("retention-test"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if fsys.reads != 3 {
		t.Fatalf("fixture read %d files, want 3", fsys.reads)
	}
	migrations := m.Migrations()
	if len(migrations) != 3 {
		t.Fatalf("catalogue has %d migrations, want 3", len(migrations))
	}
	for i, migration := range migrations {
		if migration.Version != fmt.Sprint(i+1) || len(migration.Checksum) != 64 {
			t.Fatalf("invalid catalogue migration %d: %+v", i, migration)
		}
	}
	if !fsys.collected {
		t.Fatal("New retained the first raw source buffer while discovering the third file")
	}
}

// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

import (
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestPkgerMatchesLocalCatalogAndExecution(t *testing.T) {
	localFS := files(
		"1_first.sql", "-- +migrate Up\nCREATE TABLE pkger_items (id INTEGER);\n-- +migrate Down\nDROP TABLE pkger_items;",
		"a/2_second.sql", "INSERT INTO pkger_items VALUES (2);",
		"ab/10_third.sql", "INSERT INTO pkger_items VALUES (10);",
		"afterMigrate.sql", "INSERT INTO pkger_items VALUES (20);",
	)
	bundleDir := t.TempDir()
	for name, file := range localFS {
		pkgerWriteFile(t, bundleDir, "migrations/"+name, file.Data)
	}
	for _, name := range []string{"migrations/.hidden/99_bad.sql", "migrations/.99_bad.sql", "migrations-old/99_bad.sql", "migrations/readme.txt"} {
		pkgerWriteFile(t, bundleDir, name, []byte("not migration SQL"))
	}
	var opened []string
	var handles []*os.File
	open := func(name string) (*os.File, error) {
		opened = append(opened, name)
		file, err := os.Open(filepath.Join(bundleDir, filepath.FromSlash(strings.TrimPrefix(name, "/"))))
		if err == nil {
			handles = append(handles, file)
		}
		return file, err
	}
	walk := func(_ string, visit filepath.WalkFunc) error {
		return filepath.Walk(bundleDir, func(full string, info fs.FileInfo, err error) error {
			rel, relativeErr := filepath.Rel(bundleDir, full)
			if relativeErr != nil {
				return relativeErr
			}
			name := "/" + filepath.ToSlash(rel)
			if rel == "." {
				name = "/"
			}
			visitErr := visit(name, info, err)
			if errors.Is(visitErr, filepath.SkipDir) {
				return fmt.Errorf("adapter returned SkipDir for %s", name)
			}
			return visitErr
		})
	}
	db := openDB(t)
	local := newM(t, db, localFS)
	packaged, err := New(db, "sqlite", WithPkger("/migrations", walk, open))
	if err != nil {
		t.Fatal(err)
	}
	wantOpened := []string{"/migrations/1_first.sql", "/migrations/a/2_second.sql", "/migrations/ab/10_third.sql", "/migrations/afterMigrate.sql"}
	if !reflect.DeepEqual(opened, wantOpened) {
		t.Fatalf("pkger opened=%v, want %v", opened, wantOpened)
	}
	for _, file := range handles {
		if file.Fd() != ^uintptr(0) {
			t.Fatalf("unclosed handle %s", file.Name())
		}
	}
	if !reflect.DeepEqual(packaged.Migrations(), local.Migrations()) {
		t.Fatalf("pkger catalog=%+v, local=%+v", packaged.Migrations(), local.Migrations())
	}
	plan, id, err := packaged.PlanWithID(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	localPlan, localID, err := local.PlanWithID(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(plan, localPlan) || id != localID {
		t.Fatalf("pkger plan/id=%v/%s, local=%v/%s", plan, id, localPlan, localID)
	}
	result, err := packaged.Up(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	eq(t, versions(result), []string{"1", "2", "10"})
	var sum int
	if err := db.QueryRowContext(t.Context(), "SELECT SUM(id) FROM pkger_items").Scan(&sum); err != nil || sum != 32 {
		t.Fatalf("migration/callback execution=%d, %v", sum, err)
	}
	if !reflect.DeepEqual(opened, wantOpened) {
		t.Fatal("execution reopened packaged files")
	}
}

func pkgerWriteFile(t *testing.T, root, name string, body []byte) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, body, 0o600); err != nil {
		t.Fatal(err)
	}
}

type pkgerTrackedFile struct {
	http.File
	readErr, statErr, closeErr error
	body                       *strings.Reader
	closed                     *int
}

func (f *pkgerTrackedFile) Stat() (fs.FileInfo, error) {
	if f.statErr != nil {
		return nil, f.statErr
	}
	return f.File.Stat()
}

func (f *pkgerTrackedFile) Read(p []byte) (int, error) {
	if f.readErr != nil {
		return 0, f.readErr
	}
	if f.body != nil {
		return f.body.Read(p)
	}
	return f.File.Read(p)
}
func (f *pkgerTrackedFile) Close() error {
	(*f.closed)++
	err := f.File.Close()
	if f.closeErr != nil {
		return f.closeErr
	}
	return err
}

func TestPkgerErrorsCloseAllOpenedHandles(t *testing.T) {
	failure := errors.New("pkger fixture failure")
	for _, mode := range []string{"read", "stat", "walk", "close", "empty SQL", "short body", "long body"} {
		t.Run(mode, func(t *testing.T) {
			fsys := files("1_a.sql", "SELECT 1;")
			if mode == "empty SQL" {
				fsys = files("1_a.sql", "")
			}
			base := http.FS(fsys)
			walk := func(_ string, visit filepath.WalkFunc) error {
				rootInfo, err := fs.Stat(fsys, ".")
				if err != nil {
					return err
				}
				if err := visit("/", rootInfo, nil); err != nil {
					return err
				}
				info, err := fs.Stat(fsys, "1_a.sql")
				if err != nil {
					return err
				}
				if err := visit("/1_a.sql", info, nil); err != nil {
					return err
				}
				if mode == "walk" {
					return failure
				}
				return nil
			}
			opened, closed := 0, 0
			open := func(name string) (http.File, error) {
				file, err := base.Open(name)
				if err != nil {
					return nil, err
				}
				opened++
				tracked := &pkgerTrackedFile{File: file, closed: &closed}
				if mode == "read" {
					tracked.readErr = failure
				}
				if mode == "stat" {
					tracked.statErr = failure
				}
				if mode == "empty SQL" {
					tracked.readErr = errors.New("empty pkger file must not be read")
				}
				if mode == "close" {
					tracked.closeErr = failure
				}
				if mode == "short body" {
					tracked.body = strings.NewReader("SELECT 1")
				}
				if mode == "long body" {
					tracked.body = strings.NewReader("SELECT 1; ")
				}
				return tracked, nil
			}
			_, err := New(openDB(t), "sqlite", WithPkger("/", walk, open))
			wantErr := failure
			if mode == "empty SQL" {
				wantErr = ErrEmptyUp
			}
			if mode == "short body" || mode == "long body" {
				wantErr = fs.ErrInvalid
			}
			if !errors.Is(err, wantErr) || closed != opened {
				t.Fatalf("error=%v opened=%d closed=%d", err, opened, closed)
			}
			if mode != "walk" && opened == 0 {
				t.Fatal("failure fixture did not open its file")
			}
		})
	}
}

func TestPkgerRootAndSourceSelection(t *testing.T) {
	fsys := files("1_packaged.sql", "SELECT 1;")
	base := http.FS(fsys)
	walkCalls, opens := 0, 0
	walk := func(_ string, visit filepath.WalkFunc) error {
		walkCalls++
		rootInfo, err := fs.Stat(fsys, ".")
		if err != nil {
			return err
		}
		if err := visit("/", rootInfo, nil); err != nil {
			return err
		}
		info, err := fs.Stat(fsys, "1_packaged.sql")
		if err != nil {
			return err
		}
		return visit("/1_packaged.sql", info, nil)
	}
	open := func(name string) (http.File, error) { opens++; return base.Open(name) }
	option := WithPkger("/", walk, open)
	local := WithFS(files("2_local.sql", "SELECT 2;"))
	m, err := New(openDB(t), "sqlite", option, local)
	if err != nil || walkCalls != 0 || opens != 0 {
		t.Fatalf("overridden pkger error=%v walks=%d opens=%d", err, walkCalls, opens)
	}
	if got := m.Migrations(); len(got) != 1 || got[0].Version != "2" {
		t.Fatalf("local selection=%+v", got)
	}
	m, err = New(openDB(t), "sqlite", local, option)
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Migrations(); len(got) != 1 || got[0].Version != "1" {
		t.Fatalf("root pkger selection=%+v", got)
	}
	if _, err := New(openDB(t), "sqlite", WithPkger[http.File]("/", nil, nil), local); err != nil {
		t.Fatalf("overridden invalid callbacks failed: %v", err)
	}
	if _, err := New(openDB(t), "sqlite", WithPkger[http.File]("/", nil, nil)); err == nil {
		t.Fatal("selected nil pkger callbacks were accepted")
	}
}

type pkgerModeInfo struct {
	fs.FileInfo
	mode fs.FileMode
}

type pkgerDirectoryInfo struct{ fs.FileInfo }

func (i pkgerDirectoryInfo) Mode() fs.FileMode { return 0o755 }

func (i pkgerModeInfo) Mode() fs.FileMode { return i.mode }
func (i pkgerModeInfo) IsDir() bool       { return i.mode.IsDir() }

func TestPkgerRejectsUnsafeSelectedEntries(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode fs.FileMode
	}{
		{name: "/migrations/../1_escape.sql"}, {name: `/migrations/sub\1_escape.sql`},
		{name: "other.example/module:/migrations/1_other.sql"},
		{name: "/migrations/1_link.sql", mode: fs.ModeSymlink}, {name: "/migrations/1_pipe.sql", mode: fs.ModeNamedPipe},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leaf := path.Base(tc.name)
			fsys := files(leaf, "SELECT 1;")
			info, err := fs.Stat(fsys, leaf)
			if err != nil {
				t.Fatal(err)
			}
			opened := 0
			walk := func(_ string, visit filepath.WalkFunc) error {
				rootInfo, err := fs.Stat(fsys, ".")
				if err != nil {
					return err
				}
				if err := visit("/migrations", rootInfo, nil); err != nil {
					return err
				}
				return visit(tc.name, pkgerModeInfo{FileInfo: info, mode: tc.mode}, nil)
			}
			open := func(string) (http.File, error) { opened++; return nil, fs.ErrNotExist }
			if _, err := New(openDB(t), "sqlite", WithPkger("/migrations", walk, open)); err == nil {
				t.Fatal("unsafe selected entry was accepted")
			}
			if opened != 0 {
				t.Fatalf("unsafe entry reached opener %d times", opened)
			}
		})
	}
}

func TestPkgerInvalidDirectoryDoesNotWalkOrOpen(t *testing.T) {
	for _, dir := range []string{"", ".", "migrations", "example.com/project:/migrations", "/migrations/../escape", "/migrations//nested", `/migrations\nested`} {
		t.Run(dir, func(t *testing.T) {
			walks, opens := 0, 0
			walk := func(string, filepath.WalkFunc) error { walks++; return nil }
			open := func(string) (http.File, error) { opens++; return nil, fs.ErrNotExist }
			_, err := New(openDB(t), "sqlite", WithPkger(dir, walk, open))
			if err == nil || walks != 0 || opens != 0 {
				t.Fatalf("invalid directory error=%v walks=%d opens=%d", err, walks, opens)
			}
		})
	}
}

func TestPkgerMissingDirectoryDoesNotOpen(t *testing.T) {
	rootInfo, err := fs.Stat(files(), ".")
	if err != nil {
		t.Fatal(err)
	}
	walk := func(_ string, visit filepath.WalkFunc) error { return visit("/", rootInfo, nil) }
	opens := 0
	open := func(string) (http.File, error) { opens++; return nil, fs.ErrNotExist }
	_, err = New(openDB(t), "sqlite", WithPkger("/missing", walk, open))
	if !errors.Is(err, fs.ErrNotExist) || opens != 0 {
		t.Fatalf("missing directory error=%v opens=%d", err, opens)
	}
}

func TestPkgerModuleQualifiedWalkKeepsSiblingsInScope(t *testing.T) {
	const module = "example.com/application:"
	fsys := files("a/1_a.sql", "SELECT 1;", "ab/2_ab.sql", "SELECT 2;")
	walk := func(root string, visit filepath.WalkFunc) error {
		if root != "/migrations" {
			return fmt.Errorf("unexpected walk root: %s", root)
		}
		for _, relative := range []string{".", "ab", "ab/2_ab.sql", "a", "a/1_a.sql"} {
			info, err := fs.Stat(fsys, relative)
			if err != nil {
				return err
			}
			// Actual pkger memory directories report IsDir=true with only
			// permission bits in Mode, rather than setting fs.ModeDir.
			if info.IsDir() {
				info = pkgerDirectoryInfo{FileInfo: info}
			}
			name := module + "/migrations"
			if relative != "." {
				name += "/" + relative
			}
			if err := visit(name, info, nil); err != nil {
				return err
			}
		}
		// The caller's walk can report unrelated modules and prefix siblings;
		// their metadata/errors must not affect the selected directory.
		return visit("other.example/module:/migrations-old/99_bad.sql", nil, fs.ErrPermission)
	}
	base := http.FS(fsys)
	var opened []string
	open := func(name string) (http.File, error) {
		opened = append(opened, name)
		if !strings.HasPrefix(name, "/migrations/") {
			return nil, fs.ErrInvalid
		}
		return base.Open(strings.TrimPrefix(name, "/migrations"))
	}
	m, err := New(openDB(t), "sqlite", WithPkger("/migrations", walk, open))
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Migrations(); len(got) != 2 || got[0].Version != "1" || got[1].Version != "2" {
		t.Fatalf("qualified sibling catalog=%+v", got)
	}
	if want := []string{"/migrations/a/1_a.sql", "/migrations/ab/2_ab.sql"}; !reflect.DeepEqual(opened, want) {
		t.Fatalf("qualified walk opens=%v, want %v", opened, want)
	}
}

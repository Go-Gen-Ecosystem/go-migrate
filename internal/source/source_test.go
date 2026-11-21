// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package source

import (
	"errors"
	"io/fs"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/go-gen-ecosystem/go-migrate/internal/script"
)

func load(fsys fs.FS) ([]*File, error) { return Load(fsys, script.Lexical{}) }
func loadAll(fsys fs.FS) (*Set, error) { return LoadAll(fsys, script.Lexical{}) }

func mapFS(files map[string]string) fstest.MapFS {
	m := fstest.MapFS{}
	for k, v := range files {
		m[k] = &fstest.MapFile{Data: []byte(v)}
	}
	return m
}

type observedFS struct {
	fstest.MapFS
	unreadable string
	nilFile    string
	reads      []string
}

func (f *observedFS) ReadFile(name string) ([]byte, error) {
	f.reads = append(f.reads, name)
	switch name {
	case f.unreadable:
		return nil, fs.ErrPermission
	case f.nilFile:
		return nil, nil
	default:
		return f.MapFS.ReadFile(name)
	}
}

func TestLoadErrorPrecedence(t *testing.T) {
	const malformed = "-- +migrate StatementBegin\nSELECT 1;"
	for _, tc := range []struct {
		name       string
		files      map[string]string
		unreadable string
		want       error
		reads      []string
	}{
		{"read after malformed SQL", map[string]string{"1_a.sql": malformed, "2_b.sql": ""}, "2_b.sql", fs.ErrPermission, []string{"1_a.sql", "2_b.sql"}},
		{"unreadable duplicate", map[string]string{"001_a.sql": malformed, "1_b.sql": ""}, "1_b.sql", fs.ErrPermission, []string{"001_a.sql", "1_b.sql"}},
		{"readable duplicate", map[string]string{"001_a.sql": malformed, "1_b.sql": "SELECT 1;"}, "", ErrDuplicateVersion, []string{"001_a.sql", "1_b.sql"}},
		{"callback after malformed SQL", map[string]string{"1_a.sql": malformed, "afterMigrate.sql": "-- +migrate Context dev\nSELECT 1;"}, "", ErrMisplacedDirective, []string{"1_a.sql", "afterMigrate.sql"}},
		{"malformed Up and Down", map[string]string{"1_a.down.sql": malformed, "1_a.up.sql": "-- +migrate Typo\nSELECT 1;"}, "", script.ErrUnknownDirective, []string{"1_a.down.sql", "1_a.up.sql"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := &observedFS{MapFS: mapFS(tc.files), unreadable: tc.unreadable}
			_, err := loadAll(src)
			if !errors.Is(err, tc.want) || !slices.Equal(src.reads, tc.reads) {
				t.Fatalf("error = %v, reads = %v; want %v, %v", err, src.reads, tc.want, tc.reads)
			}
		})
	}
}

func TestLoadEmptyReadFile(t *testing.T) {
	const sql = "SELECT 1;"
	for _, tc := range []struct {
		name       string
		files      map[string]string
		nilFile    string
		wantErr    error
		wantSource string
	}{
		{"nil single", map[string]string{"1_a.sql": ""}, "1_a.sql", ErrMissingUp, ""},
		{"nil Up", map[string]string{"1_a.up.sql": "", "1_a.down.sql": sql}, "1_a.up.sql", ErrMissingUp, ""},
		{"nil Down", map[string]string{"1_a.up.sql": sql, "1_a.down.sql": ""}, "1_a.down.sql", nil, "1_a.up.sql"},
		{"nil before same version", map[string]string{"001_a.sql": "", "1_b.sql": sql}, "001_a.sql", nil, "1_b.sql"},
		{"empty single", map[string]string{"1_a.sql": ""}, "", ErrEmptyUp, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files, err := load(&observedFS{MapFS: mapFS(tc.files), nilFile: tc.nilFile})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
			if err == nil && (len(files) != 1 || files[0].Name != tc.wantSource || !files[0].Script.Down.Empty(anyComment)) {
				t.Fatalf("expected only %s with no Down, got %+v", tc.wantSource, files)
			}
		})
	}
}

func TestCompare(t *testing.T) {
	tests := []struct {
		a, b string
		want int
	}{
		{"9", "10", -1},
		{"10", "9", 1},
		{"1.9", "1.10", -1},
		{"2", "10.1", -1},
		{"1", "1.0", 0},
		{"20240101120000", "20240101120001", -1},
		{"99999999999999999999999", "100000000000000000000000", -1},
	}
	for _, tc := range tests {
		if got := Compare(tc.a, tc.b); got != tc.want {
			t.Errorf("Compare(%s,%s) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestCanonical(t *testing.T) {
	for in, want := range map[string]string{"001": "1", "0": "0", "000": "0", "1.02": "1.2", "10": "10"} {
		if got := Canonical(in); got != want {
			t.Errorf("Canonical(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLoad_OrderAndFormats(t *testing.T) {
	fsys := mapFS(map[string]string{
		"10_ten.sql":                        "-- +migrate Up\nSELECT 10;\n-- +migrate Down\nSELECT -10;",
		"9_nine.sql":                        "SELECT 9;",
		"V1.10__dotted.sql":                 "SELECT 1.10;",
		"V1.9__dotted.sql":                  "SELECT 1.9;",
		"sub/20_pair.up.sql":                "SELECT 20;",
		"sub/20_pair.down.sql":              "SELECT -20;",
		"R__views.sql":                      "CREATE VIEW v AS SELECT 1;",
		"README.md":                         "ignored",
		".hidden/99_skipped.sql":            "SELECT 99;",
		"r__apples.sql":                     "SELECT 'a';",
		"0003_leading_zero_and_desc.sql":    "SELECT 3;",
		"sub/nested/30_deep_in_tree.sql":    "SELECT 30;",
		"sub/nested/notes.txt":              "ignored",
		"sub/nested/40_only_up_pair.up.sql": "SELECT 40;",
	})
	files, err := load(fsys)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	var order []string
	for _, f := range files {
		if f.Repeatable {
			order = append(order, "R:"+f.Description)
		} else {
			order = append(order, f.Version)
		}
	}
	want := []string{"1.9", "1.10", "3", "9", "10", "20", "30", "40", "R:apples", "R:views"}
	if len(order) != len(want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("order = %v, want %v", order, want)
		}
	}

	byVersion := map[string]*File{}
	for _, f := range files {
		byVersion[f.Version] = f
	}
	if got := byVersion["3"].Description; got != "leading zero and desc" {
		t.Errorf("description = %q", got)
	}
	pair := byVersion["20"]
	if pair.Script.Down.Empty(anyComment) || pair.Name != "sub/20_pair.up.sql | sub/20_pair.down.sql" {
		t.Errorf("pair = %+v", pair)
	}
	if !byVersion["9"].Script.Down.Empty(anyComment) {
		t.Error("unmarked file must have no down section")
	}
}

func TestLoad_Errors(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
		want  error
	}{
		{"same version different padding", map[string]string{"001_a.sql": "SELECT 1;", "1_b.sql": "SELECT 1;"}, ErrDuplicateVersion},
		{"single and pair", map[string]string{"1_a.sql": "SELECT 1;", "1_a.up.sql": "SELECT 1;"}, ErrDuplicateVersion},
		{"down without up", map[string]string{"1_a.down.sql": "SELECT 1;"}, ErrMissingUp},
		{"bad name", map[string]string{"create_users.sql": "SELECT 1;"}, ErrBadFileName},
		{"repeatable without description", map[string]string{"R__.sql": "SELECT 1;"}, ErrBadFileName},
		{"empty up", map[string]string{"1_a.sql": "-- +migrate Up\n-- +migrate Down\nSELECT 1;"}, ErrEmptyUp},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := load(mapFS(tc.files)); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestLoad_ParseErrorNamesFile(t *testing.T) {
	_, err := load(mapFS(map[string]string{"1_a.sql": "-- +migrate Up\n-- +migrate Up\n"}))
	if err == nil || !strings.Contains(err.Error(), "1_a.sql") {
		t.Fatalf("err = %v, want it to name the file", err)
	}
}

func TestChecksumIgnoresLineEndings(t *testing.T) {
	a, err := load(mapFS(map[string]string{"1_a.sql": "SELECT 1;\n"}))
	if err != nil {
		t.Fatal(err)
	}
	b, err := load(mapFS(map[string]string{"1_a.sql": "SELECT 1;\r\n"}))
	if err != nil {
		t.Fatal(err)
	}
	if a[0].Checksum != b[0].Checksum {
		t.Fatal("checksum must not depend on line endings")
	}
}

func TestLoad_ReviewCases(t *testing.T) {
	files, err := load(mapFS(map[string]string{
		"V1_2__flyway_style.sql": "SELECT 1;",
		"._3_appledouble.sql":    "garbage",
		"4_idx.up.sql":           "CREATE INDEX CONCURRENTLY i ON t (a);",
		"4_idx.down.sql":         "-- +goose NO TRANSACTION" + nl + "DROP INDEX CONCURRENTLY i;",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || files[0].Version != "1.2" {
		t.Fatalf("files = %+v", files)
	}
	if !files[1].Script.NoTx {
		t.Error("NoTx from the .down.sql file must be kept")
	}

	for name, fsys := range map[string]map[string]string{
		"single then down":      {"5_a.sql": "SELECT 1;", "5_a.down.sql": "SELECT 2;"},
		"one vs one-point-zero": {"1_a.sql": "SELECT 1;", "1.0_b.sql": "SELECT 2;"},
	} {
		if _, err := load(mapFS(fsys)); !errors.Is(err, ErrDuplicateVersion) {
			t.Errorf("%s: err = %v, want ErrDuplicateVersion", name, err)
		}
	}
	upInDown := map[string]string{"6_a.up.sql": "SELECT 1;", "6_a.down.sql": "-- +migrate Up" + nl + "SELECT 2;"}
	if _, err := load(mapFS(upInDown)); !errors.Is(err, ErrUpInDownFile) {
		t.Errorf("Up section in down file: err = %v", err)
	}
	// Directives where they would be silently ignored are rejected.
	misplaced := map[string]map[string]string{
		"down file": {"7_a.up.sql": "SELECT 1;", "7_a.down.sql": "-- +migrate Context prod" + nl + "SELECT 2;"},
		"callback":  {"1_a.sql": "SELECT 1;", "beforeMigrate.sql": "-- +migrate DBMS postgres" + nl + "SELECT 1;"},
	}
	for name, fsys := range misplaced {
		if _, err := loadAll(mapFS(fsys)); !errors.Is(err, ErrMisplacedDirective) {
			t.Errorf("directive in %s: err = %v, want ErrMisplacedDirective", name, err)
		}
	}
}

func TestChecksumCoversUpOnly(t *testing.T) {
	load := func(files map[string]string) string {
		t.Helper()
		fs, err := load(mapFS(files))
		if err != nil {
			t.Fatal(err)
		}
		return fs[0].Checksum
	}
	a := load(map[string]string{"1_a.sql": "-- +migrate Up" + nl + "SELECT 1;" + nl + "-- +migrate Down" + nl + "SELECT 2;"})
	b := load(map[string]string{"1_a.sql": "-- +migrate Up" + nl + "SELECT 1;" + nl + "-- +migrate Down" + nl + "SELECT 3; -- fixed"})
	c := load(map[string]string{"1_a.up.sql": "SELECT 1;" + nl, "1_a.down.sql": "SELECT 9;"})
	if a != b || a != c {
		t.Fatal("editing Down or switching to a pair must not change the checksum")
	}
}

// nl keeps the multi-line fixtures above readable.
const nl = "\n"

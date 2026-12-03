//go:build !cgo || !libsqlite3

// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-gen-ecosystem/go-migrate/internal/config"
)

func TestSQLCipherCLIUnsupportedBuildAndKeyRedaction(t *testing.T) {
	t.Logf("project=go-migrate owner=%s resource=planned private source directory; database must remain absent; termination=testing cleanup", t.Name())
	dir := t.TempDir()
	t.Logf("project=go-migrate owner=%s resource=%s; termination=testing cleanup", t.Name(), dir)
	t.Chdir(dir)
	if err := os.Mkdir("migrations", 0700); err != nil {
		t.Fatal(err)
	}
	write(t, "migrations/1_widget.sql", "-- +migrate Up\nCREATE TABLE widget(id INTEGER PRIMARY KEY);\n-- +migrate Down\nDROP TABLE widget;\n")
	key := strings.Repeat("d", 64)
	write(t, config.DefaultPath, "database: {driver: sqlcipher, dsn: keyed.db}\n")
	for _, env := range []map[string]string{
		{config.EnvSQLCipherKey: key},
		{config.EnvSQLCipherKey: key, config.EnvDSN: "from-env.db"},
	} {
		out, code := runCLI(t, env, "status", "-o", "json")
		e := decode(t, out)
		if code != ExitError || e.Error == nil || e.Error.Code != "sqlcipher_unsupported" || strings.Contains(out, key) {
			t.Fatalf("unsupported cipher CLI fell back or exposed key: %s", out)
		}
	}
	for _, name := range []string{"keyed.db", "from-env.db"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("unsupported encrypted selector created %s: %v", name, err)
		}
	}
}

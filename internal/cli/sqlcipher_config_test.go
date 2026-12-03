// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-gen-ecosystem/go-migrate/internal/config"
)

func TestSQLCipherCLIInitAndOfflineLint(t *testing.T) {
	t.Logf("project=go-migrate owner=%s resource=planned private configuration/catalog directory; no database connection; termination=testing cleanup", t.Name())
	dir := t.TempDir()
	t.Logf("project=go-migrate owner=%s resource=%s; termination=testing cleanup", t.Name(), dir)
	t.Chdir(dir)
	if out, code := runCLI(t, nil, "init", "--init-driver", "sqlcipher", "-o", "json"); code != ExitOK || !decode(t, out).OK {
		t.Fatalf("keyless SQLCipher init: %s", out)
	}
	data, err := os.ReadFile(config.DefaultPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "driver: sqlcipher") || !strings.Contains(string(data), "libsqlite3") || !strings.Contains(string(data), config.EnvSQLCipherKey) {
		t.Fatal("starter omitted keyed build and operator environment requirements")
	}
	write(t, "migrations/1_widget.sql", "-- +migrate Up\nCREATE TABLE widget(id INTEGER PRIMARY KEY);\n-- +migrate Down\nDROP TABLE widget;\n")
	write(t, config.DefaultPath, "database:\n  driver: sqlcipher\n  dsn: '${SQLCIPHER_PRIVATE_FILE}'\nmigrations:\n  dir: migrations\n")
	var out, stderr bytes.Buffer
	code := Run(t.Context(), "test", []string{"lint", "--fail-on", "never", "-o", "json"}, &out, &stderr, func(key string) (string, bool) {
		if key == config.EnvSQLCipherKey || key == "SQLCIPHER_PRIVATE_FILE" {
			t.Fatalf("offline CLI inspected operator connection field %s", key)
		}
		return "", false
	})
	if code != ExitOK || !decode(t, out.String()).OK {
		t.Fatalf("keyless offline SQL lint failed: %s %s", out.String(), stderr.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "app.db")); !os.IsNotExist(err) {
		t.Fatalf("init/offline lint created a plaintext database: %v", err)
	}
	help, err := run(t, nil, "--help")
	if err != nil || !strings.Contains(help, "SQLCipher") || !strings.Contains(help, config.EnvSQLCipherKey) {
		t.Fatal("CLI help hides optional keyed build requirements")
	}
}

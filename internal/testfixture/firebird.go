// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package testfixture

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	_ "github.com/nakagami/firebirdsql"
)

// FirebirdFixture owns only tables created after an empty-database preflight.
// DSN contains fixture authentication and must never be logged.
type FirebirdFixture struct {
	DB                 *sql.DB
	DSN                string
	path, guid, fileID string
	user               string
	owned              bool
	allowed            []string
}

// FirebirdDatabase uses an externally provisioned database. A physical-file keyed ownership lock
// serializes opt-in consumers, including aliases of the same database. The
// suite only removes its own tables; it never creates or deletes database files.
func FirebirdDatabase(t *testing.T, raw string, allowedTables ...string) *FirebirdFixture {
	t.Helper()
	for _, name := range allowedTables {
		if name == "" || len(name) > 63 || strings.ContainsAny(name, "\"\x00") {
			t.Fatal("invalid exact owned Firebird table name")
		}
	}
	if raw == "" {
		t.Skip("owned local Firebird fixture DSN not configured")
	}
	if os.Getenv("GOMIGRATE_TEST_FIREBIRD_DISPOSABLE") != "1" {
		t.Fatal("explicit disposable Firebird fixture required")
	}
	if !strings.HasPrefix(raw, "firebird://") {
		raw = "firebird://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.User == nil || net.ParseIP(u.Hostname()) == nil || !net.ParseIP(u.Hostname()).IsLoopback() || u.Port() == "" || u.Fragment != "" {
		t.Fatal("native Firebird tests require an authenticated numeric loopback fixture URL")
	}
	q := u.Query()
	q.Set("charset", "UTF8")
	q.Set("wire_crypt", "required")
	q.Set("auth_plugin_name", "Srp256")
	q.Set("auth_plugin_list", "Srp256")
	q.Set("wire_crypt_plugin", "ChaCha64,ChaCha")
	u.RawQuery = q.Encode()
	f := &FirebirdFixture{DSN: u.String(), user: u.User.Username(), allowed: allowedTables}
	f.DB, err = sql.Open("firebirdsql", f.DSN)
	if err != nil {
		t.Fatal("open externally provisioned native database")
	}
	f.DB.SetMaxOpenConns(4)
	f.DB.SetMaxIdleConns(2)
	t.Cleanup(func() { f.cleanup(t) })
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	tx, err := f.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: true})
	if err != nil {
		t.Fatal("external database identity transaction")
	}
	defer func() { _ = tx.Rollback() }()
	var version string
	if err := tx.QueryRowContext(ctx, "SELECT RDB$GET_CONTEXT('SYSTEM','DB_GUID'),RDB$GET_CONTEXT('SYSTEM','DB_FILE_ID'),RDB$GET_CONTEXT('SYSTEM','DB_NAME'),RDB$GET_CONTEXT('SYSTEM','ENGINE_VERSION') FROM RDB$DATABASE").Scan(&f.guid, &f.fileID, &f.path, &version); err != nil || len(f.guid) != 38 || len(f.fileID) != 32 || f.path == "" || !strings.HasPrefix(version, "5.0.") {
		t.Fatal("cannot certify external Firebird5 physical target")
	}
	var auth, cipher string
	var encrypted bool
	if err := tx.QueryRowContext(ctx, "SELECT TRIM(MON$AUTH_METHOD),MON$WIRE_ENCRYPTED,TRIM(MON$WIRE_CRYPT_PLUGIN) FROM MON$ATTACHMENTS WHERE MON$ATTACHMENT_ID=CURRENT_CONNECTION").Scan(&auth, &encrypted, &cipher); err != nil || auth != "Srp256" || !encrypted || (cipher != "ChaCha64" && cipher != "ChaCha") {
		t.Fatal("external Firebird fixture did not negotiate required authentication and cipher")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal("external database identity transaction did not complete")
	}
	key := sha256.Sum256([]byte(f.guid + "\x00" + f.fileID))
	lock := filepath.Join(os.TempDir(), fmt.Sprintf("gomigrate-firebird-%x.lock", key[:16]))
	for {
		err = os.Mkdir(lock, 0700)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrExist) {
			t.Fatal("cannot acquire private Firebird test ownership")
		}
		select {
		case <-ctx.Done():
			t.Fatal("externally provisioned Firebird database remains in use; no stale takeover")
		case <-time.After(50 * time.Millisecond):
		}
	}
	handle, err := os.Open(lock)
	if err != nil {
		t.Fatal("open native ownership identity")
	}
	lockInfo, statErr := handle.Stat()
	closeErr := handle.Close()
	if statErr != nil || closeErr != nil {
		t.Fatal("capture stable native ownership identity")
	}
	t.Cleanup(func() {
		f.cleanup(t)
		info, err := os.Lstat(lock)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || !os.SameFile(info, lockInfo) {
			t.Error("refuse replaced native ownership lock")
			return
		}
		if err := os.Remove(lock); err != nil {
			t.Error("remove exclusive Firebird test lock")
		}
	})
	tx, err = f.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: true})
	if err != nil {
		t.Fatal("empty database preflight")
	}
	defer func() { _ = tx.Rollback() }()
	var count int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM RDB$RELATIONS WHERE COALESCE(RDB$SYSTEM_FLAG,0)=0").Scan(&count); err != nil || count != 0 {
		t.Fatal("external disposable Firebird database has preexisting objects; refusing mutation")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal("empty database preflight did not complete")
	}
	f.owned = true
	t.Logf("project=go-migrate owner=%s externally provisioned database=%s lock=%s; cleanup=verified test-table DROP,pool close,lock removal; database lifecycle belongs to external fixture", t.Name(), f.path, lock)
	return f
}
func (f *FirebirdFixture) cleanup(t *testing.T) {
	t.Helper()
	if f.DB == nil {
		return
	}
	defer func() {
		if err := f.DB.Close(); err != nil {
			t.Error("close owned native Firebird pool")
		}
		f.DB = nil
	}()
	if !f.owned {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	tx, err := f.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		t.Error("cleanup cannot open independent transaction")
		return
	}
	defer func() { _ = tx.Rollback() }()
	var guid, fileID string
	if err := tx.QueryRowContext(ctx, "SELECT RDB$GET_CONTEXT('SYSTEM','DB_GUID'),RDB$GET_CONTEXT('SYSTEM','DB_FILE_ID') FROM RDB$DATABASE").Scan(&guid, &fileID); err != nil || guid != f.guid || fileID != f.fileID {
		t.Error("cleanup refuses changed physical database identity")
		return
	}
	rows, err := tx.QueryContext(ctx, "SELECT TRIM(RDB$RELATION_NAME),TRIM(RDB$OWNER_NAME),COALESCE(RDB$RELATION_TYPE,0) FROM RDB$RELATIONS WHERE COALESCE(RDB$SYSTEM_FLAG,0)=0")
	if err != nil {
		t.Error("cleanup cannot inventory private database")
		return
	}
	names := make(map[string]bool)
	valid := true
	for rows.Next() {
		var name, owner string
		var kind int
		if err := rows.Scan(&name, &owner, &kind); err != nil {
			valid = false
			break
		}
		valid = valid && kind == 0 && strings.EqualFold(owner, f.user) && slices.Contains(f.allowed, name)
		names[name] = true
	}
	rowsErr, closeErr := rows.Err(), rows.Close()
	if !valid || rowsErr != nil || closeErr != nil {
		t.Error("cleanup refuses foreign or incomplete table inventory")
		return
	}
	for _, name := range f.allowed {
		if names[name] {
			if _, err := tx.ExecContext(ctx, `DROP TABLE "`+name+`"`); err != nil {
				t.Error("cleanup cannot drop verified owned table")
				return
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Error("cleanup table transaction failed")
		return
	}
}

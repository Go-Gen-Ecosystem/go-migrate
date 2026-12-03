// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package rqlite_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/rqlite"
)

type rqliteResult struct {
	Error  string  `json:"error"`
	Values [][]any `json:"values"`
}

func (s rqliteResult) scalar() any {
	if len(s.Values) == 1 && len(s.Values[0]) == 1 {
		return s.Values[0][0]
	}
	return nil
}

func TestCatalogNativeRoundTrip(t *testing.T) {
	endpoint := os.Getenv("GOMIGRATE_TEST_RQLITE_URL")
	if endpoint == "" {
		t.Skip("set GOMIGRATE_TEST_RQLITE_URL for a disposable local rqlite node")
	}
	u, err := url.Parse(endpoint)
	if err != nil || os.Getenv("GOMIGRATE_TEST_RQLITE_DISPOSABLE") != "1" || u.Scheme != "http" || u.User != nil || u.Port() == "" || !net.ParseIP(u.Hostname()).IsLoopback() || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		t.Fatal("rqlite catalog test requires an explicit disposable numeric-loopback HTTP endpoint")
	}
	transport := &http.Transport{}
	client := http.Client{Transport: transport, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	t.Cleanup(transport.CloseIdleConnections)
	reader, err := rqlite.NewClient(endpoint, &client)
	if err != nil {
		t.Fatal(err)
	}
	sql := func(path string, stmts ...any) ([]rqliteResult, error) {
		data, err := json.Marshal(stmts)
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+path, bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		res, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer func() {
			if err := res.Body.Close(); err != nil {
				t.Error(err)
			}
		}()
		var envelope struct {
			Error   string         `json:"error"`
			Results []rqliteResult `json:"results"`
		}
		if res.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("rqlite HTTP status %d", res.StatusCode)
		}
		if err := json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&envelope); err != nil {
			return nil, err
		}
		if envelope.Error != "" || len(envelope.Results) != len(stmts) {
			return nil, fmt.Errorf("unexpected rqlite result: %q, %d items", envelope.Error, len(envelope.Results))
		}
		for _, result := range envelope.Results {
			if result.Error != "" {
				return nil, fmt.Errorf("rqlite statement failed: %s", result.Error)
			}
		}
		return envelope.Results, nil
	}
	var entropy [16]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		t.Fatal(err)
	}
	token := hex.EncodeToString(entropy[:])
	name := "gm_catalog_" + token
	t.Logf("project=go-migrate owner=%s run=%s table=main.%s; after test verify ownership token, drop exact table and confirm absence", t.Name(), token, name)
	up := "CREATE TABLE " + name + " (id INTEGER PRIMARY KEY, owner TEXT NOT NULL)"
	down := "DROP TABLE " + name
	c, err := rqlite.ParseCatalog(fstest.MapFS{"1_sample.up.sql": {Data: []byte(up)}, "1_sample.down.sql": {Data: []byte(down)}})
	if err != nil {
		t.Fatal(err)
	}
	render := func(dir migrate.Direction) string {
		t.Helper()
		s, err := c.Statement("1", dir)
		if err != nil {
			t.Fatal(err)
		}
		q, err := s.SQL()
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	create, drop := render(migrate.Up), render(migrate.Down)
	inspect := func(name, kind string) rqlite.TableObservation {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		got, err := reader.InspectTable(ctx, strings.ToUpper(name))
		if err != nil || got.Kind != kind || got.Exists != (kind != "") {
			t.Fatalf("strong inspection of %s: got %+v, %v", name, got, err)
		}
		return got
	}
	const read = "/db/query?level=strong"
	const write = "/db/execute?transaction"
	count := []any{"SELECT count(*) FROM main.sqlite_schema WHERE name = ? COLLATE NOCASE", name}
	owner := "SELECT owner FROM main." + name + " WHERE id=1"
	rows, err := sql(read, count)
	if err != nil || rows[0].scalar() != float64(0) {
		t.Fatalf("fixture table must be absent: %v", err)
	}
	t.Cleanup(func() {
		rows, err := sql(read, count)
		if err != nil {
			t.Error(err)
			return
		}
		if rows[0].scalar() == float64(0) {
			return
		}
		rows, err = sql(read, owner)
		if err != nil || rows[0].scalar() != token {
			t.Error("retained rqlite table: cannot verify owner")
			return
		}
		if _, err := sql(write, drop); err != nil {
			t.Error(err)
			return
		}
		rows, err = sql(read, count)
		if err != nil || rows[0].scalar() != float64(0) {
			t.Error("cannot confirm rqlite fixture cleanup")
		}
	})
	if _, err := sql(write, create, []any{"INSERT INTO main." + name + " (id,owner) VALUES (1,?)", token}); err != nil {
		t.Fatal(err)
	}
	if table := inspect(name, "table"); !strings.Contains(table.SQL, name) {
		t.Fatalf("missing table name in observed definition: %q", table.SQL)
	}
	rows, err = sql(read, owner)
	if err != nil || rows[0].scalar() != token {
		t.Fatalf("compiled CREATE did not preserve an independently read row: %v", err)
	}
	if _, err := sql(write, drop); err != nil {
		t.Fatal(err)
	}
	rows, err = sql(read, count)
	if err != nil || rows[0].scalar() != float64(0) {
		t.Fatalf("compiled DROP left the table present: %v", err)
	}
	inspect(name, "")

	// A view occupies the same name a pending CREATE TABLE would require.
	viewDDL := "CREATE VIEW " + name + " AS SELECT '" + token + "' AS owner"
	t.Logf("register view main.%s; remove only after verifying its exact definition", name)
	t.Cleanup(func() {
		rows, err := sql(read, []any{"SELECT sql FROM main.sqlite_schema WHERE type='view' AND name=?", name})
		if err != nil {
			t.Error(err)
			return
		}
		if len(rows[0].Values) == 0 {
			return
		}
		if rows[0].scalar() != viewDDL {
			t.Error("retained view with unexpected definition")
			return
		}
		if _, err := sql(write, "DROP VIEW main."+name); err != nil {
			t.Error(err)
			return
		}
		inspect(name, "")
	})
	if _, err := sql(write, viewDDL); err != nil {
		t.Fatal(err)
	}
	if view := inspect(name, "view"); view.SQL != viewDDL {
		t.Fatalf("observed view SQL %q, want %q", view.SQL, viewDDL)
	}
}

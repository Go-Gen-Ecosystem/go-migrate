// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package spanner_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	native "github.com/go-gen-ecosystem/go-migrate/spanner"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	api "google.golang.org/api/spanner/v1"
)

func TestSpannerCatalogNativeAuthoredAndCanonicalSchema(t *testing.T) {
	endpoint, database := os.Getenv("GOMIGRATE_TEST_SPANNER_ENDPOINT"), os.Getenv("GOMIGRATE_TEST_SPANNER_DATABASE")
	if endpoint == "" && database == "" {
		t.Skip("explicit disposable local Spanner emulator not configured")
	}
	address, err := url.Parse(endpoint)
	if err != nil || address.Scheme != "http" || address.User != nil || address.RawQuery != "" || address.Fragment != "" || address.Path != "" || os.Getenv("GOMIGRATE_TEST_SPANNER_DISPOSABLE") != "1" || !regexp.MustCompile(`^projects/[a-z0-9-]+/instances/[a-z0-9-]+/databases/[a-z0-9_]+$`).MatchString(database) {
		t.Fatal("catalog proof requires explicit disposable loopback emulator and database")
	}
	ip := net.ParseIP(address.Hostname())
	if ip == nil || !ip.IsLoopback() || address.Port() == "" {
		t.Fatal("catalog proof refuses nonnumeric or nonloopback routes")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	transport := &http.Transport{Proxy: nil, DialContext: func(ctx context.Context, network, target string) (net.Conn, error) {
		if target != address.Host {
			return nil, errors.New("catalog proof refused another endpoint")
		}
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, target)
	}}
	t.Cleanup(transport.CloseIdleConnections)
	var requests atomic.Int32
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Transport: operationTransport(func(r *http.Request) (*http.Response, error) {
		requests.Add(1)
		if r.URL.Host != address.Host || !strings.HasPrefix(r.URL.Path, "/v1/"+database+"/") || r.Header.Get("Authorization") != "" {
			return nil, errors.New("catalog proof escaped reserved database or used authentication")
		}
		return transport.RoundTrip(r)
	})}
	service, err := api.NewService(ctx, option.WithHTTPClient(client), option.WithEndpoint(endpoint+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	var random [12]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	suffix := hex.EncodeToString(random[:])
	name, operation := "OpCatalog"+suffix, "gm_opcatalog_"+suffix
	t.Logf("project=go-migrate owner=%s run=%s database=%s table=%s operations=%s*; cleanup=verified exact owned table and own session; database/service retained", t.Name(), suffix, database, name, operation)
	// UpdateDdl takes one statement without a source-file semicolon separator.
	authored := "create table `" + name + "` (\n `Tenant` string(12),\n `Bucket` int64 not null,\n `EventAt` timestamp not null,\n `Payload` bytes(17),\n `Title` string(23) not null,\n `Enabled` bool\n) primary key (`Tenant` asc, `Bucket` desc, `EventAt` asc)"
	downSource := "drop table `" + name + "`;"
	catalog, err := native.ParseCatalog(fstest.MapFS{
		"1_events.up.sql":   {Data: []byte(authored)},
		"1_events.down.sql": {Data: []byte(downSource)},
	})
	if err != nil {
		t.Fatal(err)
	}
	up, err := catalog.Statement("1", migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	down, err := catalog.Statement("1", migrate.Down)
	if err != nil {
		t.Fatal(err)
	}
	if up.Table != name || down.Table != name {
		t.Fatal("compiled catalog changed the reserved case-sensitive target")
	}
	upSQL, err := up.SQL()
	if err != nil {
		t.Fatal(err)
	}
	downSQL, err := down.SQL()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := native.ParseCatalog(fstest.MapFS{"1_invalid.up.sql": {Data: []byte("CREATE TABLE Unsupported (ID INT64) PRIMARY KEY (ID) INTERLEAVE IN PARENT Parent")}}); err == nil || requests.Load() != 0 {
		t.Fatal("unsupported catalog was accepted or parser reached network")
	}
	ddl := service.Projects.Instances.Databases
	find := func(statements []string) string {
		for _, statement := range statements {
			if strings.HasPrefix(statement, "CREATE TABLE "+name+" (") || strings.HasPrefix(statement, "CREATE TABLE `"+name+"` (") {
				return statement
			}
		}
		return ""
	}
	initial, err := ddl.GetDdl(database).Context(ctx).Do()
	if err != nil || find(initial.Statements) != "" {
		t.Fatal("cannot establish absence of random owned table")
	}
	var ownedDefinition string
	submit := func(attempt context.Context, id, sql string) error {
		op, err := ddl.UpdateDdl(database, &api.UpdateDatabaseDdlRequest{OperationId: id, Statements: []string{sql}}).Context(attempt).Do()
		var apiError *googleapi.Error
		if errors.As(err, &apiError) {
			return fmt.Errorf("owned synthetic catalog DDL failed: HTTP %d", apiError.Code)
		}
		if err != nil || op == nil {
			return errors.New("owned catalog DDL submission failed")
		}
		report, err := native.InspectDDL(attempt, service, database, id, []string{sql})
		if err != nil || report.State != native.Complete {
			return errors.New("owned catalog DDL did not complete")
		}
		return nil
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
		defer stop()
		current, err := ddl.GetDdl(database).Context(cleanup).Do()
		if err != nil {
			t.Error("cannot inspect owned catalog cleanup")
			return
		}
		if definition := find(current.Statements); definition != "" {
			if ownedDefinition == "" || definition != ownedDefinition {
				t.Error("owned catalog definition changed; refusing cleanup")
				return
			}
			if err := submit(cleanup, operation+"_cleanup", downSQL); err != nil {
				t.Error(err)
				return
			}
		}
		current, err = ddl.GetDdl(database).Context(cleanup).Do()
		if err != nil || find(current.Statements) != "" {
			t.Error("owned catalog table cleanup unconfirmed")
		} else {
			t.Log("owned catalog table verified absent; operation records retained in fixture-owned database")
		}
	})
	session, err := ddl.Sessions.Create(database, &api.CreateSessionRequest{}).Context(ctx).Do()
	if err != nil {
		t.Fatal("create owned catalog observer session")
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(t.Context()), 15*time.Second)
		defer stop()
		if _, err := ddl.Sessions.Delete(session.Name).Context(cleanup).Do(); err != nil {
			t.Error("delete owned catalog observer session")
		}
	})
	query := func(sql string) [][]any {
		result, err := ddl.Sessions.ExecuteSql(session.Name, &api.ExecuteSqlRequest{Sql: sql, Params: operationJSON(t, map[string]any{"table": name}), ParamTypes: map[string]api.Type{"table": {Code: "STRING"}}, Transaction: &api.TransactionSelector{SingleUse: &api.TransactionOptions{ReadOnly: &api.ReadOnly{Strong: true}}}}).Context(ctx).Do()
		if err != nil {
			t.Fatal("read independent catalog metadata")
		}
		return result.Rows
	}
	wantColumns := [][]any{{"Tenant", "1", "YES", "STRING(12)"}, {"Bucket", "2", "NO", "INT64"}, {"EventAt", "3", "NO", "TIMESTAMP"}, {"Payload", "4", "YES", "BYTES(17)"}, {"Title", "5", "NO", "STRING(23)"}, {"Enabled", "6", "YES", "BOOL"}}
	wantKeys := [][]any{{"Tenant", "1", "ASC"}, {"Bucket", "2", "DESC"}, {"EventAt", "3", "ASC"}}
	var authoredColumns, authoredKeys [][]any
	var authoredDefinition string
	for i, sql := range []string{authored, upSQL} {
		if err := submit(ctx, operation+[]string{"_authored", "_canonical"}[i], sql); err != nil {
			t.Fatal(err)
		}
		current, err := ddl.GetDdl(database).Context(ctx).Do()
		if err != nil || find(current.Statements) == "" {
			t.Fatal("created catalog table missing")
		}
		ownedDefinition = find(current.Statements)
		columns := query("SELECT COLUMN_NAME, ORDINAL_POSITION, IS_NULLABLE, SPANNER_TYPE FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_CATALOG='' AND TABLE_SCHEMA='' AND TABLE_NAME=@table ORDER BY ORDINAL_POSITION")
		keys := query("SELECT COLUMN_NAME, ORDINAL_POSITION, COLUMN_ORDERING FROM INFORMATION_SCHEMA.INDEX_COLUMNS WHERE TABLE_CATALOG='' AND TABLE_SCHEMA='' AND TABLE_NAME=@table AND INDEX_NAME='PRIMARY_KEY' ORDER BY ORDINAL_POSITION")
		if !reflect.DeepEqual(columns, wantColumns) || !reflect.DeepEqual(keys, wantKeys) {
			t.Fatalf("catalog semantics differ: columns=%v keys=%v", columns, keys)
		}
		if i == 0 {
			authoredColumns, authoredKeys, authoredDefinition = columns, keys, ownedDefinition
		} else if !reflect.DeepEqual(columns, authoredColumns) || !reflect.DeepEqual(keys, authoredKeys) || ownedDefinition != authoredDefinition {
			t.Fatal("canonical catalog changed authored server semantics")
		}
		if err := submit(ctx, operation+[]string{"_down_authored", "_down_canonical"}[i], downSQL); err != nil {
			t.Fatal(err)
		}
		current, err = ddl.GetDdl(database).Context(ctx).Do()
		if err != nil || find(current.Statements) != "" || len(query("SELECT COLUMN_NAME FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_CATALOG='' AND TABLE_SCHEMA='' AND TABLE_NAME=@table")) != 0 {
			t.Fatal("compiled Down failed to remove actual table and metadata")
		}
	}
	t.Log("official emulator grammar/catalog evidence only: authored and canonical definitions equal; original case, bounded STRING/BYTES, nullability and ordered ASC/DESC compound PK preserved; compiled Down executed twice")
}

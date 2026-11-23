// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package spanner_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	native "github.com/go-gen-ecosystem/go-migrate/spanner"
	"google.golang.org/api/option"
	api "google.golang.org/api/spanner/v1"
)

func TestSpannerNativeInspectLostDDLResponse(t *testing.T) {
	endpoint, database := os.Getenv("GOMIGRATE_TEST_SPANNER_ENDPOINT"), os.Getenv("GOMIGRATE_TEST_SPANNER_DATABASE")
	if endpoint == "" && database == "" {
		t.Skip("explicit disposable local Spanner emulator not configured")
	}
	address, err := url.Parse(endpoint)
	if err != nil || address.Scheme != "http" || address.User != nil || address.RawQuery != "" || address.Fragment != "" || address.Path != "" || os.Getenv("GOMIGRATE_TEST_SPANNER_DISPOSABLE") != "1" || !regexp.MustCompile(`^projects/[a-z0-9-]+/instances/[a-z0-9-]+/databases/[a-z0-9_]+$`).MatchString(database) {
		t.Fatal("native inspection requires explicit disposable loopback emulator and database")
	}
	ip := net.ParseIP(address.Hostname())
	if ip == nil || !ip.IsLoopback() || address.Port() == "" {
		t.Fatal("native inspection refuses nonnumeric or nonloopback routes")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	var random [12]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	suffix := hex.EncodeToString(random[:])
	name, prefix, after := "OpProof"+suffix, "OpProofPrefix"+suffix, "OpProofAfter"+suffix
	opID := "gm_opproof_" + suffix
	t.Logf("project=go-migrate owner=%s run=%s database=%s tables=%s,%s,%s operations=%s*; cleanup=only these exact random tables and own session; database/service retained", t.Name(), suffix, database, name, prefix, after, opID)
	transport := &http.Transport{Proxy: nil, DialContext: func(ctx context.Context, network, target string) (net.Conn, error) {
		if target != address.Host {
			return nil, errors.New("emulator transport refused another endpoint")
		}
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, target)
	}}
	t.Cleanup(transport.CloseIdleConnections)
	var writes atomic.Int32
	var drop atomic.Bool
	drop.Store(true)
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Transport: operationTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != address.Host || !strings.HasPrefix(r.URL.Path, "/v1/"+database+"/") || r.Header.Get("Authorization") != "" {
			return nil, errors.New("emulator request escaped reserved database or used authentication")
		}
		isUpdate := r.Method == http.MethodPatch && r.URL.Path == "/v1/"+database+"/ddl"
		if isUpdate {
			writes.Add(1)
		}
		response, err := transport.RoundTrip(r)
		if err != nil {
			return nil, err
		}
		if isUpdate && drop.CompareAndSwap(true, false) {
			raw, readErr := io.ReadAll(response.Body)
			closeErr := response.Body.Close()
			var committed api.Operation
			if readErr != nil || closeErr != nil || response.StatusCode != 200 || json.Unmarshal(raw, &committed) != nil || committed.Name != database+"/operations/"+opID || !committed.Done || committed.Error != nil {
				return nil, errors.New("emulator did not provide expected successful completed update before response loss")
			}
			return nil, io.ErrUnexpectedEOF
		}
		return response, nil
	})}
	service, err := api.NewService(ctx, option.WithHTTPClient(client), option.WithEndpoint(endpoint+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	ddl := service.Projects.Instances.Databases
	contains := func(statements []string, table string) bool {
		for _, statement := range statements {
			if strings.HasPrefix(statement, "CREATE TABLE "+table+" (") || strings.HasPrefix(statement, "CREATE TABLE `"+table+"` (") {
				return true
			}
		}
		return false
	}
	before, err := ddl.GetDdl(database).Context(ctx).Do()
	if err != nil {
		t.Fatal("cannot establish reserved emulator database")
	}
	for _, table := range []string{name, prefix, after} {
		if contains(before.Statements, table) {
			t.Fatal("random owned table already exists")
		}
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
		defer stop()
		current, err := ddl.GetDdl(database).Context(cleanup).Do()
		if err != nil {
			t.Error("cannot inspect owned emulator tables before cleanup")
			return
		}
		var statements []string
		for _, table := range []string{name, prefix, after} {
			if contains(current.Statements, table) {
				statements = append(statements, "DROP TABLE "+table)
			}
		}
		if len(statements) > 0 {
			op, err := ddl.UpdateDdl(database, &api.UpdateDatabaseDdlRequest{OperationId: opID + "_cleanup", Statements: statements}).Context(cleanup).Do()
			if err != nil || op == nil || !op.Done || op.Error != nil {
				t.Error("owned emulator table cleanup did not complete")
				return
			}
		}
		current, err = ddl.GetDdl(database).Context(cleanup).Do()
		if err != nil {
			t.Error("cannot verify owned emulator table cleanup")
			return
		}
		for _, table := range []string{name, prefix, after} {
			if contains(current.Statements, table) {
				t.Error("owned emulator table remains")
			}
		}
		t.Log("owned random emulator tables verified absent; operation records retained in owner-managed disposable database")
	})
	statements := []string{"CREATE TABLE " + name + " (Id INT64 NOT NULL, Value STRING(MAX)) PRIMARY KEY (Id)"}
	if _, err := ddl.UpdateDdl(database, &api.UpdateDatabaseDdlRequest{OperationId: opID, Statements: statements}).Context(ctx).Do(); !errors.Is(err, io.ErrUnexpectedEOF) || drop.Load() {
		t.Fatal("did not lose exactly the first successful update response")
	}
	report, err := native.InspectDDL(ctx, service, database, opID, statements)
	if err != nil || report.State != native.Complete || len(report.CommitTimes) != 1 || writes.Load() != 1 {
		t.Fatalf("lost-response inspection state=%s commits=%d error=%v submissions=%d", report.State, len(report.CommitTimes), err, writes.Load())
	}
	if wrong, err := native.InspectDDL(ctx, service, database, opID, []string{statements[0] + " "}); !errors.Is(err, native.ErrOperationUnverified) || wrong.State != native.Unknown || writes.Load() != 1 {
		t.Fatal("native inspection accepted different statement or replayed DDL")
	}
	session, err := ddl.Sessions.Create(database, &api.CreateSessionRequest{}).Context(ctx).Do()
	if err != nil {
		t.Fatal("create owned data session")
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(t.Context()), 15*time.Second)
		defer stop()
		if _, err := ddl.Sessions.Delete(session.Name).Context(cleanup).Do(); err != nil {
			t.Error("delete owned emulator session")
		}
	})
	_, err = ddl.Sessions.Commit(session.Name, &api.CommitRequest{SingleUseTransaction: &api.TransactionOptions{ReadWrite: &api.ReadWrite{}}, Mutations: []*api.Mutation{{Insert: &api.Write{Table: name, Columns: []string{"Id", "Value"}, Values: [][]any{{"1", nil}}}}}}).Context(ctx).Do()
	if err != nil {
		t.Fatal("seed owned nullable row")
	}
	partial := []string{"CREATE TABLE " + prefix + " (Id INT64 NOT NULL) PRIMARY KEY (Id)", "ALTER TABLE " + name + " ALTER COLUMN Value STRING(MAX) NOT NULL", "CREATE TABLE " + after + " (Id INT64 NOT NULL) PRIMARY KEY (Id)"}
	if _, err := ddl.UpdateDdl(database, &api.UpdateDatabaseDdlRequest{OperationId: opID + "_partial", Statements: partial}).Context(ctx).Do(); err != nil {
		t.Fatal("submit owned partial-backfill operation")
	}
	report, err = native.InspectDDL(ctx, service, database, opID+"_partial", partial)
	if err != nil || report.State != native.Failed || report.ErrorCode != 9 || len(report.CommitTimes) != 1 || writes.Load() != 2 {
		t.Fatalf("partial outcome state=%s code=%d commits=%d error=%v", report.State, report.ErrorCode, len(report.CommitTimes), err)
	}
	actual, err := ddl.GetDdl(database).Context(ctx).Do()
	if err != nil || !contains(actual.Statements, name) || !contains(actual.Statements, prefix) || contains(actual.Statements, after) {
		t.Fatal("partial operation did not preserve exactly its committed prefix")
	}
	report, err = native.InspectDDL(ctx, service, database, opID+"_absent", statements)
	if !errors.Is(err, native.ErrOperationUnverified) || report.State != native.Unknown || writes.Load() != 2 {
		t.Fatal("missing native operation became success or replayed DDL")
	}
	t.Log("official local emulator evidence only: lost successful update response recovered by GET, partial backfill retained one committed prefix, missing operation stayed unverified; no DDL replay")
}

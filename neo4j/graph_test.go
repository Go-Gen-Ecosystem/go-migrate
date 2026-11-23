// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package neo4j

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	bolt "github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

type connectorDriver struct {
	bolt.Driver
	target  url.URL
	session *connectorSession
}

func (d connectorDriver) Target() url.URL { return d.target }

func (d connectorDriver) NewSession(_ context.Context, config bolt.SessionConfig) bolt.Session {
	d.session.config = config
	return d.session
}

type connectorSession struct {
	bolt.Session
	tx     *connectorTransaction
	config bolt.SessionConfig
	closed int
}

func (s *connectorSession) BeginTransaction(_ context.Context, _ ...func(*bolt.TransactionConfig)) (bolt.ExplicitTransaction, error) {
	return s.tx, nil
}

func (s *connectorSession) Close(context.Context) error { s.closed++; return nil }

type connectorTransaction struct {
	bolt.ExplicitTransaction
	identity            *bolt.Record
	beginErr, commitErr error
	commits, closes     int
}

func (tx *connectorTransaction) Run(_ context.Context, query string, _ map[string]any) (bolt.Result, error) {
	if tx.beginErr != nil {
		return nil, tx.beginErr
	}
	if !strings.Contains(query, "CALL db.info()") {
		return nil, errors.New("unexpected statement")
	}
	return &identityResult{record: tx.identity}, nil
}

func (tx *connectorTransaction) Commit(context.Context) error { tx.commits++; return tx.commitErr }
func (tx *connectorTransaction) Close(context.Context) error  { tx.closes++; return nil }

type identityResult struct {
	bolt.Result
	record *bolt.Record
	done   bool
}

func (r *identityResult) Next(context.Context) bool {
	if r.done {
		return false
	}
	r.done = true
	return true
}
func (r *identityResult) Record() *bolt.Record { return r.record }
func (r *identityResult) Err() error           { return nil }

func TestBoltGraphClassifiesErrorsAtCommitBoundary(t *testing.T) {
	private := errors.New("private-dsn-password")
	valid := &bolt.Record{Keys: []string{"id", "name"}, Values: []any{strings.Repeat("a", 64), "warehouse"}}
	for _, tc := range []struct {
		name                   string
		row                    *bolt.Record
		beginErr, commitErr    error
		want                   error
		wantCommits, wantCalls int
	}{
		{name: "completed", row: valid, wantCommits: 1, wantCalls: 1},
		{name: "read refused", row: valid, beginErr: private, want: migrate.ErrApprovalTarget},
		{name: "missing physical identity", row: &bolt.Record{Keys: []string{"name"}, Values: []any{"warehouse"}}, want: migrate.ErrApprovalTarget},
		{name: "truncated identity record", row: &bolt.Record{Keys: []string{"id", "name"}, Values: []any{strings.Repeat("a", 64)}}, want: migrate.ErrApprovalTarget},
		{name: "lost commit reply", row: valid, commitErr: private, want: migrate.ErrCommitOutcomeUnknown, wantCommits: 1, wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := &connectorTransaction{identity: tc.row, beginErr: tc.beginErr, commitErr: tc.commitErr}
			session := &connectorSession{tx: tx}
			g, err := newGraph(connectorDriver{target: url.URL{Scheme: "bolt", Host: "localhost"}, session: session}, "warehouse")
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			err = g.write(t.Context(), func(_ graphTx, physical string) error {
				calls++
				if len(physical) != 64 {
					t.Fatal("invalid physical target")
				}
				return nil
			})
			if !errors.Is(err, tc.want) || (err != nil && strings.Contains(err.Error(), private.Error())) ||
				tx.commits != tc.wantCommits || calls != tc.wantCalls || tx.closes != 1 || session.closed != 1 {
				t.Fatalf("err=%v calls=%d commits=%d closes=%d/%d", err, calls, tx.commits, tx.closes, session.closed)
			}
			if session.config.AccessMode != bolt.AccessModeWrite || session.config.DatabaseName != "warehouse" {
				t.Fatal("did not address the selected database writer")
			}
		})
	}
}

func TestBoltRouteChangeRequiresFreshApprovalForSamePhysicalJournal(t *testing.T) {
	read := func(endpoint, requested, resolved, store string) (string, string) {
		t.Helper()
		tx := &connectorTransaction{identity: &bolt.Record{Keys: []string{"id", "name"}, Values: []any{store, resolved}}}
		d := connectorDriver{target: url.URL{Scheme: "bolt", Host: endpoint}, session: &connectorSession{tx: tx}}
		g, err := newGraph(d, requested)
		if err != nil {
			t.Fatal(err)
		}
		var target string
		err = g.read(t.Context(), func(_ graphTx, physical string) error { target = physical; return nil })
		if err != nil || tx.commits != 0 {
			t.Fatalf("physical identity read: commits=%d err=%v", tx.commits, err)
		}
		return g.planScope(), target
	}
	store := strings.Repeat("a", 64)
	first, journal := read("old", "alias", "warehouse", store)
	second, same := read("new", "warehouse", "warehouse", store)
	if first == second || journal != same {
		t.Fatal("route rotation did not preserve the physical journal with a distinct approval scope")
	}
	for _, target := range []struct{ name, store string }{{"other", store}, {"warehouse", strings.Repeat("b", 64)}} {
		_, moved := read("old", "alias", target.name, target.store)
		if moved == journal {
			t.Fatal("different resolved database or store shared journal target")
		}
	}
}

func TestBoltTargetNormalizesRoutesWithoutCredentials(t *testing.T) {
	route := func(input string) string {
		t.Helper()
		u, err := url.Parse(input)
		if err != nil {
			t.Fatal(err)
		}
		h, err := targetRoute(*u)
		if err != nil || len(h) != 64 {
			t.Fatal("route fingerprint unavailable")
		}
		return h
	}
	one := route("neo4j+s://user:a@HOST?dc=one&region=x")
	if one != route("neo4j+s://user:b@host:7687?region=x&dc=one") {
		t.Fatal("credential rotation or parameter order changed the approval route")
	}
	if one == route("neo4j+s://host?dc=two&region=x") || one == route("neo4j+s://another?dc=one&region=x") {
		t.Fatal("different routing destination shared a fingerprint")
	}
	if route("bolt+unix:///run/a.sock") == route("bolt+unix:///run/b.sock") {
		t.Fatal("different Unix sockets shared a fingerprint")
	}
	if route("bolt://[fe80::1%25ETH0]") == route("bolt://[fe80::1%25eth0]") {
		t.Fatal("different IPv6 zone identifiers shared a fingerprint")
	}
}

func TestBoltRecognizesServerDeadlockWithoutDisclosingItsMessage(t *testing.T) {
	const code = "Neo.TransientError.Transaction.DeadlockDetected"
	const secret = "private-value-in-query-or-dsn"
	for _, tc := range []struct {
		err      error
		deadlock bool
	}{
		{&bolt.Neo4jError{Code: code, Msg: secret}, true},
		{&bolt.Neo4jError{Code: "Neo.ClientError.Security.Forbidden", Msg: secret + code}, false},
		{errors.New(secret + code), false},
	} {
		err := databaseError(t.Context(), tc.err)
		if !errors.Is(err, ErrDatabase) || errors.Is(err, errBootstrapDeadlock) != tc.deadlock || strings.Contains(err.Error(), secret) {
			t.Fatalf("unsafe database error classification: deadlock=%v", tc.deadlock)
		}
	}
}

func TestBoltWaitsOnlyForPopulatingIndexes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			first, want error
			wantChecks  int
		}{{errIndexPopulating, nil, 2}, {ErrDatabase, ErrDatabase, 1}, {migrate.ErrCommitOutcomeUnknown, migrate.ErrCommitOutcomeUnknown, 1}, {nil, nil, 1}} {
			checks := 0
			err := waitForOnline(t.Context(), func(context.Context) error {
				checks++
				if checks == 1 {
					return tc.first
				}
				return nil
			})
			if checks != tc.wantChecks || !errors.Is(err, tc.want) {
				t.Fatalf("first=%v checks=%d error=%v", tc.first, checks, err)
			}
		}
		start := time.Now()
		err := waitForOnline(t.Context(), func(context.Context) error { return errIndexPopulating })
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != defaultDatabaseTimeout {
			t.Fatalf("population wait exceeded the default budget: duration=%s error=%v", time.Since(start), err)
		}
	})
}

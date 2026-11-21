// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

func remoteFixture(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	s := httptest.NewTLSServer(h)
	t.Cleanup(func() { s.Client().CloseIdleConnections(); s.Close() })
	return s
}

func remoteTestEntry(name, body string) RemoteFile {
	return RemoteFile{Path: name, Size: int64(len(body)), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(body)))}
}

func remoteContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestRemoteSourceMatchesLocalCatalogAndExecution(t *testing.T) {
	ctx := remoteContext(t)
	bodies := map[string]string{
		"nested/10_second.up.sql":   "INSERT INTO remote_items VALUES (10);",
		"nested/10_second.down.sql": "DELETE FROM remote_items WHERE id = 10;",
		"2_first.sql": "-- +migrate Up\nCREATE TABLE remote_items (id INTEGER);\n" +
			"-- +migrate Down\nDROP TABLE remote_items;",
		"afterMigrate.sql": "INSERT INTO remote_items VALUES (20);",
	}
	var requests atomic.Int32
	s := remoteFixture(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		body, ok := bodies[strings.TrimPrefix(r.URL.Path, "/catalog/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprint(w, body)
	})
	src := RemoteSource{BaseURL: s.URL + "/catalog/", Client: s.Client(), Concurrency: 3}
	localFS := files()
	// Deliberately give the manifest neither lexical nor migration order.
	for _, name := range []string{"nested/10_second.down.sql", "afterMigrate.sql", "nested/10_second.up.sql", "2_first.sql"} {
		src.Files = append(src.Files, remoteTestEntry(name, bodies[name]))
		localFS[name] = &fstest.MapFile{Data: []byte(bodies[name])}
	}
	db := openDB(t)
	local := newM(t, db, localFS)
	remote, err := New(db, "sqlite", WithRemoteSource(ctx, src))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(remote.Migrations(), local.Migrations()) {
		t.Fatalf("remote migrations = %+v; local = %+v", remote.Migrations(), local.Migrations())
	}
	rp, rid, err := remote.PlanWithID(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	lp, lid, err := local.PlanWithID(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rp, lp) || rid != lid {
		t.Fatalf("remote and local plans differ: %v / %v, %s / %s", rp, lp, rid, lid)
	}
	for _, migration := range rp {
		for _, dir := range []Direction{Up, Down} {
			if !reflect.DeepEqual(remote.Statements(migration, dir), local.Statements(migration, dir)) {
				t.Fatalf("SQL differs for %s %v", migration.Version, dir)
			}
		}
	}
	if _, err := remote.Up(ctx); err != nil {
		t.Fatal(err)
	}
	var sum int
	if err := db.QueryRowContext(ctx, "SELECT SUM(id) FROM remote_items").Scan(&sum); err != nil || sum != 30 {
		t.Fatalf("migration/callback execution = %d, %v", sum, err)
	}
	if requests.Load() != int32(len(bodies)) {
		t.Fatalf("requests = %d; want one immutable fetch per file", requests.Load())
	}
	remoteLint, err := Lint("sqlite", WithRemoteSource(ctx, src))
	if err != nil {
		t.Fatal(err)
	}
	localLint, err := Lint("sqlite", WithFS(localFS))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(remoteLint, localLint) {
		t.Fatalf("remote lint = %+v; local = %+v", remoteLint, localLint)
	}
}

func TestRemoteSourceRequestsActuallyOverlap(t *testing.T) {
	ctx := remoteContext(t)
	started := make(chan string, 2)
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	s := remoteFixture(t, func(w http.ResponseWriter, r *http.Request) {
		started <- r.URL.Path
		select {
		case <-release:
			_, _ = fmt.Fprint(w, "SELECT 1;")
		case <-r.Context().Done():
		}
	})
	src := RemoteSource{BaseURL: s.URL, Client: s.Client(), Concurrency: 2, Files: []RemoteFile{remoteTestEntry("1_a.sql", "SELECT 1;"), remoteTestEntry("2_b.sql", "SELECT 1;")}}
	done := make(chan error, 1)
	go func() { _, err := Lint("sqlite", WithRemoteSource(ctx, src)); done <- err }()
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-ctx.Done():
			unblock()
			t.Fatalf("two workers did not reach the request barrier: %v", <-done)
		}
	}
	unblock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

type remoteTrackedTransport struct {
	base   http.RoundTripper
	active atomic.Int32
}

func (r *remoteTrackedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.active.Add(1)
	defer r.active.Add(-1)
	return r.base.RoundTrip(req)
}

func TestRemoteSourceCancellationJoinsRequests(t *testing.T) {
	ctx, cancel := context.WithCancel(remoteContext(t))
	defer cancel()
	started := make(chan struct{}, 2)
	s := remoteFixture(t, func(w http.ResponseWriter, r *http.Request) { started <- struct{}{}; <-r.Context().Done() })
	tracked := &remoteTrackedTransport{base: s.Client().Transport}
	client := &http.Client{Transport: tracked}
	src := RemoteSource{BaseURL: s.URL, Client: client, Concurrency: 2, Files: []RemoteFile{remoteTestEntry("1_a.sql", "SELECT 1;"), remoteTestEntry("2_b.sql", "SELECT 1;")}}
	done := make(chan error, 1)
	go func() { _, err := Lint("sqlite", WithRemoteSource(ctx, src)); done <- err }()
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("requests did not start")
		}
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellation = %v", err)
		}
		if n := tracked.active.Load(); n != 0 {
			t.Fatalf("returned with %d request workers active", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled fetch did not join")
	}
}

func TestRemoteSourceRejectsUnverifiedBytes(t *testing.T) {
	const body = "SELECT 1;"
	for _, tc := range []struct {
		name, served string
		size         int64
		hash         string
	}{
		{"corrupt", "SELECT 2;", int64(len(body)), remoteTestEntry("", body).SHA256},
		{"truncated", body[:len(body)-1], int64(len(body)), remoteTestEntry("", body).SHA256},
		{"overlong", body + " ", int64(len(body)), remoteTestEntry("", body).SHA256},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := remoteFixture(t, func(w http.ResponseWriter, r *http.Request) {
				// Flush headers first so truncated/overlong cases exercise actual
				// body bounds rather than relying on a Content-Length mismatch.
				w.(http.Flusher).Flush()
				_, _ = fmt.Fprint(w, tc.served)
			})
			_, err := Lint("sqlite", WithRemoteSource(remoteContext(t), RemoteSource{BaseURL: s.URL, Client: s.Client(), Files: []RemoteFile{{Path: "1_a.sql", Size: tc.size, SHA256: tc.hash}}}))
			if err == nil || !strings.Contains(err.Error(), "1_a.sql") {
				t.Fatalf("unverified file accepted or missing filename: %v", err)
			}
		})
	}
}

func TestRemoteSourceBudgetRejectsBeforeNetwork(t *testing.T) {
	var requests atomic.Int32
	s := remoteFixture(t, func(w http.ResponseWriter, r *http.Request) { requests.Add(1); _, _ = fmt.Fprint(w, "SELECT 1;") })
	_, err := Lint("sqlite", WithRemoteSource(remoteContext(t), RemoteSource{BaseURL: s.URL, Client: s.Client(), MaxBytes: 10, Files: []RemoteFile{remoteTestEntry("1_a.sql", "SELECT 1;"), remoteTestEntry("2_b.sql", "SELECT 1;")}}))
	if err == nil {
		t.Fatal("aggregate byte budget accepted")
	}
	if requests.Load() != 0 {
		t.Fatalf("preflight failure made %d network requests", requests.Load())
	}
}

func TestRemoteSourceErrorsFollowManifestOrder(t *testing.T) {
	ctx := remoteContext(t)
	second := make(chan struct{})
	s := remoteFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "1_first.sql") {
			select {
			case <-second:
			case <-r.Context().Done():
				return
			}
		} else {
			close(second)
		}
		http.Error(w, "fixture failure", http.StatusBadGateway)
	})
	_, err := Lint("sqlite", WithRemoteSource(ctx, RemoteSource{BaseURL: s.URL, Client: s.Client(), Concurrency: 2, Files: []RemoteFile{remoteTestEntry("1_first.sql", "SELECT 1;"), remoteTestEntry("2_second.sql", "SELECT 2;")}}))
	if err == nil || !strings.Contains(err.Error(), "1_first.sql") {
		t.Fatalf("out-of-order completion hid first manifest failure: %v", err)
	}
}

func TestRemoteSourceParseErrorsFollowPathOrder(t *testing.T) {
	ctx := remoteContext(t)
	const body = "-- +migrate Down\nSELECT 1;"
	second := make(chan struct{})
	s := remoteFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "1_first.sql") {
			select {
			case <-second:
			case <-r.Context().Done():
				return
			}
		} else {
			close(second)
		}
		_, _ = fmt.Fprint(w, body)
	})
	_, err := Lint("sqlite", WithRemoteSource(ctx, RemoteSource{BaseURL: s.URL, Client: s.Client(), Concurrency: 2,
		Files: []RemoteFile{remoteTestEntry("2_second.sql", body), remoteTestEntry("1_first.sql", body)}}))
	if err == nil || !strings.Contains(err.Error(), "1_first.sql") {
		t.Fatalf("out-of-order fetch changed first parse error: %v", err)
	}
}

func TestRemoteSourceInvalidManifestRejectsBeforeNetwork(t *testing.T) {
	var requests atomic.Int32
	s := remoteFixture(t, func(w http.ResponseWriter, r *http.Request) { requests.Add(1); _, _ = fmt.Fprint(w, "SELECT 1;") })
	valid := remoteTestEntry("1_a.sql", "SELECT 1;")
	for _, name := range []string{"../1_a.sql", "/1_a.sql", ".hidden/1_a.sql", "sub/../1_a.sql", `sub\1_a.sql`} {
		t.Run(name, func(t *testing.T) {
			entry := valid
			entry.Path = name
			_, err := Lint("sqlite", WithRemoteSource(remoteContext(t), RemoteSource{BaseURL: s.URL, Client: s.Client(), Files: []RemoteFile{entry}}))
			if err == nil {
				t.Fatalf("invalid path %q accepted", name)
			}
		})
	}
	for _, tc := range []struct {
		name    string
		entries []RemoteFile
	}{
		{"invalid-sha", []RemoteFile{{Path: valid.Path, Size: valid.Size, SHA256: "invalid"}}},
		{"duplicate", []RemoteFile{valid, valid}},
		{"negative-size", []RemoteFile{{Path: valid.Path, Size: -1, SHA256: valid.SHA256}}},
		{"overflow", []RemoteFile{{Path: "1_a.sql", Size: math.MaxInt64, SHA256: valid.SHA256}, {Path: "2_b.sql", Size: math.MaxInt64, SHA256: valid.SHA256}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Lint("sqlite", WithRemoteSource(remoteContext(t), RemoteSource{BaseURL: s.URL, Client: s.Client(), MaxBytes: math.MaxInt64, Files: tc.entries}))
			if err == nil {
				t.Fatal("invalid manifest accepted")
			}
		})
	}
	if requests.Load() != 0 {
		t.Fatalf("invalid manifests made %d requests", requests.Load())
	}
}

func TestRemoteSourceOptionsSelectAndSnapshotSource(t *testing.T) {
	ctx := remoteContext(t)
	const body = "CREATE TABLE selected_remote (id INTEGER);"
	var requests atomic.Int32
	s := remoteFixture(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/1_remote.sql" {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprint(w, body)
	})
	src := RemoteSource{BaseURL: s.URL, Client: s.Client(), Files: []RemoteFile{remoteTestEntry("1_remote.sql", body)}}
	opt := WithRemoteSource(ctx, src)
	src.Files[0].Path = "mutated.sql"
	local := WithFS(files("2_local.sql", "SELECT 2;"))
	remote, err := New(openDB(t), "sqlite", local, opt)
	if err != nil {
		t.Fatal(err)
	}
	if got := remote.Migrations(); len(got) != 1 || got[0].Version != "1" {
		t.Fatalf("last remote option/snapshot = %+v", got)
	}
	before := requests.Load()
	localM, err := New(openDB(t), "sqlite", opt, local)
	if err != nil {
		t.Fatal(err)
	}
	if got := localM.Migrations(); len(got) != 1 || got[0].Version != "2" {
		t.Fatalf("last local option = %+v", got)
	}
	if requests.Load() != before {
		t.Fatal("overridden remote source performed requests")
	}
}

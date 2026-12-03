// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package rqlite_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/rqlite"
)

// This ingress is test infrastructure, not a product endpoint or restore API.
// It admits whole HTTP writes and keeps them active through upstream response
// delivery. Admin operations deliberately bypass it using the same canonical
// client endpoint, so routing differences do not change approval identities.
type windowGate struct {
	mu                        sync.Mutex
	open                      bool
	active, forwarded, denied int
	proxied, rejected         int
	drain                     chan struct{}
	drained                   bool
	hold                      bool
	pendingBody, finishBody   chan struct{}
	committed, release        chan struct{}
	releaseOnce               sync.Once
	upstream                  *url.URL
	transport                 http.RoundTripper
}

// A complete JSON batch cannot reach the backend until the last byte is sent.
// Keep that byte pending on the transport, independently of the response hold.
type windowBodyEnd struct {
	io.Reader
	ctx             context.Context
	pending, resume chan struct{}
	once            sync.Once
}

func (end *windowBodyEnd) Read(p []byte) (int, error) {
	end.once.Do(func() { close(end.pending) })
	select {
	case <-end.resume:
		return end.Reader.Read(p)
	case <-end.ctx.Done():
		return 0, end.ctx.Err()
	}
}

func (g *windowGate) ServeHTTP(out http.ResponseWriter, req *http.Request) {
	write := req.URL.Path == "/db/execute" && req.URL.RawQuery == "transaction"
	read := req.URL.Path == "/db/query" && req.URL.RawQuery == "level=strong"
	if req.Method != http.MethodPost || !write && !read {
		g.mu.Lock()
		g.rejected++
		g.mu.Unlock()
		http.Error(out, "route unavailable at data admission", http.StatusForbidden)
		return
	}
	hold := false
	if write {
		g.mu.Lock()
		if !g.open {
			g.denied++
			g.mu.Unlock()
			http.Error(out, "maintenance write admission closed", http.StatusServiceUnavailable)
			return
		}
		g.active++
		g.forwarded++
		hold = g.hold
		g.hold = false
		g.mu.Unlock()
		defer func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			g.active--
			if !g.open && g.active == 0 && !g.drained {
				close(g.drain)
				g.drained = true
			}
		}()
	}
	forward := req.Clone(req.Context())
	endpoint := *req.URL
	endpoint.Scheme, endpoint.Host = g.upstream.Scheme, g.upstream.Host
	forward.URL = &endpoint
	forward.RequestURI = ""
	forward.Host = g.upstream.Host
	if hold {
		const maxBatch = 128 << 10
		batch, err := io.ReadAll(io.LimitReader(req.Body, maxBatch+1))
		if err != nil || len(batch) < 2 || len(batch) > maxBatch {
			http.Error(out, "invalid fixture batch", http.StatusBadRequest)
			return
		}
		last := len(batch) - 1
		end := &windowBodyEnd{Reader: bytes.NewReader(batch[last:]), ctx: req.Context(), pending: g.pendingBody, resume: g.finishBody}
		forward.Body = io.NopCloser(io.MultiReader(bytes.NewReader(batch[:last]), end))
		forward.ContentLength = -1
	}
	g.mu.Lock()
	g.proxied++
	g.mu.Unlock()
	res, err := g.transport.RoundTrip(forward)
	if err != nil {
		http.Error(out, "owned upstream transport failed", http.StatusBadGateway)
		return
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, (128<<10)+1))
	_ = res.Body.Close()
	if err != nil || len(body) > 128<<10 {
		http.Error(out, "owned upstream response invalid", http.StatusBadGateway)
		return
	}
	if hold {
		close(g.committed)
		select {
		case <-g.release:
		case <-req.Context().Done():
			return
		}
	}
	out.Header().Set("Content-Type", "application/json")
	out.WriteHeader(res.StatusCode)
	_, _ = out.Write(body)
}

func (g *windowGate) closeAdmission() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.open = false
	if g.active == 0 && !g.drained {
		close(g.drain)
		g.drained = true
	}
	return g.drain
}

func (g *windowGate) counts() (int, int, int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.active, g.forwarded, g.denied
}

func (g *windowGate) routeCounts() (int, int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.proxied, g.rejected
}

type windowBackend struct {
	endpoint   string
	transport  http.RoundTripper
	snapshot   func() []byte
	restore    func([]byte)
	query      func(string, ...any) [][]any
	exec       func(string, ...any)
	registered func(rqlite.Binding)
	reviewed   func(rqlite.Plan)
}

func runRestoreWindow(t *testing.T, b windowBackend) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	u, err := url.Parse(b.endpoint)
	if err != nil {
		t.Fatal(err)
	}
	gate := &windowGate{open: true, drain: make(chan struct{}), committed: make(chan struct{}), release: make(chan struct{}), upstream: u, transport: b.transport}
	gate.pendingBody, gate.finishBody = make(chan struct{}), make(chan struct{})
	finishBody := sync.OnceFunc(func() { close(gate.finishBody) })
	defer finishBody()
	t.Logf("project=go-migrate owner=%s resource=planned local test-only maintenance ingress; termination=release held ACK, close listener and await owned Execute goroutine", t.Name())
	server := httptest.NewUnstartedServer(gate)
	t.Logf("project=go-migrate owner=%s resource=maintenance listener address=%s; canonical backend=%s; termination=Server.Close", t.Name(), server.Listener.Addr(), b.endpoint)
	server.Start()
	t.Cleanup(func() {
		t.Log("releasing held test ACK and closing owned maintenance listener")
		gate.releaseOnce.Do(func() { close(gate.release) })
		server.Close()
	})
	edgeTransport := &http.Transport{Proxy: nil}
	t.Cleanup(edgeTransport.CloseIdleConnections)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/db/load", bytes.NewReader(nil))
	if err != nil {
		t.Fatal(err)
	}
	proxied, rejected := gate.routeCounts()
	response, err := (&http.Client{Transport: edgeTransport}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if p, r := gate.routeCounts(); response.StatusCode != http.StatusForbidden || p != proxied || r != rejected+1 {
		t.Fatal("administrative load route crossed data admission")
	}
	proxyURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	newClient := func(data bool) *rqlite.Client {
		transport := b.transport
		if data {
			wire := &http.Transport{Proxy: nil}
			t.Cleanup(wire.CloseIdleConnections)
			transport = readTransport(func(req *http.Request) (*http.Response, error) {
				forward := req.Clone(req.Context())
				destination := *req.URL
				destination.Scheme, destination.Host = proxyURL.Scheme, proxyURL.Host
				forward.URL = &destination
				return wire.RoundTrip(forward)
			})
		}
		client, err := rqlite.NewClient(b.endpoint, &http.Client{Transport: transport, Timeout: 10 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		return client
	}
	admin := newClient(false)
	dataA, dataB := newClient(true), newClient(true)
	g0 := targetForTest()
	g1 := g0
	g1.RestoreGeneration = strings.Repeat("b", 64)
	binding, err := admin.Enroll(ctx, g0)
	if err != nil {
		t.Fatal(err)
	}
	if b.registered != nil {
		b.registered(binding)
	}
	files := fstest.MapFS{}
	for i, name := range []string{"window_before", "window_after", "window_blocked"} {
		files[fmt.Sprintf("%d_%s.up.sql", i+1, name)] = &fstest.MapFile{Data: []byte("CREATE TABLE " + name + " (id INTEGER PRIMARY KEY, owner TEXT NOT NULL)")}
		files[fmt.Sprintf("%d_%s.down.sql", i+1, name)] = &fstest.MapFile{Data: []byte("DROP TABLE " + name)}
	}
	catalog, err := rqlite.ParseCatalog(files)
	if err != nil {
		t.Fatal(err)
	}
	runner := func(c *rqlite.Client, target rqlite.Target) *rqlite.Runner {
		r, err := rqlite.NewRunner(c, target, catalog, rqlite.RunnerOptions{MarkedOwnership: true})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	trusted := runner(admin, g0)
	if err := trusted.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	plan := func(r *rqlite.Runner) rqlite.Plan {
		p, err := r.Plan(ctx, migrate.Up)
		if err != nil {
			t.Fatal(err)
		}
		if b.reviewed != nil {
			b.reviewed(p)
		}
		return p
	}
	first := plan(trusted)
	if _, err := trusted.Execute(ctx, migrate.Up, first.ID); err != nil {
		t.Fatal(err)
	}
	b.exec(`INSERT INTO main.window_before VALUES (?,?)`, 1, "acknowledged-before-backup")
	backup := b.snapshot()
	old := runner(dataA, g0)
	approvedA := plan(old)
	if approvedA.Version != "2" {
		t.Fatal("backup does not precede migration2")
	}
	gate.mu.Lock()
	gate.hold = true
	gate.mu.Unlock()
	type outcome struct {
		p   rqlite.Plan
		err error
	}
	finished := make(chan outcome, 1)
	t.Logf("project=go-migrate owner=%s resource=Execute A goroutine; termination=release ACK and receive buffered outcome", t.Name())
	go func() { p, err := old.Execute(ctx, migrate.Up, approvedA.ID); finished <- outcome{p, err} }()
	joined := false
	t.Cleanup(func() {
		gate.releaseOnce.Do(func() { close(gate.release) })
		cancel()
		if !joined {
			select {
			case <-finished:
			case <-time.After(time.Second):
				t.Error("owned Execute goroutine did not terminate")
			}
		}
	})
	select {
	case <-gate.pendingBody:
	case <-ctx.Done():
		t.Fatal("backend transport did not request the final batch byte")
	}
	draining := gate.closeAdmission()
	if len(b.query(`SELECT seq FROM main.gomigrate_events`)) != 1 || len(b.query(`SELECT name FROM main.sqlite_schema WHERE name='window_after'`)) != 0 {
		t.Fatal("incomplete A already changed schema or history")
	}
	contender := runner(dataB, g0)
	if _, err := contender.Execute(ctx, migrate.Up, approvedA.ID); !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
		t.Fatalf("expected admission to refuse B before A committed: %v", err)
	}
	if active, forwarded, denied := gate.counts(); active != 1 || forwarded != 1 || denied != 1 {
		t.Fatalf("precommit admission: active=%d forwarded=%d denied=%d", active, forwarded, denied)
	}
	select {
	case <-draining:
		t.Fatal("drain returned before A's request completed")
	default:
	}
	finishBody()
	select {
	case <-gate.committed:
	case <-ctx.Done():
		t.Fatal("admitted write did not reach held upstream ACK")
	}
	if len(b.query(`SELECT seq FROM main.gomigrate_events`)) != 2 {
		t.Fatal("A was held before its real backend commit")
	}
	b.exec(`INSERT INTO main.window_after VALUES (?,?)`, 1, "acknowledged-after-backup")
	select {
	case <-draining:
		t.Fatal("drain returned while admitted A ACK was held")
	default:
	}
	pendingB := plan(contender)
	if pendingB.Version != "3" {
		t.Fatal("independent B did not inspect A's committed history")
	}
	_, forwarded, denied := gate.counts()
	if _, err := contender.Execute(ctx, migrate.Up, pendingB.ID); !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
		t.Fatalf("B draining rejection lost transport outcome identity: %v", err)
	}
	if active, f, d := gate.counts(); active != 1 || f != forwarded || d != denied+1 {
		t.Fatalf("B did not hit shared closed admission: active=%d forwarded=%d denied=%d", active, f, d)
	}
	select {
	case <-draining:
		t.Fatal("B rejection released A drain barrier")
	default:
	}
	gate.releaseOnce.Do(func() { close(gate.release) })
	select {
	case result := <-finished:
		joined = true
		if result.err != nil || result.p.ID != approvedA.ID {
			t.Fatalf("A ACK completion: %v", result.err)
		}
	case <-ctx.Done():
		t.Fatal("A ACK failed to finish")
	}
	select {
	case <-draining:
	case <-ctx.Done():
		t.Fatal("closed gate did not drain after A finished")
	}
	if _, err := trusted.Receipt(ctx, approvedA.ID); err != nil {
		t.Fatal("acknowledged post-backup A had no positive receipt before restore")
	}
	b.restore(backup)
	if observed, err := admin.InspectBinding(ctx, g0); err != nil || observed != binding {
		t.Fatal("restore did not physically reinstate original G0 binding")
	}
	if len(b.query(`SELECT seq FROM main.gomigrate_events`)) != 1 || len(b.query(`SELECT owner FROM main.window_before WHERE owner=?`, "acknowledged-before-backup")) != 1 || len(b.query(`SELECT name FROM main.sqlite_schema WHERE name IN ('window_after','window_blocked')`)) != 0 {
		t.Fatal("backup restore did not restore exact pre-backup data/history")
	}
	if _, err := trusted.Receipt(ctx, first.ID); err != nil {
		t.Fatal("pre-backup acknowledged receipt lost")
	}
	if _, err := trusted.Receipt(ctx, approvedA.ID); !errors.Is(err, rqlite.ErrReceiptUnavailable) {
		t.Fatal("post-backup acknowledgment incorrectly survived restore")
	}
	restoredPlan := plan(contender)
	if restoredPlan.ID != approvedA.ID {
		t.Fatal("restored G0 did not make saved migration2 review otherwise valid")
	}
	_, forwarded, denied = gate.counts()
	if _, err := contender.Execute(ctx, migrate.Up, approvedA.ID); !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
		t.Fatalf("B restored-window rejection lost transport outcome identity: %v", err)
	}
	if active, f, d := gate.counts(); active != 0 || f != forwarded || d != denied+1 {
		t.Fatalf("restored-window B escaped shared admission: active=%d forwarded=%d denied=%d", active, f, d)
	}
	next, err := admin.Rebind(ctx, binding, g1)
	if err != nil {
		t.Fatal(err)
	}
	if b.registered != nil {
		b.registered(next)
	}
	gate.mu.Lock()
	gate.open = true
	gate.mu.Unlock()
	_, forwarded, _ = gate.counts()
	if _, err := old.Execute(ctx, migrate.Up, approvedA.ID); !errors.Is(err, migrate.ErrApprovalTarget) {
		t.Fatalf("old G0 writer lost external-generation refusal: %v", err)
	}
	fresh := runner(dataB, g1)
	if _, err := fresh.Execute(ctx, migrate.Up, approvedA.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("G1 writer lost obsolete-review refusal: %v", err)
	}
	if _, f, _ := gate.counts(); f != forwarded {
		t.Fatal("stale refusal forwarded an upstream write after reopening")
	}
	review := plan(fresh)
	if review.ID == approvedA.ID || review.Version != "2" {
		t.Fatal("fresh generation did not require a distinct review")
	}
	if _, err := fresh.Execute(ctx, migrate.Up, review.ID); err != nil {
		t.Fatal(err)
	}
	if receipt, err := fresh.Receipt(ctx, review.ID); err != nil || receipt.PlanID != review.ID || receipt.Binding != next {
		t.Fatal("fresh reviewed write has no matching G1 receipt")
	}
	if _, err := fresh.Execute(ctx, migrate.Up, review.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("fresh reviewed replay lost stale-review refusal: %v", err)
	}
	if _, f, d := gate.counts(); f != forwarded+1 || d != 3 {
		t.Fatalf("maintenance write counts: forwarded=%d denied=%d", f, d)
	}
	if len(b.query(`SELECT seq FROM main.gomigrate_events`)) != 2 || len(b.query(`SELECT name FROM main.sqlite_schema WHERE name='window_blocked'`)) != 0 {
		t.Fatal("fresh review duplicated history or dispatched B")
	}
	t.Logf("maintenance evidence: B denied before A committed, while its ACK was held, and after restore before rotation; pre-backup row and receipt survived, acknowledged post-backup A was rolled back to the backup; fresh G1 approval committed once; execute forwards=2 write denies=3 route rejects=1 backup_bytes=%d", len(backup))
}

type windowSerialization interface {
	Serialize() ([]byte, error)
	Deserialize([]byte) error
}

func TestRestoreWriteWindowDefault(t *testing.T) {
	w := newTargetWire(t)
	query := func(statement string, args ...any) [][]any {
		rows, err := w.db.QueryContext(t.Context(), statement, args...)
		if err != nil {
			t.Fatal(err)
		}
		result, err := targetRows(rows)
		if err != nil {
			t.Fatal(err)
		}
		if result["values"] == nil {
			return nil
		}
		return result["values"].([][]any)
	}
	// modernc v1.62 exposes SQLite's binary image APIs on its driver connection.
	// This exclusive :memory: database has exactly one connection, so the same
	// physical database is serialized and replaced without filesystem resources.
	raw := func(action func(windowSerialization) error) {
		connection, err := w.db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = connection.Close() }()
		if err := connection.Raw(func(driver any) error {
			engine, ok := driver.(windowSerialization)
			if !ok {
				return errors.New("pinned SQLite driver lacks image serialization")
			}
			return action(engine)
		}); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := func() []byte {
		var image []byte
		raw(func(engine windowSerialization) error {
			var err error
			image, err = engine.Serialize()
			return err
		})
		if !bytes.HasPrefix(image, []byte("SQLite format 3\x00")) || len(image) > 1<<20 {
			t.Fatal("owned SQLite snapshot is not a bounded database image")
		}
		return image
	}
	restore := func(image []byte) {
		raw(func(engine windowSerialization) error { return engine.Deserialize(image) })
	}
	runRestoreWindow(t, windowBackend{endpoint: "https://window.invalid", transport: w, snapshot: snapshot, restore: restore, query: query, exec: func(statement string, args ...any) {
		if _, err := w.db.ExecContext(t.Context(), statement, args...); err != nil {
			t.Fatal(err)
		}
	}})
}

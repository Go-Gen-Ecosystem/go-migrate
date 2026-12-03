// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package neo4j_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	native "github.com/go-gen-ecosystem/go-migrate/neo4j"
	bolt "github.com/neo4j/neo4j-go-driver/v6/neo4j"
	boltconfig "github.com/neo4j/neo4j-go-driver/v6/neo4j/config"
)

type nativeRunnerFixture struct {
	http    nativeCatalogClient
	boltURL string
	codes   *nativeRunnerCodes
}

// Record only vendor error codes. Logger messages and arguments may contain
// credentials, control tokens or Cypher and are deliberately never formatted.
type nativeRunnerCodes struct {
	mu     sync.Mutex
	values []string
}

func (c *nativeRunnerCodes) capture(err error) {
	var vendor *bolt.Neo4jError
	if !errors.As(err, &vendor) {
		return
	}
	c.mu.Lock()
	c.values = append(c.values, vendor.Code)
	c.mu.Unlock()
}

func (c *nativeRunnerCodes) arguments(args []any) {
	for _, arg := range args {
		if err, ok := arg.(error); ok {
			c.capture(err)
		}
	}
}
func (c *nativeRunnerCodes) Error(_, _ string, err error)       { c.capture(err) }
func (c *nativeRunnerCodes) Warnf(_, _, _ string, args ...any)  { c.arguments(args) }
func (c *nativeRunnerCodes) Infof(_, _, _ string, args ...any)  { c.arguments(args) }
func (c *nativeRunnerCodes) Debugf(_, _, _ string, args ...any) { c.arguments(args) }
func (c *nativeRunnerCodes) snapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := slices.Clone(c.values)
	slices.Sort(out)
	return slices.Compact(out)
}

func nativeRunnerSetup(t *testing.T) nativeRunnerFixture {
	t.Helper()
	f := nativeRunnerFixture{http: nativeCatalogFixture(t), boltURL: os.Getenv("GOMIGRATE_TEST_NEO4J_BOLT"), codes: &nativeRunnerCodes{}}
	u, err := url.Parse(f.boltURL)
	if err != nil || u.Scheme != "bolt" || u.User != nil || u.Port() == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		t.Fatal("native runner fixture requires an explicit plain loopback Bolt endpoint")
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil || !ip.IsLoopback() {
		t.Fatal("native runner refuses non-loopback Bolt destinations")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for _, query := range []string{"SHOW INDEXES YIELD name WHERE name STARTS WITH 'gomigrate_' RETURN name", "SHOW CONSTRAINTS YIELD name WHERE name STARTS WITH 'gomigrate_' RETURN name", "MATCH(n:GoMigrateControl) RETURN elementId(n) AS element"} {
		rows, err := f.http.query(ctx, query, nil)
		if err != nil || len(rows) != 0 {
			t.Fatal("exclusive runner fixture contains preexisting control state; refusing mutation")
		}
	}
	t.Logf("project=go-migrate; owner=%s; run=exclusive Neo4j runner; preflight=protected namespace absent; cleanup=only newly created control schema/nodes and named application objects", t.Name())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		// This namespace was proven absent before any runner was constructed.
		for _, kind := range []string{"CONSTRAINTS", "INDEXES"} {
			rows, err := f.http.query(ctx, "SHOW "+kind+" YIELD name WHERE name STARTS WITH 'gomigrate_' RETURN name", nil)
			if err != nil {
				t.Error("read newly owned control schema for cleanup failed")
				continue
			}
			for _, row := range rows {
				var name string
				if json.Unmarshal(row["name"], &name) != nil || !strings.HasPrefix(name, "gomigrate_") {
					t.Error("invalid owned control schema identity")
					continue
				}
				verb := "INDEX"
				if kind == "CONSTRAINTS" {
					verb = "CONSTRAINT"
				}
				if _, err := f.http.query(ctx, "DROP "+verb+" "+nativeRunnerQuote(name)+" IF EXISTS", nil); err != nil {
					t.Error("drop newly owned control schema failed")
				}
			}
		}
		rows, err := f.http.query(ctx, "MATCH(n:GoMigrateControl) RETURN elementId(n) AS element", nil)
		if err != nil {
			t.Error("read newly owned control nodes for cleanup failed")
		} else {
			for _, row := range rows {
				var element string
				if json.Unmarshal(row["element"], &element) != nil {
					t.Error("invalid owned control node identity")
					continue
				}
				if _, err := f.http.query(ctx, "MATCH(n:GoMigrateControl) WHERE elementId(n)=$element DELETE n", map[string]any{"element": element}); err != nil {
					t.Error("delete exact newly owned control node failed")
				}
			}
		}
		for _, query := range []string{"SHOW INDEXES YIELD name WHERE name STARTS WITH 'gomigrate_' RETURN name", "SHOW CONSTRAINTS YIELD name WHERE name STARTS WITH 'gomigrate_' RETURN name", "MATCH(n:GoMigrateControl) RETURN elementId(n) AS element"} {
			rows, err := f.http.query(ctx, query, nil)
			if err != nil || len(rows) != 0 {
				t.Error("newly owned Neo4j control cleanup unconfirmed")
			}
		}
	})
	return f
}

func nativeRunnerQuote(value string) string { return "`" + strings.ReplaceAll(value, "`", "``") + "`" }

func nativeRunnerToken(t *testing.T) string {
	t.Helper()
	var salt [12]byte
	if _, err := rand.Read(salt[:]); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(salt[:])
}

func nativeRunnerDriver(t *testing.T, f nativeRunnerFixture, address string) bolt.Driver {
	t.Helper()
	driver, err := bolt.NewDriver(address, bolt.BasicAuth(f.http.user, f.http.password, ""), func(config *boltconfig.Config) {
		config.Log = f.codes
		config.MaxTransactionRetryTime = 0
		config.DisableAutoCommitRetries = true
		config.MaxConnectionPoolSize = 2
		config.ConnectionAcquisitionTimeout = 5 * time.Second
		config.SocketConnectTimeout = 5 * time.Second
		config.TelemetryDisabled = true
	})
	if err != nil {
		t.Fatal("construct official native Bolt driver failed")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := driver.Close(ctx); err != nil {
			t.Error("close owned native Bolt driver failed")
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := driver.VerifyConnectivity(ctx); err != nil {
		t.Fatal("connect official native Bolt driver to local fixture failed")
	}
	return driver
}

func nativeRunnerOpen(t *testing.T, f nativeRunnerFixture, address string, files fstest.MapFS) *native.Runner {
	t.Helper()
	runner, err := native.NewRunner(nativeRunnerDriver(t, f, address), "neo4j", files)
	if err != nil {
		t.Fatal("construct public native Neo4j runner failed")
	}
	return runner
}

func nativeRunnerFiles(t *testing.T, f nativeRunnerFixture) (fstest.MapFS, string, string, string) {
	t.Helper()
	token := nativeRunnerToken(t)
	index, constraint, label := "gmrunner_range_"+token, "gmrunner_unique_"+token, "GMRunnerPerson_"+token
	t.Logf("owned application range_index=%s constraint=%s label=%s; cleanup=exact names only", index, constraint, label)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		for _, statement := range []string{"DROP CONSTRAINT " + nativeRunnerQuote(constraint) + " IF EXISTS", "DROP INDEX " + nativeRunnerQuote(index) + " IF EXISTS"} {
			if _, err := f.http.query(ctx, statement, nil); err != nil {
				t.Error("cleanup owned runner application schema failed")
			}
		}
	})
	return fstest.MapFS{
		"001_name.up.cypher":   {Data: []byte(fmt.Sprintf("CREATE RANGE INDEX %s FOR(n:%s) ON(n.lastName,n.firstName)", index, label))},
		"001_name.down.cypher": {Data: []byte("DROP INDEX " + index)},
		"002_id.up.cypher":     {Data: []byte(fmt.Sprintf("CREATE CONSTRAINT %s FOR(n:%s) REQUIRE n.id IS UNIQUE", constraint, label))},
		"002_id.down.cypher":   {Data: []byte("DROP CONSTRAINT " + constraint)},
	}, index, constraint, label
}

func nativeRunnerStatement(t *testing.T, files fstest.MapFS, version string, direction migrate.Direction) string {
	t.Helper()
	catalog, err := native.ParseCatalog(files)
	if err != nil {
		t.Fatal(err)
	}
	statement, err := catalog.Statement(version, direction)
	if err != nil {
		t.Fatal(err)
	}
	return statement.Cypher
}

func nativeRunnerPlan(t *testing.T, runner *native.Runner, direction migrate.Direction) native.Plan {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	plan, err := runner.Plan(ctx, direction)
	if err != nil {
		t.Fatal("public native Neo4j plan failed")
	}
	return plan
}

func nativeRunnerExecute(t *testing.T, runner *native.Runner, plan native.Plan) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if _, err := runner.Execute(ctx, plan.Direction, plan.ID); err != nil {
		t.Fatal("approved native Neo4j execution failed")
	}
}

func nativeRunnerControlHash(t *testing.T, f nativeRunnerFixture) [32]byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	rows, err := f.http.query(ctx, "MATCH(n:GoMigrateControl {key:'history'}) RETURN elementId(n) AS element,n.payload AS payload,n.events AS events", nil)
	if err != nil || len(rows) != 1 {
		t.Fatal("independent control singleton read failed")
	}
	var payload string
	if json.Unmarshal(rows[0]["payload"], &payload) != nil || !json.Valid([]byte(payload)) {
		t.Fatal("native control payload is not valid journal JSON")
	}
	data, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(data)
}

func nativeRunnerJournalEvents(t *testing.T, f nativeRunnerFixture, want int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	rows, err := f.http.query(ctx, "MATCH(n:GoMigrateControl {key:'history'}) RETURN n.payload AS payload,n.events AS events", nil)
	if err != nil || len(rows) != 1 {
		t.Fatal("read independent native journal event evidence failed")
	}
	var payload string
	var count int
	if json.Unmarshal(rows[0]["payload"], &payload) != nil || json.Unmarshal(rows[0]["events"], &count) != nil {
		t.Fatal("native journal properties have incompatible types")
	}
	var state struct{ Events []struct{ Kind string } }
	if json.Unmarshal([]byte(payload), &state) != nil || count != want || len(state.Events) != want {
		t.Fatal("independent native journal event count differs from completed/claimed operations")
	}
	for i, event := range state.Events {
		kind := "claim"
		if i%2 == 1 {
			kind = "complete"
		}
		if event.Kind != kind {
			t.Fatal("independent native journal lost ordered claim/completion pairs")
		}
	}
}

func nativeRunnerWitness(t *testing.T, f nativeRunnerFixture) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	rows, err := f.http.query(ctx, "SHOW INDEXES YIELD name,state,type,entityType,labelsOrTypes,properties,owningConstraint,indexProvider WHERE name STARTS WITH 'gomigrate_witness_' RETURN name,state,type,entityType,labelsOrTypes,properties,owningConstraint,indexProvider", nil)
	if err != nil || len(rows) != 1 {
		t.Fatal("independent native witness count is not exactly one")
	}
	row := rows[0]
	name := nativeCatalogString(t, row, "name")
	suffix := strings.TrimPrefix(name, "gomigrate_witness_")
	state := nativeCatalogString(t, row, "state")
	if len(suffix) != 32 || state != "ONLINE" && state != "POPULATING" || nativeCatalogString(t, row, "type") != "RANGE" || nativeCatalogString(t, row, "entityType") != "NODE" || nativeCatalogString(t, row, "indexProvider") != "range-1.0" || !slices.Equal(nativeCatalogStrings(t, row, "labelsOrTypes"), []string{"GoMigrateControl"}) || !slices.Equal(nativeCatalogStrings(t, row, "properties"), []string{"w_" + suffix}) || !bytes.Equal(row["owningConstraint"], []byte("null")) {
		t.Fatal("independent native witness metadata differs from required artifact")
	}
	return name
}

func nativeRunnerGenesis(t *testing.T, f nativeRunnerFixture) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	rows, err := f.http.query(ctx, "SHOW INDEXES YIELD name,state,type,labelsOrTypes,properties,owningConstraint WHERE name STARTS WITH 'gomigrate_genesis_' RETURN name,state,type,labelsOrTypes,properties,owningConstraint", nil)
	if err != nil || len(rows) != 1 {
		t.Fatal("independent bootstrap proof did not find exactly one permanent genesis artifact")
	}
	row := rows[0]
	identity := strings.TrimPrefix(nativeCatalogString(t, row, "name"), "gomigrate_genesis_")
	state := nativeCatalogString(t, row, "state")
	if len(identity) != 32 || state != "ONLINE" && state != "POPULATING" || nativeCatalogString(t, row, "type") != "RANGE" || !slices.Equal(nativeCatalogStrings(t, row, "labelsOrTypes"), []string{"GoMigrateControl"}) || !slices.Equal(nativeCatalogStrings(t, row, "properties"), []string{"g_" + identity}) || !bytes.Equal(row["owningConstraint"], []byte("null")) {
		t.Fatal("independent genesis artifact has incompatible metadata")
	}
}

type nativeBoltFaultMode uint8

const (
	nativeBoltLoseCommitReply nativeBoltFaultMode = iota
	nativeBoltHoldCommitRequest
)

// The relay never records wire buffers: they include authentication and private
// control payloads. It recognizes only the exact official driver's RUN prefix
// for one canonical application statement, followed by its COMMIT message.
type nativeBoltRelay struct {
	listener               net.Listener
	target                 string
	mode                   nativeBoltFaultMode
	mu                     sync.Mutex
	connections            map[net.Conn]struct{}
	pattern                []byte
	observer               []byte
	observedRuns           int
	armed, faulted         bool
	applicationRuns        int
	problem                bool
	hit                    chan struct{}
	release                chan struct{}
	originalDone           chan struct{}
	originalDoneOnce       sync.Once
	releaseOnce, closeOnce sync.Once
	wg                     sync.WaitGroup
}

type nativeBoltPair struct {
	client, server                                     net.Conn
	sawApplication, awaitingCommitReply, holdingCommit bool
}

func nativeBoltRunPrefix(cypher string) []byte {
	result := []byte{0xb3, 0x10}
	size := len(cypher)
	switch {
	case size < 16:
		result = append(result, byte(0x80+size))
	case size < 256:
		result = append(result, 0xd0, byte(size))
	case size < 65536:
		result = append(result, 0xd1, byte(size>>8), byte(size))
	default:
		result = append(result, 0xd2, byte(size>>24), byte(size>>16), byte(size>>8), byte(size))
	}
	return append(result, []byte(cypher)...)
}

func nativeBoltRelayStart(t *testing.T, target string, mode nativeBoltFaultMode) *nativeBoltRelay {
	t.Helper()
	u, err := url.Parse(target)
	if err != nil || u.Scheme != "bolt" {
		t.Fatal("invalid relay destination")
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil || !ip.IsLoopback() {
		t.Fatal("relay refuses non-loopback backend")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal("listen on owned ephemeral Bolt relay failed")
	}
	p := &nativeBoltRelay{listener: listener, target: u.Host, mode: mode, connections: make(map[net.Conn]struct{}), hit: make(chan struct{}), release: make(chan struct{}), originalDone: make(chan struct{})}
	t.Logf("owned local Bolt fault relay=%s; project=go-migrate; owner=%s; pid=%d; termination=test cleanup; backend=verified loopback fixture; no wire logging", listener.Addr(), t.Name(), os.Getpid())
	p.wg.Go(func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			server, err := (&net.Dialer{Timeout: 5 * time.Second}).Dial("tcp", p.target)
			if err != nil {
				_ = client.Close()
				p.mu.Lock()
				p.problem = true
				p.mu.Unlock()
				continue
			}
			p.mu.Lock()
			p.connections[client] = struct{}{}
			p.connections[server] = struct{}{}
			p.mu.Unlock()
			p.wg.Go(func() { p.serve(&nativeBoltPair{client: client, server: server}) })
		}
	})
	t.Cleanup(func() {
		p.closeOnce.Do(func() {
			_ = p.listener.Close()
			p.releaseOnce.Do(func() { close(p.release) })
			p.mu.Lock()
			connections := make([]net.Conn, 0, len(p.connections))
			for conn := range p.connections {
				connections = append(connections, conn)
			}
			p.mu.Unlock()
			for _, conn := range connections {
				_ = conn.Close()
			}
		})
		done := make(chan struct{})
		go func() { p.wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("owned Bolt relay workers did not terminate")
		}
	})
	return p
}

func (p *nativeBoltRelay) address() string { return "bolt://" + p.listener.Addr().String() }

func (p *nativeBoltRelay) arm(cypher string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pattern = nativeBoltRunPrefix(cypher)
	p.armed = true
}

func (p *nativeBoltRelay) count() int { p.mu.Lock(); defer p.mu.Unlock(); return p.applicationRuns }

func (p *nativeBoltRelay) watch(cypher string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.observer = nativeBoltRunPrefix(cypher)
}

func (p *nativeBoltRelay) watched() int { p.mu.Lock(); defer p.mu.Unlock(); return p.observedRuns }

func (p *nativeBoltRelay) releaseOriginal() { p.releaseOnce.Do(func() { close(p.release) }) }

func nativeBoltForward(conn net.Conn, data []byte) error {
	written, err := io.Copy(conn, bytes.NewReader(data))
	if err == nil && written != int64(len(data)) {
		return io.ErrShortWrite
	}
	return err
}

func (p *nativeBoltRelay) serve(pair *nativeBoltPair) {
	defer func() {
		_ = pair.client.Close()
		_ = pair.server.Close()
		p.mu.Lock()
		delete(p.connections, pair.client)
		delete(p.connections, pair.server)
		faulted := pair.awaitingCommitReply || pair.holdingCommit
		p.mu.Unlock()
		if faulted {
			p.originalDoneOnce.Do(func() { close(p.originalDone) })
		}
	}()
	var pumps sync.WaitGroup
	pumps.Go(func() { defer func() { _ = pair.client.Close(); _ = pair.server.Close() }(); p.clientPump(pair) })
	pumps.Go(func() { defer func() { _ = pair.client.Close(); _ = pair.server.Close() }(); p.serverPump(pair) })
	pumps.Wait()
}

func (p *nativeBoltRelay) clientPump(pair *nativeBoltPair) {
	buffer := make([]byte, 8192)
	var tail []byte
	total := int64(0)
	commit := []byte{0, 2, 0xb0, 0x12, 0, 0}
	for {
		n, err := pair.client.Read(buffer)
		if err != nil {
			return
		}
		data := buffer[:n]
		combined := append(append([]byte(nil), tail...), data...)
		base := total - int64(len(tail))
		holdAt := -1
		p.mu.Lock()
		if len(p.observer) != 0 {
			for from := 0; from < len(combined); {
				i := bytes.Index(combined[from:], p.observer)
				if i < 0 {
					break
				}
				i += from
				if base+int64(i+len(p.observer)) > total {
					p.observedRuns++
				}
				from = i + len(p.observer)
			}
		}
		if p.armed {
			for from := 0; from < len(combined); {
				i := bytes.Index(combined[from:], p.pattern)
				if i < 0 {
					break
				}
				i += from
				if base+int64(i+len(p.pattern)) > total {
					p.applicationRuns++
					pair.sawApplication = true
				}
				from = i + len(p.pattern)
			}
			if pair.sawApplication && !p.faulted {
				for from := 0; from < len(combined); {
					i := bytes.Index(combined[from:], commit)
					if i < 0 {
						break
					}
					i += from
					if base+int64(i+len(commit)) > total {
						p.faulted = true
						if p.mode == nativeBoltHoldCommitRequest {
							pair.holdingCommit = true
							holdAt = max(0, int(base+int64(i)-total))
						} else {
							pair.awaitingCommitReply = true
						}
						break
					}
					from = i + len(commit)
				}
			}
		}
		keep := max(len(p.pattern)-1, len(p.observer)-1, len(commit)-1)
		p.mu.Unlock()
		total += int64(n)
		tail = append([]byte(nil), combined[max(0, len(combined)-keep):]...)
		if holdAt >= 0 {
			if holdAt > 0 && nativeBoltForward(pair.server, data[:holdAt]) != nil {
				return
			}
			close(p.hit)
			_ = pair.client.Close()
			<-p.release
			return
		}
		if nativeBoltForward(pair.server, data) != nil {
			return
		}
	}
}

func nativeBoltReply(buffer []byte) ([]byte, bool) {
	var payload []byte
	for offset := 0; offset+2 <= len(buffer); {
		size := int(binary.BigEndian.Uint16(buffer[offset : offset+2]))
		offset += 2
		if size == 0 {
			if len(payload) == 0 {
				continue
			}
			return payload, true
		}
		if offset+size > len(buffer) {
			return nil, false
		}
		payload = append(payload, buffer[offset:offset+size]...)
		offset += size
	}
	return nil, false
}

func (p *nativeBoltRelay) serverPump(pair *nativeBoltPair) {
	buffer := make([]byte, 8192)
	var withheld []byte
	for {
		n, err := pair.server.Read(buffer)
		if err != nil {
			return
		}
		p.mu.Lock()
		awaiting, holding := pair.awaitingCommitReply, pair.holdingCommit
		p.mu.Unlock()
		if holding {
			<-p.release
			return
		}
		if awaiting {
			withheld = append(withheld, buffer[:n]...)
			if len(withheld) > 65536 {
				p.mu.Lock()
				p.problem = true
				p.mu.Unlock()
				return
			}
			payload, complete := nativeBoltReply(withheld)
			if !complete {
				continue
			}
			if len(payload) < 2 || payload[0]&0xf0 != 0xb0 || payload[1] != 0x70 {
				p.mu.Lock()
				p.problem = true
				p.mu.Unlock()
				_ = nativeBoltForward(pair.client, withheld)
				return
			}
			// Publish the verified SUCCESS before disconnecting the driver. On
			// disconnect Execute can immediately return an unknown outcome.
			close(p.hit)
			_ = pair.client.Close()
			_ = pair.server.Close()
			return
		}
		if nativeBoltForward(pair.client, buffer[:n]) != nil {
			return
		}
	}
}

// Observe what the driver can see the instant the relay disconnects it.
type nativeBoltClientConn struct {
	net.Conn
	atClose func()
}

func (c nativeBoltClientConn) Close() error {
	c.atClose()
	return c.Conn.Close()
}

func TestBoltFaultIsRecordedBeforeClientDisconnect(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode nativeBoltFaultMode
	}{
		{"lost_commit_reply", nativeBoltLoseCommitReply},
		{"held_commit_request", nativeBoltHoldCommitRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, driver := net.Pipe()
			server, database := net.Pipe()
			for _, conn := range []net.Conn{client, driver, server, database} {
				t.Cleanup(func() { _ = conn.Close() })
				if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
					t.Fatal(err)
				}
			}
			relay := &nativeBoltRelay{mode: tc.mode, hit: make(chan struct{}), release: make(chan struct{})}
			relay.releaseOriginal()
			disconnected := false
			pair := &nativeBoltPair{client: nativeBoltClientConn{client, func() {
				disconnected = true
				select {
				case <-relay.hit:
				default:
					t.Error("driver could observe disconnect before the COMMIT fault was recorded")
				}
			}}, server: server}
			writeDone := make(chan error, 1)
			if tc.mode == nativeBoltLoseCommitReply {
				pair.awaitingCommitReply = true
				go func() {
					_, err := database.Write([]byte{0, 3, 0xb1, 0x70, 0xa0, 0, 0}) // SUCCESS {}
					writeDone <- err
				}()
				relay.serverPump(pair)
			} else {
				relay.arm("DROP CONSTRAINT example")
				pair.sawApplication = true
				go func() {
					_, err := driver.Write([]byte{0, 2, 0xb0, 0x12, 0, 0}) // COMMIT
					writeDone <- err
				}()
				relay.clientPump(pair)
			}
			if err := <-writeDone; err != nil || !disconnected {
				t.Fatalf("fault did not disconnect the driver: disconnected=%t, write error=%v", disconnected, err)
			}
		})
	}
}

func nativeRunnerApp(t *testing.T, f nativeRunnerFixture, name, label string, properties []string, constraint bool, want bool) int64 {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	ticker := time.NewTicker(30 * time.Millisecond)
	defer ticker.Stop()
	for {
		rows, err := f.http.query(ctx, "SHOW INDEXES YIELD id,name,state,type,entityType,labelsOrTypes,properties,owningConstraint WHERE name=$name RETURN id,name,state,type,entityType,labelsOrTypes,properties,owningConstraint", map[string]any{"name": name})
		if err != nil {
			t.Fatal(err)
		}
		if !want {
			if len(rows) != 0 {
				t.Fatal("native application schema unexpectedly exists")
			}
			if constraint {
				constraints, err := f.http.query(ctx, "SHOW CONSTRAINTS YIELD name WHERE name=$name RETURN name", map[string]any{"name": name})
				if err != nil || len(constraints) != 0 {
					t.Fatalf("expected the uniqueness constraint to be absent: rows=%d, err=%v", len(constraints), err)
				}
			}
			return 0
		}
		if len(rows) == 1 && nativeCatalogString(t, rows[0], "state") == "ONLINE" {
			row := rows[0]
			var id int64
			if json.Unmarshal(row["id"], &id) != nil || nativeCatalogString(t, row, "type") != "RANGE" || nativeCatalogString(t, row, "entityType") != "NODE" || !slices.Equal(nativeCatalogStrings(t, row, "labelsOrTypes"), []string{label}) || !slices.Equal(nativeCatalogStrings(t, row, "properties"), properties) {
				t.Fatal("native application index metadata differs from approved catalog")
			}
			if constraint {
				if nativeCatalogString(t, row, "owningConstraint") != name {
					t.Fatal("native uniqueness backing index has a different owner")
				}
				constraints, err := f.http.query(ctx, "SHOW CONSTRAINTS YIELD name,type,labelsOrTypes,properties,ownedIndex WHERE name=$name RETURN name,type,labelsOrTypes,properties,ownedIndex", map[string]any{"name": name})
				if err != nil || len(constraints) != 1 || nativeCatalogString(t, constraints[0], "type") != "UNIQUENESS" || nativeCatalogString(t, constraints[0], "ownedIndex") != name || !slices.Equal(nativeCatalogStrings(t, constraints[0], "labelsOrTypes"), []string{label}) || !slices.Equal(nativeCatalogStrings(t, constraints[0], "properties"), properties) {
					t.Fatal("native uniqueness constraint metadata differs from approved catalog")
				}
			} else if !bytes.Equal(row["owningConstraint"], []byte("null")) {
				t.Fatal("ordinary native range index unexpectedly belongs to a constraint")
			}
			return id
		}
		select {
		case <-ctx.Done():
			t.Fatal("native application schema did not reach ONLINE")
		case <-ticker.C:
		}
	}
}

func TestNativeNeo4jRunnerLifecycle(t *testing.T) {
	f := nativeRunnerSetup(t)
	files, index, constraint, label := nativeRunnerFiles(t, f)
	runner := nativeRunnerOpen(t, f, f.boltURL, files)
	if _, err := runner.Plan(t.Context(), migrate.Up); !errors.Is(err, native.ErrControlState) {
		t.Fatal("uninitialized prediction did not reject missing control state")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := runner.Initialize(ctx); err != nil {
		t.Fatal("native bootstrap failed")
	}
	first := nativeRunnerPlan(t, runner, migrate.Up)
	before := nativeRunnerControlHash(t, f)
	witness := nativeRunnerWitness(t, f)
	if err := runner.Initialize(ctx); err != nil {
		t.Fatal("idempotent native bootstrap failed")
	}
	if plan := nativeRunnerPlan(t, runner, migrate.Up); plan.ID != first.ID || plan.Version != "1" || plan.Cypher != nativeRunnerStatement(t, files, "1", migrate.Up) || plan.Checksum == "" {
		t.Fatal("native plan is unstable or lost exact canonical catalog statement")
	}
	if nativeRunnerControlHash(t, f) != before || nativeRunnerWitness(t, f) != witness {
		t.Fatal("read-only prediction or idempotent bootstrap mutated control state")
	}
	reopened := nativeRunnerOpen(t, f, f.boltURL, files)
	if plan := nativeRunnerPlan(t, reopened, migrate.Up); plan.ID != first.ID {
		t.Fatal("reopened same-target client changed approval identity")
	}
	nativeRunnerExecute(t, runner, first)
	nativeRunnerApp(t, f, index, label, []string{"lastName", "firstName"}, false, true)
	if nativeRunnerWitness(t, f) == witness {
		t.Fatal("successful schema migration did not rotate the exclusive witness")
	}
	if _, err := reopened.Execute(ctx, migrate.Up, first.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatal("stale native approval was accepted")
	}
	second := nativeRunnerPlan(t, reopened, migrate.Up)
	if second.Version != "2" || second.Cypher != nativeRunnerStatement(t, files, "2", migrate.Up) {
		t.Fatal("native history did not advance to the uniqueness migration")
	}
	nativeRunnerExecute(t, reopened, second)
	nativeRunnerApp(t, f, constraint, label, []string{"id"}, true, true)
	status, err := runner.Status(ctx)
	if err != nil || status.Current != "2" || status.Dirty || status.Pending != 0 || len(status.Migrations) != 2 || status.Migrations[0].State != migrate.StateApplied || status.Migrations[1].State != migrate.StateApplied {
		t.Fatal("public native status lost independently verified applied schema history")
	}
	if claim, err := runner.InspectClaim(ctx); err != nil || claim != nil {
		t.Fatal("successful native execution left an unresolved claim")
	}
	if empty := nativeRunnerPlan(t, runner, migrate.Up); empty.Version != "" || empty.Cypher != "" {
		t.Fatal("fully applied native catalog still predicts work")
	}
	for _, version := range []string{"2", "1"} {
		down := nativeRunnerPlan(t, runner, migrate.Down)
		if down.Version != version || down.Cypher != nativeRunnerStatement(t, files, version, migrate.Down) {
			t.Fatal("native rollback lost the exact paired canonical statement")
		}
		nativeRunnerExecute(t, runner, down)
		if _, err := reopened.Execute(ctx, migrate.Down, down.ID); !errors.Is(err, migrate.ErrPlanChanged) {
			t.Fatal("stale native rollback approval was accepted")
		}
	}
	nativeRunnerApp(t, f, index, label, nil, false, false)
	nativeRunnerApp(t, f, constraint, label, nil, true, false)
	status, err = runner.Status(ctx)
	if err != nil || status.Current != "" || status.Dirty || status.Pending != 2 {
		t.Fatal("native rollback history did not return both migrations to pending")
	}
	if nativeRunnerControlHash(t, f) == before {
		t.Fatal("native history did not record completed application and rollback operations")
	}
	nativeRunnerJournalEvents(t, f, 8)
}

func TestNativeNeo4jRunnerRejectsCrossPlanAndSchemaDrift(t *testing.T) {
	f := nativeRunnerSetup(t)
	files, index, _, label := nativeRunnerFiles(t, f)
	runner := nativeRunnerOpen(t, f, f.boltURL, files)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := runner.Initialize(ctx); err != nil {
		t.Fatal("initialize drift fixture failed")
	}
	plan := nativeRunnerPlan(t, runner, migrate.Up)
	before := nativeRunnerControlHash(t, f)
	changed := make(fstest.MapFS, len(files))
	for name, file := range files {
		changed[name] = file
	}
	changed["001_name.up.cypher"] = &fstest.MapFile{Data: []byte(fmt.Sprintf("CREATE RANGE INDEX %s FOR(n:%s) ON(n.firstName,n.lastName)", index, label))}
	other := nativeRunnerOpen(t, f, f.boltURL, changed)
	if _, err := other.Execute(ctx, migrate.Up, plan.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatal("approval from another ordered catalog plan was accepted")
	}
	if nativeRunnerControlHash(t, f) != before {
		t.Fatal("cross-plan rejection mutated durable control state")
	}
	nativeRunnerApp(t, f, index, label, nil, false, false)
	nativeRunnerExecute(t, runner, plan)
	if _, err := other.Plan(ctx, migrate.Up); !errors.Is(err, migrate.ErrChecksumMismatch) {
		t.Fatal("applied native catalog drift was accepted")
	}
	down := nativeRunnerPlan(t, runner, migrate.Down)
	oldID := nativeRunnerApp(t, f, index, label, []string{"lastName", "firstName"}, false, true)
	before = nativeRunnerControlHash(t, f)
	if _, err := f.http.query(ctx, "DROP INDEX "+nativeRunnerQuote(index), nil); err != nil {
		t.Fatal("drop exclusively owned application index for physical identity probe failed")
	}
	if _, err := f.http.query(ctx, nativeRunnerStatement(t, files, "1", migrate.Up), nil); err != nil {
		t.Fatal("recreate exclusively owned application index failed")
	}
	if newID := nativeRunnerApp(t, f, index, label, []string{"lastName", "firstName"}, false, true); newID == oldID {
		t.Fatal("owned schema replacement did not change physical index identity")
	}
	if _, err := runner.Execute(ctx, migrate.Down, down.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatal("approval survived physical replacement of its application schema")
	}
	if nativeRunnerControlHash(t, f) != before {
		t.Fatal("rejected physical schema drift mutated durable control state")
	}
	nativeRunnerApp(t, f, index, label, []string{"lastName", "firstName"}, false, true)
}

func TestNativeNeo4jRunnerConcurrentClients(t *testing.T) {
	f := nativeRunnerSetup(t)
	files, index, _, label := nativeRunnerFiles(t, f)
	a, b := nativeRunnerOpen(t, f, f.boltURL, files), nativeRunnerOpen(t, f, f.boltURL, files)
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	initialize := make(chan struct{})
	initialized := make(chan error, 2)
	var bootstrap sync.WaitGroup
	for _, runner := range []*native.Runner{a, b} {
		bootstrap.Go(func() { <-initialize; initialized <- runner.Initialize(ctx) })
	}
	close(initialize)
	bootstrap.Wait()
	close(initialized)
	nilCount := 0
	var initErrors []error
	for err := range initialized {
		if err == nil {
			nilCount++
		} else {
			initErrors = append(initErrors, err)
		}
	}
	t.Logf("joined initializer outcomes: nil=%d error=%d vendor_error_codes=%v", nilCount, len(initErrors), f.codes.snapshot())
	if len(initErrors) != 0 {
		// All initializer workers have joined before these independent reads.
		for _, query := range []string{
			"SHOW CONSTRAINTS YIELD name,type,labelsOrTypes,properties,ownedIndex WHERE name='gomigrate_control_key' RETURN type,labelsOrTypes,properties,ownedIndex",
			"SHOW INDEXES YIELD name,state,type,owningConstraint WHERE name='gomigrate_control_key' RETURN state,type,owningConstraint",
			"MATCH(n:GoMigrateControl) RETURN count(n) AS control_nodes",
		} {
			rows, err := f.http.query(ctx, query, nil)
			if err != nil {
				t.Log("independent bootstrap diagnostic read failed")
				continue
			}
			// These projections contain only fixed public names and schema shape.
			raw, err := json.Marshal(rows)
			if err == nil {
				t.Logf("independent bootstrap shape: %s", raw)
			}
		}
		rows, err := f.http.query(ctx, "SHOW INDEXES YIELD name WHERE name STARTS WITH 'gomigrate_' RETURN name", nil)
		if err == nil {
			genesis, witnesses := 0, 0
			for _, row := range rows {
				var name string
				if json.Unmarshal(row["name"], &name) == nil {
					if strings.HasPrefix(name, "gomigrate_genesis_") {
						genesis++
					}
					if strings.HasPrefix(name, "gomigrate_witness_") {
						witnesses++
					}
				}
			}
			t.Logf("independent bootstrap marker counts: genesis=%d witnesses=%d", genesis, witnesses)
		}
		t.Fatalf("simultaneous independent native initializers did not converge: %v", initErrors[0])
	}
	nativeRunnerControlHash(t, f) // Exactly one independently observed singleton.
	nativeRunnerJournalEvents(t, f, 0)
	nativeRunnerGenesis(t, f)
	nativeRunnerWitness(t, f)
	plan := nativeRunnerPlan(t, a, migrate.Up)
	if second := nativeRunnerPlan(t, b, migrate.Up); second.ID != plan.ID {
		t.Fatal("independent same-route clients disagree on native approval")
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	var wg sync.WaitGroup
	for _, runner := range []*native.Runner{a, b} {
		wg.Go(func() { <-start; _, err := runner.Execute(ctx, migrate.Up, plan.ID); results <- err })
	}
	close(start)
	wg.Wait()
	close(results)
	success := 0
	for err := range results {
		if err == nil {
			success++
		} else if !errors.Is(err, migrate.ErrPlanChanged) && !errors.Is(err, migrate.ErrDirty) {
			t.Fatal("native contender returned an unexpected classification")
		}
	}
	if success != 1 {
		t.Fatal("simultaneous independent native clients did not produce exactly one winner")
	}
	nativeRunnerApp(t, f, index, label, []string{"lastName", "firstName"}, false, true)
	nativeRunnerWitness(t, f)
	status, err := a.Status(ctx)
	if err != nil || status.Dirty || status.Current != "1" || status.Pending != 1 {
		t.Fatal("concurrent native execution did not leave one complete clean migration")
	}
	nativeRunnerJournalEvents(t, f, 2)
}

func nativeRunnerFaultExecute(t *testing.T, runner *native.Runner, relay *nativeBoltRelay, plan native.Plan) error {
	t.Helper()
	return nativeBoltFaultCall(t, relay, func(ctx context.Context) error {
		_, err := runner.Execute(ctx, plan.Direction, plan.ID)
		return err
	})
}

func nativeBoltFaultCall(t *testing.T, relay *nativeBoltRelay, call func(context.Context) error) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	result, done := make(chan error, 1), make(chan struct{})
	go func() { defer close(done); result <- call(ctx) }()
	t.Cleanup(func() {
		cancel()
		relay.releaseOriginal()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("faulted native execution did not terminate")
		}
	})
	select {
	case err := <-result:
		select {
		case <-relay.hit:
			return err
		default:
			// The public dirty error has a fixed message. Include the underlying
			// runner errors, which have already been sanitized by the adapter.
			var joined interface{ Unwrap() []error }
			var causes []error
			if errors.As(err, &joined) {
				causes = joined.Unwrap()
			}
			t.Fatalf("native call ended before the COMMIT fault (matched RUNs=%d): %v (causes: %v)", relay.count(), err, causes)
		}
	case <-ctx.Done():
		t.Fatal("faulted native execution did not return before deadline")
	}
	return nil
}

func TestNativeNeo4jRunnerLostCommitReplyResumesDirect(t *testing.T) {
	for _, tc := range []struct {
		name, version  string
		direction      migrate.Direction
		before         int
		unique, exists bool
		current        string
	}{
		{"create range", "1", migrate.Up, 0, false, true, "1"},
		{"drop range", "1", migrate.Down, 1, false, false, ""},
		{"create unique", "2", migrate.Up, 1, true, true, "2"},
		{"drop unique", "2", migrate.Down, 2, true, false, "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := nativeRunnerSetup(t)
			files, index, constraint, label := nativeRunnerFiles(t, f)
			relay := nativeBoltRelayStart(t, f.boltURL, nativeBoltLoseCommitReply)
			runner := nativeRunnerOpen(t, f, relay.address(), files)
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			if err := runner.Initialize(ctx); err != nil {
				t.Fatal("initialize native response-loss fixture failed")
			}
			for i := 0; i < tc.before; i++ {
				nativeRunnerExecute(t, runner, nativeRunnerPlan(t, runner, migrate.Up))
			}
			plan := nativeRunnerPlan(t, runner, tc.direction)
			if plan.Version != tc.version {
				t.Fatal("response-loss fixture selected a different migration")
			}
			direct := nativeRunnerOpen(t, f, f.boltURL, files)
			directPlan := nativeRunnerPlan(t, direct, tc.direction)
			if directPlan.ID == plan.ID || directPlan.Cypher != plan.Cypher {
				t.Fatal("distinct routes did not bind approvals while retaining physical catalog identity")
			}
			before := nativeRunnerControlHash(t, f)
			if _, err := direct.Execute(ctx, tc.direction, plan.ID); !errors.Is(err, migrate.ErrPlanChanged) {
				t.Fatal("approval selected through a different route was accepted")
			}
			if nativeRunnerControlHash(t, f) != before {
				t.Fatal("cross-route approval rejection mutated physical journal state")
			}
			oldWitness := nativeRunnerWitness(t, f)
			relay.arm(plan.Cypher)
			err := nativeRunnerFaultExecute(t, runner, relay, plan)
			if !errors.Is(err, migrate.ErrCommitOutcomeUnknown) || !errors.Is(err, migrate.ErrDirty) {
				t.Fatal("lost successful Bolt COMMIT reply lost unknown and dirty classifications")
			}
			if relay.count() != 1 {
				t.Fatal("official native driver replayed the schema migration body")
			}
			name, properties := index, []string{"lastName", "firstName"}
			if tc.unique {
				name, properties = constraint, []string{"id"}
			}
			physicalID := nativeRunnerApp(t, f, name, label, properties, tc.unique, tc.exists)
			nextWitness := nativeRunnerWitness(t, f)
			if nextWitness == oldWitness {
				t.Fatal("lost COMMIT response did not follow a committed witness transition")
			}
			claim, err := direct.InspectClaim(ctx)
			if err != nil || claim == nil || claim.Version != tc.version || claim.Direction != tc.direction.String() || !claim.Ready || !claim.Witness || claim.PredecessorExists || claim.Statement.Cypher != plan.Cypher || claim.SchemaExists != tc.exists || "gomigrate_witness_"+claim.Token != nextWitness || "gomigrate_witness_"+claim.Predecessor != oldWitness {
				t.Fatal("fresh direct client could not prove the exact committed outstanding claim")
			}
			nativeRunnerJournalEvents(t, f, 2*tc.before+1)
			if err := direct.Resume(ctx); err != nil {
				t.Fatal("fresh direct endpoint could not reconcile a lost reply from the relay route")
			}
			if claim, err := direct.InspectClaim(ctx); err != nil || claim != nil {
				t.Fatal("positive native reconciliation left an outstanding claim")
			}
			status, err := direct.Status(ctx)
			if err != nil || status.Dirty || status.Current != tc.current {
				t.Fatal("direct native reconciliation did not publish the committed version")
			}
			nativeRunnerJournalEvents(t, f, 2*tc.before+2)
			if nativeRunnerWitness(t, f) != nextWitness || nativeRunnerApp(t, f, name, label, properties, tc.unique, tc.exists) != physicalID || relay.count() != 1 {
				t.Fatal("native Resume replayed application DDL or rotated the schema witness")
			}
		})
	}
}

func TestNativeNeo4jRunnerUncommittedTransportLossRemainsDirty(t *testing.T) {
	f := nativeRunnerSetup(t)
	files, index, _, label := nativeRunnerFiles(t, f)
	relay := nativeBoltRelayStart(t, f.boltURL, nativeBoltHoldCommitRequest)
	runner := nativeRunnerOpen(t, f, relay.address(), files)
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	if err := runner.Initialize(ctx); err != nil {
		t.Fatal("initialize native liveness fixture failed")
	}
	plan, oldWitness := nativeRunnerPlan(t, runner, migrate.Up), nativeRunnerWitness(t, f)
	relay.arm(plan.Cypher)
	err := nativeRunnerFaultExecute(t, runner, relay, plan)
	if !errors.Is(err, migrate.ErrCommitOutcomeUnknown) || !errors.Is(err, migrate.ErrDirty) || relay.count() != 1 {
		t.Fatal("held native COMMIT did not preserve an unresolved one-shot claim")
	}
	direct := nativeRunnerOpen(t, f, f.boltURL, files)
	// The original server transaction is still open and can finish; the driver
	// alone has lost its connection. Never clear the journal in this interval.
	short, stop := context.WithTimeout(t.Context(), 300*time.Millisecond)
	err = direct.Resume(short)
	stop()
	if err == nil || !errors.Is(err, migrate.ErrDirty) && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("native recovery cleared an unresolved live transaction")
	}
	relay.releaseOriginal()
	select {
	case <-relay.originalDone:
	case <-time.After(5 * time.Second):
		t.Fatal("owned original Bolt transaction did not close after release")
	}
	// Current Resume is positive-proof-only: a proved predecessor is retained
	// for operator recovery, including after the original transaction rolls back.
	claim, err := direct.InspectClaim(ctx)
	if err != nil || claim == nil || claim.Ready || claim.Witness || !claim.PredecessorExists || claim.SchemaExists {
		t.Fatal("rolled-back native transaction was mistaken for a completed migration")
	}
	before := nativeRunnerControlHash(t, f)
	if err := direct.Resume(ctx); !errors.Is(err, migrate.ErrDirty) {
		t.Fatal("positive-only Resume released an uncommitted claim")
	}
	if _, err := direct.Execute(ctx, migrate.Up, plan.ID); !errors.Is(err, migrate.ErrDirty) {
		t.Fatal("uncommitted native claim permitted blind schema replay")
	}
	if nativeRunnerControlHash(t, f) != before || nativeRunnerWitness(t, f) != oldWitness || relay.count() != 1 {
		t.Fatal("uncommitted recovery changed the journal/witness or replayed schema")
	}
	nativeRunnerApp(t, f, index, label, nil, false, false)
	nativeRunnerJournalEvents(t, f, 1)
	status, err := direct.Status(ctx)
	if err != nil || !status.Dirty || status.Current != "" || status.Migrations[0].State != migrate.StateFailed {
		t.Fatal("native liveness refusal did not preserve failed pending history")
	}
}

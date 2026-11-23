// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package mongodb_test

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/mongodb"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// These tests deliberately accept only an explicitly configured loopback
// deployment. Every database is random, checked absent before use, logged before
// its first write, and dropped on cleanup. No existing database is reused.
func mongoRunnerClient(t *testing.T, dialer options.ContextDialer) *mongo.Client {
	t.Helper()
	uri := os.Getenv("GOMIGRATE_TEST_MONGODB")
	if uri == "" {
		t.Skip("GOMIGRATE_TEST_MONGODB not set (local disposable replica set only)")
	}
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "mongodb" || u.Host == "" {
		t.Fatal("GOMIGRATE_TEST_MONGODB must be a loopback mongodb:// fixture")
	}
	addresses := strings.Split(u.Host, ",")
	if len(addresses) != 1 {
		t.Fatal("native MongoDB integration tests require one loopback seed and directConnection")
	}
	for _, address := range addresses {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			host = strings.Trim(address, "[]")
		}
		ip := net.ParseIP(host)
		if !strings.EqualFold(host, "localhost") && (ip == nil || !ip.IsLoopback()) {
			t.Fatal("native MongoDB integration tests refuse non-loopback fixture hosts")
		}
	}
	if dialer == nil {
		dialer = &net.Dialer{}
	}
	clientOptions := options.Client().ApplyURI(uri).SetDirect(true).SetTimeout(10 * time.Second).
		SetServerSelectionTimeout(5 * time.Second).SetCompressors(nil).SetDialer(mongoLoopbackDialer{next: dialer})
	client, err := mongo.Connect(clientOptions)
	if err != nil {
		t.Fatalf("connect local MongoDB fixture: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := client.Disconnect(ctx); err != nil {
			t.Errorf("disconnect local MongoDB fixture: %v", err)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := client.Ping(ctx, nil); err != nil {
		t.Fatalf("ping local MongoDB fixture: %v", err)
	}
	return client
}

type mongoLoopbackDialer struct{ next options.ContextDialer }

func (d mongoLoopbackDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, errors.New("fixture refuses invalid network destination")
	}
	ip := net.ParseIP(host)
	if !strings.EqualFold(host, "localhost") && (ip == nil || !ip.IsLoopback()) {
		return nil, errors.New("fixture refuses non-loopback network destination")
	}
	return d.next.DialContext(ctx, network, address)
}

func mongoRunnerDatabase(t *testing.T, client *mongo.Client) *mongo.Database {
	t.Helper()
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		t.Fatal(err)
	}
	name := "gomigrate_runner_test_" + hex.EncodeToString(token[:])
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	existing, err := client.ListDatabaseNames(ctx, bson.D{{Key: "name", Value: name}})
	if err != nil || len(existing) != 0 {
		t.Fatalf("cannot establish exclusive ownership of new database %s: existing=%d err=%v", name, len(existing), err)
	}
	db := client.Database(name)
	t.Logf("owned fixture database=%s; owner=%s; termination=test cleanup; action=drop this new database only", name, t.Name())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		t.Logf("dropping exclusively owned fixture database=%s", name)
		if err := db.Drop(ctx); err != nil {
			t.Errorf("cleanup owned fixture database %s: %v", name, err)
		}
	})
	return db
}

func mongoRunner(t *testing.T, db *mongo.Database, catalog *mongodb.Catalog) *mongodb.Runner {
	t.Helper()
	runner, err := mongodb.NewRunner(db, catalog)
	if err != nil {
		t.Fatal(err)
	}
	return runner
}

func mongoCount(t *testing.T, db *mongo.Database, collection string, filter any) int64 {
	t.Helper()
	n, err := db.Collection(collection).CountDocuments(t.Context(), filter)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func mongoHistoryCount(t *testing.T, db *mongo.Database) int64 {
	t.Helper()
	return mongoCount(t, db, "gomigrate_history", bson.D{{Key: "_id", Value: bson.D{{Key: "$ne", Value: "__coordinator"}}}})
}

func mongoPlan(t *testing.T, runner *mongodb.Runner, request mongodb.Request) mongodb.Plan {
	t.Helper()
	plan, err := runner.Plan(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if plan.ID == "" {
		t.Fatal("plan has no approval identity")
	}
	return plan
}

func TestRunnerNativeLifecycleAndReadOnlyPlan(t *testing.T) {
	client := mongoRunnerClient(t, nil)
	db := mongoRunnerDatabase(t, client)
	catalog := openCatalog(t, map[string]string{
		"1_seed.up.json":   `[{"insert":"items","documents":[{"_id":"keeper","kind":"keep"},{"_id":"selected","kind":"remove"}]}]`,
		"1_seed.down.json": `[{"delete":"items","deletes":[{"q":{"kind":"remove"},"limit":1}]}]`,
	})
	runner := mongoRunner(t, db, catalog)
	up := mongodb.Request{Direction: migrate.Up}
	if _, err := runner.Plan(t.Context(), up); !errors.Is(err, migrate.ErrApprovalTarget) {
		t.Fatalf("uninitialized Plan error = %v, want ErrApprovalTarget", err)
	}
	names, err := db.ListCollectionNames(t.Context(), bson.D{})
	if err != nil || len(names) != 0 {
		t.Fatalf("read-only Plan created collections: %v, err=%v", names, err)
	}
	initializers := []*mongodb.Runner{runner, mongoRunner(t, db, catalog)}
	initializeStart := make(chan struct{})
	initializeResults := make(chan error, len(initializers))
	for _, initializer := range initializers {
		go func() {
			<-initializeStart
			initializeResults <- initializer.Initialize(t.Context())
		}()
	}
	close(initializeStart)
	initializeFailed := false
	for range initializers {
		if err := <-initializeResults; err != nil {
			initializeFailed = true
			t.Errorf("concurrent Initialize failed: %v", err)
		}
	}
	if initializeFailed {
		t.FailNow()
	}
	first := mongoPlan(t, runner, up)
	if other := mongoPlan(t, initializers[1], up); first.ID != other.ID {
		t.Fatal("concurrent initializers did not preserve the same coordinator and plan identity")
	}
	if err := runner.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	second := mongoPlan(t, runner, up)
	if first.ID != second.ID || len(second.Migrations) != 1 {
		t.Fatalf("Initialize changed an existing approval: %s / %s", first.ID, second.ID)
	}
	if _, err := runner.Execute(t.Context(), up, second.ID); err != nil {
		t.Fatal(err)
	}
	if got := mongoCount(t, db, "items", bson.D{}); got != 2 {
		t.Fatalf("application documents=%d, want 2", got)
	}
	if got := mongoHistoryCount(t, db); got != 1 {
		t.Fatalf("history documents=%d, want 1", got)
	}
	// A new runner reads committed history instead of replaying the catalog.
	reopened := mongoRunner(t, db, catalog)
	if plan := mongoPlan(t, reopened, up); len(plan.Migrations) != 0 {
		t.Fatal("reopened runner lost applied history")
	}
	if err := reopened.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := mongoHistoryCount(t, db); got != 1 {
		t.Fatal("idempotent Initialize reset applied history")
	}
	down := mongodb.Request{Direction: migrate.Down, Steps: 1}
	plan := mongoPlan(t, reopened, down)
	if len(plan.Migrations) != 1 {
		t.Fatal("Down did not plan the applied migration")
	}
	if _, err := reopened.Execute(t.Context(), down, plan.ID); err != nil {
		t.Fatal(err)
	}
	if got := mongoCount(t, db, "items", bson.D{}); got != 1 {
		t.Fatalf("targeted Down left %d application documents, want 1", got)
	}
	if got := mongoCount(t, db, "items", bson.D{{Key: "_id", Value: "keeper"}}); got != 1 {
		t.Fatal("Down removed the unmatched keeper")
	}
	if got := mongoHistoryCount(t, db); got != 0 {
		t.Fatal("Down did not remove applied history")
	}
}

func TestRunnerNativeApprovalIsDatabaseBound(t *testing.T) {
	client := mongoRunnerClient(t, nil)
	a, b := mongoRunnerDatabase(t, client), mongoRunnerDatabase(t, client)
	catalog := openCatalog(t, map[string]string{"1_seed.up.json": `[{"insert":"items","documents":[{"_id":"approved"}]}]`})
	ra, rb := mongoRunner(t, a, catalog), mongoRunner(t, b, catalog)
	for _, runner := range []*mongodb.Runner{ra, rb} {
		if err := runner.Initialize(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	request := mongodb.Request{Direction: migrate.Up}
	pa, pb := mongoPlan(t, ra, request), mongoPlan(t, rb, request)
	if pa.ID == pb.ID {
		t.Fatal("different databases received the same approval identity")
	}
	if _, err := rb.Execute(t.Context(), request, pa.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("cross-database approval error=%v, want ErrPlanChanged", err)
	}
	if mongoCount(t, b, "items", bson.D{}) != 0 || mongoHistoryCount(t, b) != 0 {
		t.Fatal("cross-database approval wrote application data or history")
	}
	if _, err := rb.Execute(t.Context(), request, pb.ID); err != nil {
		t.Fatal(err)
	}
}

func TestRunnerNativeConcurrentApprovalHasOneWinner(t *testing.T) {
	client := mongoRunnerClient(t, nil)
	db := mongoRunnerDatabase(t, client)
	catalog := openCatalog(t, map[string]string{"1_seed.up.json": `[{"insert":"items","documents":[{"_id":"once"}]}]`})
	runners := []*mongodb.Runner{mongoRunner(t, db, catalog), mongoRunner(t, db, catalog)}
	if err := runners[0].Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	request := mongodb.Request{Direction: migrate.Up}
	plan := mongoPlan(t, runners[0], request)
	start := make(chan struct{})
	results := make(chan error, len(runners))
	var wg sync.WaitGroup
	for _, runner := range runners {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := runner.Execute(t.Context(), request, plan.ID)
			results <- err
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	winners := 0
	for err := range results {
		if err == nil {
			winners++
		} else if !errors.Is(err, migrate.ErrPlanChanged) && !errors.Is(err, migrate.ErrLockTimeout) {
			t.Errorf("concurrent loser returned unexpected error: %v", err)
		}
	}
	if winners != 1 || mongoCount(t, db, "items", bson.D{}) != 1 || mongoHistoryCount(t, db) != 1 {
		t.Fatalf("approval produced %d successful executors; want exactly one committed batch", winners)
	}
	if _, err := runners[1].Execute(t.Context(), request, plan.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("stale winner approval error=%v, want ErrPlanChanged", err)
	}
}

func TestRunnerNativeWriteErrorsAbortEarlierWritesAndHistory(t *testing.T) {
	client := mongoRunnerClient(t, nil)
	db := mongoRunnerDatabase(t, client)
	catalog := openCatalog(t, map[string]string{
		"1_earlier.up.json": `[{"insert":"items","documents":[{"_id":"earlier"}]}]`,
		"2_failure.up.json": `[{"insert":"items","documents":[{"_id":"duplicate"},{"_id":"later"}],"ordered":false}]`,
	})
	runner := mongoRunner(t, db, catalog)
	if err := runner.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Collection("items").InsertOne(t.Context(), bson.D{{Key: "_id", Value: "duplicate"}}); err != nil {
		t.Fatal(err)
	}
	request := mongodb.Request{Direction: migrate.Up}
	plan := mongoPlan(t, runner, request)
	if _, err := runner.Execute(t.Context(), request, plan.ID); err == nil {
		t.Fatal("duplicate-key writeErrors were accepted as a successful command")
	}
	if mongoCount(t, db, "items", bson.D{}) != 1 || mongoCount(t, db, "items", bson.D{{Key: "_id", Value: "duplicate"}}) != 1 {
		t.Fatal("failed batch retained earlier/later writes or removed the original document")
	}
	if mongoHistoryCount(t, db) != 0 {
		t.Fatal("failed batch committed migration history")
	}
	if next := mongoPlan(t, mongoRunner(t, db, catalog), request); len(next.Migrations) != 2 {
		t.Fatal("failed batch did not leave both migrations pending after reopening")
	}
}

func TestRunnerNativeCreateIndexesAndTargetedUpdate(t *testing.T) {
	client := mongoRunnerClient(t, nil)
	db := mongoRunnerDatabase(t, client)
	catalog := openCatalog(t, map[string]string{
		"1_profiles.up.json": `[
{"create":"profiles"},
{"createIndexes":"profiles","indexes":[{"key":{"second":1,"first":-1},"name":"ordered_keys"}]},
{"insert":"profiles","documents":[{"_id":"keeper","kind":"keep","counter":{"$numberLong":"1"}},{"_id":"selected","kind":"update-only","counter":{"$numberLong":"1"}}]},
{"update":"profiles","updates":[{"q":{"kind":"update-only"},"u":{"$inc":{"counter":{"$numberLong":"1"}}},"multi":false}]}]`,
	})
	runner := mongoRunner(t, db, catalog)
	if err := runner.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	request := mongodb.Request{Direction: migrate.Up}
	plan := mongoPlan(t, runner, request)
	if _, err := runner.Execute(t.Context(), request, plan.ID); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []struct {
		id      string
		counter int64
	}{{"keeper", 1}, {"selected", 2}} {
		var document struct {
			Counter int64 `bson:"counter"`
		}
		if err := db.Collection("profiles").FindOne(t.Context(), bson.D{{Key: "_id", Value: expected.id}}).Decode(&document); err != nil || document.Counter != expected.counter {
			t.Fatalf("targeted update for %s: counter=%d, want %d, err=%v", expected.id, document.Counter, expected.counter, err)
		}
	}
	cursor, err := db.Collection("profiles").Indexes().List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := cursor.Close(t.Context()); err != nil {
			t.Errorf("close native index cursor: %v", err)
		}
	}()
	var indexes []bson.Raw
	if err := cursor.All(t.Context(), &indexes); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, index := range indexes {
		if index.Lookup("name").StringValue() != "ordered_keys" {
			continue
		}
		fields, err := index.Lookup("key").Document().Elements()
		if err != nil || len(fields) != 2 || fields[0].Key() != "second" || fields[1].Key() != "first" {
			t.Fatal("native createIndexes changed compound key order")
		}
		found = true
	}
	if !found || mongoHistoryCount(t, db) != 1 {
		t.Fatal("transactional collection/index creation or migration history was not committed")
	}
}

func TestRunnerNativeRejectsIncompatibleHistoryCollection(t *testing.T) {
	client := mongoRunnerClient(t, nil)
	catalog := openCatalog(t, map[string]string{"1_seed.up.json": `[{"insert":"items","documents":[{"_id":"approved"}]}]`})
	for _, mode := range []string{"non-simple collation", "unique secondary index", "TTL secondary index", "foreign rows without coordinator"} {
		t.Run(mode, func(t *testing.T) {
			db := mongoRunnerDatabase(t, client)
			createOptions := options.CreateCollection()
			if mode == "non-simple collation" {
				createOptions.SetCollation(&options.Collation{Locale: "en", Alternate: "shifted"})
			}
			if err := db.CreateCollection(t.Context(), "gomigrate_history", createOptions); err != nil {
				t.Fatal(err)
			}
			history := db.Collection("gomigrate_history")
			switch mode {
			case "unique secondary index":
				_, err := history.Indexes().CreateOne(t.Context(), mongo.IndexModel{
					Keys: bson.D{{Key: "owner", Value: 1}}, Options: options.Index().SetName("foreign_unique").SetUnique(true),
				})
				if err != nil {
					t.Fatal(err)
				}
			case "TTL secondary index":
				_, err := history.Indexes().CreateOne(t.Context(), mongo.IndexModel{
					Keys: bson.D{{Key: "eventTime", Value: 1}}, Options: options.Index().SetName("foreign_ttl").SetExpireAfterSeconds(3600),
				})
				if err != nil {
					t.Fatal(err)
				}
			case "foreign rows without coordinator":
				if _, err := history.InsertOne(t.Context(), bson.D{{Key: "_id", Value: "foreign"}, {Key: "owner", Value: "fixture"}}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.Collection("fixture_data").InsertOne(t.Context(), bson.D{{Key: "_id", Value: "untouched"}, {Key: "value", Value: "preserve"}}); err != nil {
				t.Fatal(err)
			}
			type metadataSnapshot struct {
				options bson.Raw
				indexes []bson.Raw
				rows    []bson.Raw
			}
			snapshot := func() metadataSnapshot {
				t.Helper()
				specs, err := db.ListCollectionSpecifications(t.Context(), bson.D{{Key: "name", Value: "gomigrate_history"}})
				if err != nil || len(specs) != 1 {
					t.Fatalf("read fixture collection options: count=%d err=%v", len(specs), err)
				}
				result := metadataSnapshot{options: append(bson.Raw(nil), specs[0].Options...)}
				indexes, err := history.Indexes().List(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				readErr := indexes.All(t.Context(), &result.indexes)
				closeErr := indexes.Close(t.Context())
				if readErr != nil || closeErr != nil {
					t.Fatalf("snapshot fixture indexes: read=%v close=%v", readErr, closeErr)
				}
				rows, err := history.Find(t.Context(), bson.D{}, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))
				if err != nil {
					t.Fatal(err)
				}
				readErr = rows.All(t.Context(), &result.rows)
				closeErr = rows.Close(t.Context())
				if readErr != nil || closeErr != nil {
					t.Fatalf("snapshot fixture rows: read=%v close=%v", readErr, closeErr)
				}
				return result
			}
			before := snapshot()
			runner := mongoRunner(t, db, catalog)
			if err := runner.Initialize(t.Context()); err == nil {
				t.Error("bootstrap accepted incompatible preexisting history metadata")
			}
			if got := mongoCount(t, db, "gomigrate_history", bson.D{{Key: "_id", Value: "__coordinator"}}); got != 0 {
				t.Error("rejected bootstrap inserted a new coordinator")
			}
			if after := snapshot(); !reflect.DeepEqual(before, after) {
				t.Error("bootstrap changed preexisting history collection options, indexes or BSON rows")
			}
			if got := mongoCount(t, db, "fixture_data", bson.D{{Key: "_id", Value: "untouched"}, {Key: "value", Value: "preserve"}}); got != 1 {
				t.Error("bootstrap changed preexisting application fixture data")
			}
		})
	}
}

// The dialer loses only complete replies correlated to commit request IDs.
// It touches no server settings or other client's connections. Compression is
// disabled above so OP_MSG commands can be inspected without altering them.
type mongoCommitReplyLoss struct {
	lost              atomic.Int32
	bodies            atomic.Int32
	badCommit         atomic.Bool
	mu                sync.Mutex
	transaction       string
	cancelAfterSecond context.CancelFunc
}

func (d *mongoCommitReplyLoss) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	return &mongoCommitReplyConn{Conn: conn, owner: d, commitIDs: make(map[int32]bool)}, nil
}

type mongoCommitReplyConn struct {
	net.Conn
	owner     *mongoCommitReplyLoss
	mu        sync.Mutex
	writeBuf  []byte
	commitIDs map[int32]bool
	readMu    sync.Mutex
	readBuf   []byte
}

func (c *mongoCommitReplyConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writeBuf = append(c.writeBuf, p[:n]...)
	for len(c.writeBuf) >= 16 {
		size := int(binary.LittleEndian.Uint32(c.writeBuf[:4]))
		if size < 16 || size > 64<<20 {
			c.writeBuf = nil
			break
		}
		if len(c.writeBuf) < size {
			break
		}
		frame := c.writeBuf[:size]
		// OP_MSG: header16, flags4, kind0, then the BSON command document.
		if binary.LittleEndian.Uint32(frame[12:16]) == 2013 && len(frame) >= 26 && frame[20] == 0 {
			docSize := int(binary.LittleEndian.Uint32(frame[21:25]))
			if docSize >= 5 && docSize <= len(frame)-21 {
				raw := bson.Raw(frame[21 : 21+docSize])
				elements, decodeErr := raw.Elements()
				if decodeErr == nil && len(elements) != 0 {
					switch elements[0].Key() {
					case "commitTransaction":
						requestID := int32(binary.LittleEndian.Uint32(frame[4:8]))
						c.commitIDs[requestID] = true
						lsid, txn := raw.Lookup("lsid"), raw.Lookup("txnNumber")
						identity := string(append(append([]byte(nil), lsid.Value...), txn.Value...))
						c.owner.mu.Lock()
						if lsid.Type != bson.TypeEmbeddedDocument || txn.Type != bson.TypeInt64 || (c.owner.transaction != "" && identity != c.owner.transaction) {
							c.owner.badCommit.Store(true)
						}
						c.owner.transaction = identity
						c.owner.mu.Unlock()
					case "insert":
						if value := raw.Lookup("insert"); value.Type == bson.TypeString && value.StringValue() == "items" {
							c.owner.bodies.Add(1)
						}
					}
				}
			}
		}
		c.writeBuf = c.writeBuf[size:]
	}
	return n, err
}

func (c *mongoCommitReplyConn) Read(p []byte) (int, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	if len(p) == 0 {
		return 0, nil
	}
	if len(c.readBuf) == 0 {
		var header [16]byte
		if _, err := io.ReadFull(c.Conn, header[:]); err != nil {
			return 0, err
		}
		size := int(binary.LittleEndian.Uint32(header[:4]))
		if size < 16 || size > 64<<20 {
			return 0, errors.New("fixture received invalid MongoDB wire frame")
		}
		frame := make([]byte, size)
		copy(frame, header[:])
		if _, err := io.ReadFull(c.Conn, frame[16:]); err != nil {
			return 0, err
		}
		responseTo := int32(binary.LittleEndian.Uint32(header[8:12]))
		c.mu.Lock()
		drop := c.commitIDs[responseTo]
		delete(c.commitIDs, responseTo)
		c.mu.Unlock()
		if drop {
			if c.owner.lost.Add(1) == 2 && c.owner.cancelAfterSecond != nil {
				// One retry proves repeated commits preserve transaction identity;
				// then cancel this invocation instead of generating a retry storm.
				c.owner.cancelAfterSecond()
			}
			_ = c.Close()
			return 0, io.EOF
		}
		c.readBuf = frame
	}
	n := copy(p, c.readBuf)
	c.readBuf = c.readBuf[n:]
	return n, nil
}

func TestRunnerNativeLostCommitReplyIsOutcomeUnknown(t *testing.T) {
	// The ordinary client owns cleanup and observes durable server state after
	// the faulting client loses the commit response.
	observer := mongoRunnerClient(t, nil)
	db := mongoRunnerDatabase(t, observer)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	fault := &mongoCommitReplyLoss{cancelAfterSecond: cancel}
	client := mongoRunnerClient(t, fault)
	catalog := openCatalog(t, map[string]string{"1_seed.up.json": `[{"insert":"items","documents":[{"_id":"committed"}]}]`})
	runner := mongoRunner(t, client.Database(db.Name()), catalog)
	if err := runner.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	request := mongodb.Request{Direction: migrate.Up}
	plan := mongoPlan(t, runner, request)
	_, err := runner.Execute(ctx, request, plan.ID)
	if fault.lost.Load() == 0 {
		t.Fatal("fault fixture never observed and dropped a real commit reply")
	}
	if !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
		t.Fatalf("lost commit response error=%v, want ErrCommitOutcomeUnknown", err)
	}
	if fault.bodies.Load() != 1 || fault.badCommit.Load() {
		t.Fatalf("commit retry changed session/transaction or replayed application body: bodies=%d invalidCommitIdentity=%t", fault.bodies.Load(), fault.badCommit.Load())
	}
	if mongoCount(t, db, "items", bson.D{}) != 1 || mongoHistoryCount(t, db) != 1 {
		t.Fatal("the acknowledged-on-server commit did not retain application data and history together")
	}
	if pending := mongoPlan(t, mongoRunner(t, db, catalog), request); len(pending.Migrations) != 0 {
		t.Fatal("observer replayed a migration after an unknown but durable commit")
	}
	t.Logf("dropped %d native commit replies; observer confirmed committed application data and history", fault.lost.Load())
}

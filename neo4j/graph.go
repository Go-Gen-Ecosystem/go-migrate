// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package neo4j

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/url"
	"path"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	bolt "github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

// ErrDatabase means a Bolt request failed. Server messages and connection
// strings can contain credentials or source text and are kept out of this error.
var ErrDatabase = errors.New("Neo4j database request failed")

const defaultDatabaseTimeout = time.Minute

var errIndexPopulating = errors.New("Neo4j index is still populating")

// Preserve this one server classification without exposing the server's
// statement, parameters or message. Only bootstrap observation uses it.
var errBootstrapDeadlock = errors.New("Neo4j transaction deadlock")

type graphTx interface {
	rows(context.Context, string, map[string]any) ([]*bolt.Record, error)
	exec(context.Context, string, map[string]any) error
}

type graph interface {
	read(context.Context, func(graphTx, string) error) error
	write(context.Context, func(graphTx, string) error) error
}

type boltGraph struct {
	driver   bolt.Driver
	database string
	route    string
}

func newGraph(driver bolt.Driver, database string) (*boltGraph, error) {
	if driver == nil || !validDatabaseName(database) {
		return nil, migrate.ErrInvalidArgument
	}
	route, err := targetRoute(driver.Target())
	if err != nil {
		return nil, err
	}
	return &boltGraph{driver: driver, database: database, route: route}, nil
}

// planScope binds an approval to the route and the operator's database
// selector. They may change independently of the physical journal's identity.
func (g *boltGraph) planScope() string {
	h := sha256.Sum256([]byte("go-migrate/neo4j/route/v1\x00" + g.route + "\x00" + g.database))
	return hex.EncodeToString(h[:])
}

func validDatabaseName(name string) bool {
	return name != "" && len(name) <= 65535 && utf8.ValidString(name) && name == strings.TrimSpace(name) &&
		!strings.EqualFold(name, "system") && strings.IndexFunc(name, unicode.IsControl) < 0
}

func targetRoute(target url.URL) (string, error) {
	var address string
	switch target.Scheme {
	case "bolt+unix":
		if target.Host != "" || target.User != nil || !path.IsAbs(target.Path) || target.RawQuery != "" {
			return "", migrate.ErrInvalidArgument
		}
		address = target.Path
	case "neo4j", "neo4j+s", "neo4j+ssc", "bolt", "bolt+s", "bolt+ssc":
		if target.Hostname() == "" || (target.Path != "" && target.Path != "/") {
			return "", migrate.ErrInvalidArgument
		}
		port := target.Port()
		if port == "" {
			port = "7687"
		}
		// DNS names are case insensitive. An IPv6 zone names a local network
		// interface, whose case can select a different route.
		host, zone, scoped := strings.Cut(target.Hostname(), "%")
		host = strings.ToLower(host)
		if scoped {
			host += "%" + zone
		}
		address = net.JoinHostPort(host, port)
	default:
		return "", migrate.ErrInvalidArgument
	}
	if target.Opaque != "" || target.Fragment != "" {
		return "", migrate.ErrInvalidArgument
	}
	// Neo4j routing contexts can select different deployment targets behind
	// the same host. Bind their canonical values without retaining them.
	query, err := url.ParseQuery(target.RawQuery)
	if err != nil {
		return "", migrate.ErrInvalidArgument
	}
	h := sha256.Sum256([]byte(target.Scheme + "://" + address + "\x00" + query.Encode()))
	return hex.EncodeToString(h[:]), nil
}

func (g *boltGraph) read(ctx context.Context, fn func(graphTx, string) error) error {
	return g.transact(ctx, false, fn)
}

func (g *boltGraph) write(ctx context.Context, fn func(graphTx, string) error) error {
	return g.transact(ctx, true, fn)
}

func (g *boltGraph) transact(ctx context.Context, write bool, fn func(graphTx, string) error) error {
	if ctx == nil || fn == nil {
		return migrate.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Bound a lock wait even when a caller uses context.Background. An
	// explicit deadline can allow more time for intentional long-running DDL.
	deadline, ok := ctx.Deadline()
	if !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultDatabaseTimeout)
		defer cancel()
		deadline, _ = ctx.Deadline()
	}
	// Use the writer even for inspection. Every transaction reads its own
	// resolved database identity before inspecting or mutating control state.
	session := g.driver.NewSession(ctx, bolt.SessionConfig{DatabaseName: g.database, AccessMode: bolt.AccessModeWrite})
	defer closeBolt(ctx, session.Close)
	timeout := time.Until(deadline)
	if timeout <= 0 {
		return context.DeadlineExceeded
	}
	tx, err := session.BeginTransaction(ctx, bolt.WithTxTimeout(max(timeout, time.Millisecond)))
	if err != nil {
		return databaseError(ctx, err)
	}
	defer closeBolt(ctx, tx.Close)
	conn := boltTx{tx}
	identity, err := storeIdentity(ctx, conn)
	if err != nil {
		return err
	}
	if err := fn(conn, identity); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil || !write {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		// A connection failure or a bookmark consumer error can follow a
		// committed change. The caller must reconcile it on a new session.
		return errors.Join(migrate.ErrCommitOutcomeUnknown, databaseError(ctx, err))
	}
	return nil
}

func closeBolt(parent context.Context, close func(context.Context) error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 5*time.Second)
	defer cancel()
	_ = close(ctx)
}

// A committed CREATE can return before Neo4j finishes populating the index.
// Repeat only the completion check for that exact schema transition.
func waitForOnline(ctx context.Context, check func(context.Context) error) error {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultDatabaseTimeout)
		defer cancel()
	}
	for delay := 50 * time.Millisecond; ; delay = min(2*delay, time.Second) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := check(ctx); !errors.Is(err, errIndexPopulating) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

func storeIdentity(ctx context.Context, tx graphTx) (string, error) {
	rows, err := tx.rows(ctx, "CALL db.info() YIELD id, name RETURN id, name", nil)
	if err != nil {
		return "", errors.Join(migrate.ErrApprovalTarget, err)
	}
	if len(rows) != 1 || rows[0] == nil || len(rows[0].Keys) != 2 || len(rows[0].Values) != 2 {
		return "", migrate.ErrApprovalTarget
	}
	id, nullID, idErr := bolt.GetRecordValue[string](rows[0], "id")
	name, nullName, nameErr := bolt.GetRecordValue[string](rows[0], "name")
	if idErr != nil || nameErr != nil || nullID || nullName || !validDatabaseName(name) || len(id) != sha256.Size*2 {
		return "", migrate.ErrApprovalTarget
	}
	var store [sha256.Size]byte
	if _, err := hex.Decode(store[:], []byte(id)); err != nil || store == ([sha256.Size]byte{}) {
		return "", migrate.ErrApprovalTarget
	}
	h := sha256.Sum256([]byte("go-migrate/neo4j/store/v1\x00" + name + "\x00" + string(store[:])))
	return hex.EncodeToString(h[:]), nil
}

type boltTx struct{ tx bolt.ExplicitTransaction }

func (b boltTx) rows(ctx context.Context, query string, params map[string]any) ([]*bolt.Record, error) {
	result, err := b.tx.Run(ctx, query, params)
	if err != nil {
		return nil, databaseError(ctx, err)
	}
	var rows []*bolt.Record
	for result.Next(ctx) {
		// Native control queries project bounded rows. Abort malformed metadata
		// before accumulating an unbounded result from a foreign schema.
		if len(rows) >= 1024 {
			return nil, ErrDatabase
		}
		rows = append(rows, result.Record())
	}
	if err := result.Err(); err != nil {
		return nil, databaseError(ctx, err)
	}
	return rows, nil
}

func (b boltTx) exec(ctx context.Context, query string, params map[string]any) error {
	result, err := b.tx.Run(ctx, query, params)
	if err == nil {
		_, err = result.Consume(ctx)
	}
	return databaseError(ctx, err)
}

func databaseError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if cause := ctx.Err(); cause != nil {
		return errors.Join(ErrDatabase, cause)
	}
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, cause) {
			return errors.Join(ErrDatabase, cause)
		}
	}
	var server *bolt.Neo4jError
	if errors.As(err, &server) && server != nil && server.Code == "Neo.TransientError.Transaction.DeadlockDetected" {
		return errors.Join(ErrDatabase, errBootstrapDeadlock)
	}
	return ErrDatabase
}

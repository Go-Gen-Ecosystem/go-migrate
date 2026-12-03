// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package clickhouse_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	goch "github.com/ClickHouse/clickhouse-go/v2"
	evidence "github.com/go-gen-ecosystem/go-migrate/clickhouse"
	"github.com/go-gen-ecosystem/go-migrate/internal/cli"
)

type nativeDDLFixture struct {
	nodes                   [2]*sql.DB
	addresses               [2]string
	cluster, user, password string
}

// Opt-in is deliberately limited to the owner's disposable loopback fixture.
// This helper never starts, stops, pauses or reconfigures a server or Keeper.
func nativeDDLClients(t *testing.T) nativeDDLFixture {
	t.Helper()
	addresses := [2]string{os.Getenv("GOMIGRATE_TEST_CLICKHOUSE_NATIVE1"), os.Getenv("GOMIGRATE_TEST_CLICKHOUSE_NATIVE2")}
	if addresses[0] == "" && addresses[1] == "" {
		t.Skip("local disposable two-node ClickHouse fixture not configured")
	}
	if os.Getenv("GOMIGRATE_TEST_CLICKHOUSE_DISPOSABLE") != "1" {
		t.Fatal("native ClickHouse tests require explicit disposable-fixture opt-in")
	}
	f := nativeDDLFixture{addresses: addresses, cluster: os.Getenv("GOMIGRATE_TEST_CLICKHOUSE_CLUSTER"), user: os.Getenv("GOMIGRATE_TEST_CLICKHOUSE_USER"), password: os.Getenv("GOMIGRATE_TEST_CLICKHOUSE_PASSWORD")}
	if f.cluster == "" {
		f.cluster = "gomigrate_fixture"
	}
	if f.user == "" {
		f.user = "default"
	}
	if !regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`).MatchString(f.cluster) {
		t.Fatal("invalid local fixture cluster identifier")
	}
	for i, address := range addresses {
		if !nativeLoopbackAddress(address) {
			t.Fatal("native ClickHouse fixtures must use explicit loopback host:port endpoints")
		}
		db := goch.OpenDB(&goch.Options{Protocol: goch.Native, Addr: []string{address}, Auth: goch.Auth{Database: "default", Username: f.user, Password: f.password}, DialTimeout: 5 * time.Second,
			DialContext: func(ctx context.Context, address string) (net.Conn, error) {
				if !nativeLoopbackAddress(address) {
					return nil, errors.New("fixture refuses non-loopback destination")
				}
				return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", address)
			},
		})
		db.SetMaxOpenConns(2)
		db.SetMaxIdleConns(2)
		f.nodes[i] = db
		t.Cleanup(func() {
			if err := db.Close(); err != nil {
				t.Error("close owned ClickHouse fixture client failed")
			}
		})
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		err := db.PingContext(ctx)
		cancel()
		if err != nil {
			t.Fatal("ping owned ClickHouse fixture failed")
		}
	}
	var identities [2]string
	for i, db := range f.nodes {
		if err := db.QueryRowContext(t.Context(), "SELECT toString(serverUUID())").Scan(&identities[i]); err != nil {
			t.Fatal("read owned fixture identity failed")
		}
	}
	if addresses[0] == addresses[1] || identities[0] == identities[1] {
		t.Fatal("native DDL proof requires two distinct ClickHouse servers")
	}
	return f
}

func nativeLoopbackAddress(address string) bool {
	host, port, err := net.SplitHostPort(address)
	if err != nil || port == "" {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func nativeDDLToken(t *testing.T) string {
	t.Helper()
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(token[:])
}

func nativeDDLUUID(t *testing.T) string {
	t.Helper()
	token := nativeDDLToken(t)
	return token[:8] + "-" + token[8:12] + "-" + token[12:16] + "-" + token[16:20] + "-" + token[20:]
}

func nativeDDLDatabase(t *testing.T, f nativeDDLFixture) string {
	t.Helper()
	name := "gomigrate_ddl_native_" + nativeDDLToken(t)
	created := [2]bool{}
	t.Logf("owned database=%s; project=go-migrate; owner=%s; termination=test cleanup; action=drop only this new database on both fixture nodes", name, t.Name())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		for i, db := range f.nodes {
			if !created[i] {
				continue
			}
			t.Logf("dropping owned ClickHouse fixture database=%s node=%d", name, i+1)
			if _, err := db.ExecContext(ctx, "DROP DATABASE `"+name+"` SYNC"); err != nil {
				t.Errorf("cleanup owned ClickHouse database=%s node=%d failed", name, i+1)
				continue
			}
			var count uint64
			if err := db.QueryRowContext(ctx, "SELECT count() FROM system.databases WHERE name = ?", name).Scan(&count); err != nil || count != 0 {
				t.Errorf("owned ClickHouse database cleanup not confirmed: database=%s node=%d", name, i+1)
			}
		}
	})
	for i, db := range f.nodes {
		var count uint64
		if err := db.QueryRowContext(t.Context(), "SELECT count() FROM system.databases WHERE name = ?", name).Scan(&count); err != nil || count != 0 {
			t.Fatal("cannot establish exclusive ownership of random fixture database")
		}
		if _, err := db.ExecContext(t.Context(), "CREATE DATABASE `"+name+"` ENGINE = Atomic"); err != nil {
			t.Fatal("create owned ClickHouse fixture database failed")
		}
		created[i] = true
	}
	return name
}

// The query ID is unique, and the object token is unguessable. Correlation also
// requires one exact cluster/entry and equivalent server-canonical SQL; it never
// selects the newest queue entry or accepts another query merely sharing a host.
func enqueueNativeDDL(t *testing.T, f nativeDDLFixture, query, objectToken string, allowServerFailure bool) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	queryCtx := goch.Context(ctx, goch.WithQueryID("gomigrate-ddl-"+nativeDDLToken(t)), goch.WithSettings(goch.Settings{"distributed_ddl_output_mode": "none", "distributed_ddl_task_timeout": 0}))
	if _, err := f.nodes[0].ExecContext(queryCtx, query); err != nil {
		var server *goch.Exception
		if !allowServerFailure || !errors.As(err, &server) {
			t.Fatal("enqueue owned native DDL failed")
		}
		t.Logf("strict DDL returned server code=%d; observing exact retained task without retry", server.Code)
	}
	var expected string
	if err := f.nodes[0].QueryRowContext(ctx, "SELECT formatQuerySingleLine(?)", query).Scan(&expected); err != nil {
		t.Fatal("canonicalize owned DDL failed")
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		rows, err := f.nodes[0].QueryContext(ctx, "SELECT entry, query FROM system.distributed_ddl_queue WHERE cluster = ? AND query LIKE ? GROUP BY entry, query ORDER BY entry", f.cluster, "%"+objectToken+"%")
		if err != nil {
			t.Fatal("correlate owned DDL queue entry failed")
		}
		var entry, queued string
		count := 0
		for rows.Next() {
			count++
			if err := rows.Scan(&entry, &queued); err != nil {
				_ = rows.Close()
				t.Fatal("decode owned DDL correlation failed")
			}
		}
		err = errors.Join(rows.Err(), rows.Close())
		if err != nil || count > 1 {
			t.Fatal("owned DDL entry correlation was ambiguous")
		}
		if count == 1 {
			var actual string
			if err := f.nodes[0].QueryRowContext(ctx, "SELECT formatQuerySingleLine(?)", queued).Scan(&actual); err != nil || actual != expected {
				t.Fatal("retained DDL query differs from the exact owned submission")
			}
			t.Logf("owned exact DDL cluster=%s entry=%s object=%s", f.cluster, entry, objectToken)
			return entry
		}
		select {
		case <-ctx.Done():
			t.Fatal("owned DDL queue entry was not retained before deadline")
		case <-ticker.C:
		}
	}
}

func awaitNativeDDL(t *testing.T, db *sql.DB, topology evidence.Topology, entry string, want evidence.DDLState) evidence.DDLReport {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		report, err := evidence.InspectDDL(ctx, db, topology, entry)
		if err != nil {
			t.Fatalf("inspect exact native DDL entry failed: %v", err)
		}
		if nativeDDLSettled(report, want) {
			return report
		}
		if report.State != want && (report.State == evidence.Complete || report.State == evidence.Failed) {
			t.Fatalf("exact DDL state=%s, want %s", report.State, want)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("DDL entry=%s state=%s reason=%s did not reach %s", entry, report.State, report.Reason, want)
		case <-ticker.C:
		}
	}
}

func nativeDDLSettled(report evidence.DDLReport, want evidence.DDLState) bool {
	if report.State != want {
		return false
	}
	if want != evidence.Failed {
		return true
	}
	// Production reports a failure immediately, even while another peer is
	// active. This fixture also needs the successful peer's terminal evidence
	// before checking the actual asymmetric result and cleaning up its tables.
	if len(report.Hosts) == 0 {
		return false
	}
	for _, host := range report.Hosts {
		if !host.Expected || host.Status != "Finished" || host.ExceptionCode == nil {
			return false
		}
	}
	return true
}

func TestNativeDDLFailureWaitsForEveryTarget(t *testing.T) {
	success, failure := int64(0), int64(57)
	for _, status := range []string{"Active", "Inactive", "Missing", "Finished"} {
		for _, code := range []*int64{nil, &success} {
			report := evidence.DDLReport{State: evidence.Failed, Hosts: []evidence.HostEvidence{
				{Expected: true, Status: "Finished", ExceptionCode: &failure},
				{Expected: true, Status: status, ExceptionCode: code},
			}}
			want := status == "Finished" && code != nil
			if got := nativeDDLSettled(report, evidence.Failed); got != want {
				t.Fatalf("partial failure peer status=%s code=%v: settled=%t, want %t", status, code, got, want)
			}
		}
	}
}

func inspectNativeDDLCLI(t *testing.T, f nativeDDLFixture, entry string, want evidence.DDLState, forbidden ...string) {
	t.Helper()
	u := url.URL{Scheme: "clickhouse", Host: f.addresses[0], Path: "/default", User: url.UserPassword(f.user, f.password)}
	var out, stderr bytes.Buffer
	code := cli.Run(t.Context(), "native-fixture", []string{"--dsn", u.String(), "-o", "json", "inspect-ddl", "--cluster", f.cluster, "--entry", entry}, &out, &stderr, func(string) (string, bool) { return "", false })
	for _, payload := range forbidden {
		if strings.Contains(out.String()+stderr.String(), payload) {
			t.Fatal("native inspect-ddl CLI leaked a SQL payload")
		}
	}
	var envelope struct {
		OK      bool               `json:"ok"`
		Command string             `json:"command"`
		Data    evidence.DDLReport `json:"data"`
		Error   *struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	decoder := json.NewDecoder(&out)
	if err := decoder.Decode(&envelope); err != nil {
		t.Fatal("native inspect-ddl CLI did not return a JSON envelope")
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		t.Fatal("native inspect-ddl CLI emitted more than one JSON envelope")
	}
	if envelope.Command != "inspect-ddl" || envelope.Data.Entry != entry || envelope.Data.Cluster != f.cluster || envelope.Data.State != want {
		t.Fatalf("native CLI exact entry state mismatch: code=%d state=%s", code, envelope.Data.State)
	}
	if want == evidence.Complete {
		if code != cli.ExitOK || !envelope.OK || envelope.Error != nil {
			t.Fatal("complete native DDL CLI did not succeed")
		}
	} else if code != cli.ExitError || envelope.OK || envelope.Error == nil || envelope.Error.Code != "ddl_unconfirmed" {
		t.Fatal("unconfirmed native DDL CLI did not fail closed")
	}
}

func TestNativeClickHouseDDLEvidence(t *testing.T) {
	f := nativeDDLClients(t)
	database := nativeDDLDatabase(t, f)
	topology, err := evidence.SnapshotCluster(t.Context(), f.nodes[0], f.cluster)
	if err != nil || len(topology.Targets()) != 2 {
		t.Fatalf("freeze two-node native topology: %v", err)
	}
	t.Run("complete exact entry and public CLI", func(t *testing.T) {
		table := "completed_" + nativeDDLToken(t)
		query := fmt.Sprintf("CREATE TABLE `%s`.`%s` UUID '%s' ON CLUSTER `%s` (id UInt64) ENGINE = MergeTree ORDER BY id", database, table, nativeDDLUUID(t), f.cluster)
		entry := enqueueNativeDDL(t, f, query, table, false)
		report := awaitNativeDDL(t, f.nodes[0], topology, entry, evidence.Complete)
		if len(report.Hosts) != 2 {
			t.Fatal("completion did not include both frozen nodes")
		}
		for _, host := range report.Hosts {
			if !host.Expected || host.Status != "Finished" || host.ExceptionCode == nil || *host.ExceptionCode != 0 {
				t.Fatal("completion contained nonterminal or ambiguous native host evidence")
			}
		}
		for _, db := range f.nodes {
			var kind string
			if err := db.QueryRowContext(t.Context(), "SELECT type FROM system.columns WHERE database = ? AND table = ? AND name = 'id'", database, table).Scan(&kind); err != nil || kind != "UInt64" {
				t.Fatal("completed entry did not create its owned table on both nodes")
			}
		}
		inspectNativeDDLCLI(t, f, entry, evidence.Complete)
		// A snapshot from another client/server cannot authorize this reader.
		other, err := evidence.SnapshotCluster(t.Context(), f.nodes[1], f.cluster)
		if err != nil {
			t.Fatal(err)
		}
		if stale, err := evidence.InspectDDL(t.Context(), f.nodes[0], other, entry); !errors.Is(err, evidence.ErrInvalidInput) || stale.State != evidence.Unknown {
			t.Fatal("old entry accepted a snapshot bound to another server/client")
		}
	})
	t.Run("missing exact entry and public CLI", func(t *testing.T) {
		entry := "query-99999999999999999999"
		report, err := evidence.InspectDDL(t.Context(), f.nodes[0], topology, entry)
		if err != nil || report.State != evidence.Unknown {
			t.Fatalf("missing exact DDL evidence certified success: state=%s error=%v", report.State, err)
		}
		inspectNativeDDLCLI(t, f, entry, evidence.Unknown)
	})
	t.Run("actual cross-node partial failure", func(t *testing.T) {
		table := "conflicting_" + nativeDDLToken(t)
		if _, err := f.nodes[1].ExecContext(t.Context(), fmt.Sprintf("CREATE TABLE `%s`.`%s` (id String) ENGINE = MergeTree ORDER BY id", database, table)); err != nil {
			t.Fatal("seed exclusively owned conflicting table failed")
		}
		payload := "private_fixture_payload_" + nativeDDLToken(t)
		query := fmt.Sprintf("CREATE TABLE `%s`.`%s` UUID '%s' ON CLUSTER `%s` (id UInt64, marker String DEFAULT '%s') ENGINE = MergeTree ORDER BY id", database, table, nativeDDLUUID(t), f.cluster, payload)
		entry := enqueueNativeDDL(t, f, query, table, true)
		report := awaitNativeDDL(t, f.nodes[0], topology, entry, evidence.Failed)
		successes, failures := 0, 0
		for _, host := range report.Hosts {
			if host.ExceptionCode == nil {
				continue
			}
			if *host.ExceptionCode == 0 {
				successes++
			} else {
				failures++
			}
		}
		if successes != 1 || failures != 1 {
			t.Fatal("fixture did not demonstrate one successful and one failed target")
		}
		for i, db := range f.nodes {
			var kind string
			if err := db.QueryRowContext(t.Context(), "SELECT type FROM system.columns WHERE database = ? AND table = ? AND name = 'id'", database, table).Scan(&kind); err != nil || kind != []string{"UInt64", "String"}[i] {
				t.Fatal("fixture did not preserve actual asymmetric table state")
			}
		}
		encoded, err := json.Marshal(report)
		if err != nil || strings.Contains(string(encoded), payload) || strings.Contains(string(encoded), query) {
			t.Fatal("native DDL evidence leaked SQL payload")
		}
		inspectNativeDDLCLI(t, f, entry, evidence.Failed, payload, query)
	})
}

// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package rqlite_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/rqlite"
)

type targetNativeRoundTrip func(*http.Request) (*http.Response, error)

func (f targetNativeRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// This destructive whole-node test requires a dedicated, exclusively owned
// disposable node and an exact test selection. Its backup never leaves memory.
// The fixture owner must coordinate against all other clients; inspecting an
// empty schema alone cannot establish the absence of concurrent external users.
func TestTargetNativeRestoreGeneration(t *testing.T) {
	if os.Getenv("GOMIGRATE_TEST_RQLITE_RESTORE") != "1" {
		t.Skip("set GOMIGRATE_TEST_RQLITE_RESTORE=1 only for an exclusive disposable restore fixture")
	}
	endpoint := os.Getenv("GOMIGRATE_TEST_RQLITE_URL")
	u, err := url.Parse(endpoint)
	if err != nil || os.Getenv("GOMIGRATE_TEST_RQLITE_DISPOSABLE") != "1" || u.Scheme != "http" || u.User != nil || u.Port() == "" || !net.ParseIP(u.Hostname()).IsLoopback() || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		t.Fatal("restore test requires explicit disposable numeric-loopback HTTP endpoint")
	}
	dedicated := false
	for _, arg := range os.Args[1:] {
		if arg == "-test.run=^TestTargetNativeRestoreGeneration$" {
			dedicated = true
		}
	}
	if !dedicated {
		t.Fatal("whole-node restore requires dedicated -run '^TestTargetNativeRestoreGeneration$' and no concurrent fixture users")
	}
	transport := &http.Transport{}
	httpClient := &http.Client{Transport: transport, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	t.Cleanup(transport.CloseIdleConnections)
	client, err := rqlite.NewClient(endpoint, httpClient)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	request := func(method, path, contentType string, body []byte, limit int64) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, method, endpoint+path, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		res, err := httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer func() { _ = res.Body.Close() }()
		data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
		if err != nil || int64(len(data)) > limit || res.StatusCode != http.StatusOK || res.Trailer.Get("X-STREAM-ERROR") != "" {
			return nil, fmt.Errorf("bounded native admin request failed: status=%d read=%v", res.StatusCode, err)
		}
		return data, nil
	}
	sql := func(path string, statements ...string) ([]rqliteResult, error) {
		body, err := json.Marshal(statements)
		if err != nil {
			return nil, err
		}
		data, err := request(http.MethodPost, path, "application/json", body, 64<<10)
		if err != nil {
			return nil, err
		}
		var envelope struct {
			Error   string         `json:"error"`
			Results []rqliteResult `json:"results"`
		}
		if err := json.Unmarshal(data, &envelope); err != nil {
			return nil, err
		}
		if envelope.Error != "" || len(envelope.Results) != len(statements) {
			return nil, fmt.Errorf("unexpected native SQL envelope")
		}
		for _, result := range envelope.Results {
			if result.Error != "" {
				return nil, fmt.Errorf("native SQL failed")
			}
		}
		return envelope.Results, nil
	}
	const read = "/db/query?level=strong"
	schema := func() ([][]any, error) {
		rows, err := sql(read, "SELECT type,name,sql FROM main.sqlite_schema ORDER BY type,name")
		if err != nil {
			return nil, err
		}
		return rows[0].Values, nil
	}
	initial, err := schema()
	if err != nil || len(initial) != 0 {
		t.Fatal("restore fixture must have no schema objects; retained for owner inspection")
	}
	metadata, err := sql(read, "PRAGMA main.user_version", "PRAGMA main.application_id")
	if err != nil || len(metadata) != 2 || metadata[0].scalar() != float64(0) || metadata[1].scalar() != float64(0) {
		t.Fatal("restore fixture must have default application metadata")
	}
	var entropy [32]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		t.Fatal(err)
	}
	generation := hex.EncodeToString(entropy[:])
	g0 := rqlite.Target{DeploymentID: "stage-a", RestoreGeneration: generation}
	gpre := rqlite.Target{DeploymentID: "stage-a", RestoreGeneration: strings.Repeat("a", 64)}
	g1 := rqlite.Target{DeploymentID: "stage-a", RestoreGeneration: strings.Repeat("b", 64)}
	gstale := rqlite.Target{DeploymentID: "stage-a", RestoreGeneration: strings.Repeat("c", 64)}
	t.Logf("project=go-migrate owner=%s run=%s object=main.gomigrate_target; exclusive whole-node in-memory backup/load; cleanup only after exact schema and binding verification", t.Name(), generation)
	b0, err := client.Enroll(ctx, g0)
	if err != nil {
		t.Fatal(err)
	}
	if b0.Target != g0 || b0.Endpoint != endpoint || len(b0.Instance) != 64 {
		t.Fatal("enrollment returned unexpected binding")
	}
	owned := b0
	controlSchema, err := schema()
	if err != nil || len(controlSchema) != 1 || len(controlSchema[0]) != 3 || controlSchema[0][0] != "table" || controlSchema[0][1] != "gomigrate_target" {
		t.Fatal("unexpected enrollment schema; retained for owner inspection")
	}
	verifyOwned := func() error {
		metadata, err := sql(read, "PRAGMA main.user_version", "PRAGMA main.application_id")
		if err != nil || len(metadata) != 2 || metadata[0].scalar() != float64(0) || metadata[1].scalar() != float64(0) {
			return fmt.Errorf("fixture application metadata ownership not verified")
		}
		currentSchema, err := schema()
		if err != nil || !reflect.DeepEqual(currentSchema, controlSchema) {
			return fmt.Errorf("control schema ownership not verified")
		}
		binding, err := client.InspectBinding(ctx, owned.Target)
		if err != nil || binding != owned {
			return fmt.Errorf("control binding ownership not verified")
		}
		return nil
	}
	t.Cleanup(func() {
		if err := verifyOwned(); err != nil {
			t.Errorf("retained target control: %v", err)
			return
		}
		if _, err := sql("/db/execute?transaction", "DROP TABLE main.gomigrate_target"); err != nil {
			t.Error(err)
			return
		}
		remaining, err := schema()
		if err != nil || len(remaining) != 0 {
			t.Error("target cleanup absence unconfirmed")
		}
	})
	if err := verifyOwned(); err != nil {
		t.Fatal(err)
	}
	backup, err := request(http.MethodGet, "/db/backup", "", nil, 1<<20)
	if err != nil || !bytes.HasPrefix(backup, []byte("SQLite format 3\x00")) {
		t.Fatalf("bounded SQLite backup failed: %v", err)
	}
	bpre, err := client.Rebind(ctx, b0, gpre)
	if err != nil {
		t.Fatal(err)
	}
	owned = bpre
	if bpre.Target != gpre || bpre.Instance != b0.Instance || bpre.Endpoint != b0.Endpoint || bpre.Revision != b0.Revision+1 {
		t.Fatal("pre-restore binding must advance generation/revision and preserve instance/endpoint")
	}
	if err := verifyOwned(); err != nil {
		t.Fatal(err)
	}
	load, err := request(http.MethodPost, "/db/load", "application/octet-stream", backup, 64<<10)
	if err != nil {
		t.Fatal(err)
	}
	var loadResult struct {
		Error   string         `json:"error"`
		Results []rqliteResult `json:"results"`
	}
	if err := json.Unmarshal(load, &loadResult); err != nil || loadResult.Error != "" {
		t.Fatalf("restore returned invalid/error envelope: %v", err)
	}
	for _, result := range loadResult.Results {
		if result.Error != "" {
			t.Fatal("restore SQL error")
		}
	}
	owned = b0
	if err := verifyOwned(); err != nil {
		t.Fatalf("same-endpoint restore did not restore G0: %v", err)
	}
	t.Log("admin restore reinstated G0 at the same endpoint; rotation is required before admitting stale callers")
	b1, err := client.Rebind(ctx, b0, g1)
	if err != nil {
		t.Fatal(err)
	}
	owned = b1
	if b1.Target != g1 || b1.Instance != b0.Instance || b1.Endpoint != b0.Endpoint || b1.Revision != b0.Revision+1 {
		t.Fatal("fresh G1 must advance restored revision and preserve instance/endpoint")
	}
	for _, stale := range []rqlite.Binding{b0, bpre} {
		if _, err := client.Rebind(ctx, stale, gstale); err == nil {
			t.Fatal("stale pre-restore binding unexpectedly mutated G1")
		}
		if err := verifyOwned(); err != nil {
			t.Fatalf("stale refusal changed fresh G1: %v", err)
		}
	}
	// Let this second client finish its strong preflight against G1, then rotate
	// G1 on the ordinary client just before dispatching the prepared CAS batch.
	// The losing write must reach rqlite, affect zero rows and fail the SQL
	// assertion inside the real execute transaction, rather than fail preflight.
	winnerTarget := rqlite.Target{DeploymentID: "stage-a", RestoreGeneration: strings.Repeat("d", 64)}
	dispatched, overflow := 0, false
	contenderHTTP := &http.Client{Timeout: 10 * time.Second, Transport: targetNativeRoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/db/execute" {
			return transport.RoundTrip(req)
		}
		dispatched++
		if dispatched != 1 {
			return nil, errors.New("unexpected additional contender write")
		}
		winner, err := client.Rebind(ctx, b1, winnerTarget)
		if err != nil {
			return nil, errors.New("competing fixture rotation failed")
		}
		owned = winner // Never claim cleanup ownership of an unconfirmed winner.
		res, err := transport.RoundTrip(req)
		if err != nil {
			return nil, err
		}
		body, readErr := io.ReadAll(io.LimitReader(res.Body, (128<<10)+1))
		_ = res.Body.Close()
		if readErr != nil || len(body) > 128<<10 {
			return nil, errors.New("bounded contender response failed")
		}
		res.Body = io.NopCloser(bytes.NewReader(body))
		var result struct {
			Results []rqliteResult `json:"results"`
		}
		if res.StatusCode == http.StatusOK && json.Unmarshal(body, &result) == nil && len(result.Results) == 3 {
			overflow = result.Results[2].Error == "integer overflow"
		}
		return res, nil
	})}
	contender, err := rqlite.NewClient(endpoint, contenderHTTP)
	if err != nil {
		t.Fatal(err)
	}
	_, err = contender.Rebind(ctx, b1, gstale)
	if !errors.Is(err, migrate.ErrApprovalTarget) || errors.Is(err, migrate.ErrCommitOutcomeUnknown) || dispatched != 1 || !overflow {
		t.Fatal("interleaved CAS must dispatch once and return certain SQL integer-overflow rejection")
	}
	if owned.Target != winnerTarget || owned.Revision != b1.Revision+1 || owned.Instance != b1.Instance || owned.Endpoint != b1.Endpoint {
		t.Fatal("competing rotation returned unexpected winner binding")
	}
	if err := verifyOwned(); err != nil {
		t.Fatal("interleaved losing CAS changed the winning binding")
	}
	t.Logf("native backup bytes=%d; G0 restored; G1 verified; stale API rebinds refused; interleaved CAS reached execute and overflow rolled back; no executor/MCP claim", len(backup))
}

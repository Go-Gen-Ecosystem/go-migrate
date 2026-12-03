// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package rqlite_test

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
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
	f := newExclusiveRqliteFixture(t)
	endpoint, ctx, httpClient := f.endpoint, f.ctx, f.http
	transport := httpClient.Transport
	client, err := rqlite.NewClient(endpoint, httpClient)
	if err != nil {
		t.Fatal(err)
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
	controlSchema := f.controlSchema("gomigrate_target")
	verifyOwned := func() error {
		if !f.owns(client, owned, controlSchema) {
			return errors.New("control schema/binding ownership not verified")
		}
		return nil
	}
	t.Cleanup(func() {
		if err := verifyOwned(); err != nil {
			t.Errorf("retained target control: %v", err)
			return
		}
		if _, err := f.sqlAt("/db/execute?transaction", "DROP TABLE main.gomigrate_target"); err != nil {
			t.Error(err)
			return
		}
		remaining := f.schema()
		if len(remaining) != 0 {
			t.Error("target cleanup absence unconfirmed")
		}
	})
	if err := verifyOwned(); err != nil {
		t.Fatal(err)
	}
	backup := f.snapshot()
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
	f.load(backup)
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

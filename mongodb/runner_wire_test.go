// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package mongodb_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/mongodb"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/drivertest"
)

// Commands pass through the production driver. Only the server's replies are
// scripted so the default suite can exercise failure paths without a daemon.
func wireRunner(t *testing.T, respond func(*event.CommandStartedEvent) bson.D) *mongodb.Runner {
	t.Helper()
	deployment := drivertest.NewMockDeployment()
	opts := options.Client().SetMonitor(&event.CommandMonitor{
		Started: func(_ context.Context, e *event.CommandStartedEvent) {
			deployment.AddResponses(respond(e))
		},
	})
	// drivertest.MockDeployment uses this injection point in driver v2.
	opts.Deployment = deployment //nolint:staticcheck // Test-only OP_MSG server; production uses the normal topology.
	client, err := mongo.Connect(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := client.Disconnect(context.Background()); err != nil {
			t.Error(err)
		}
	})
	catalog := openCatalog(t, map[string]string{"1_seed.up.json": `[{"insert":"items","documents":[{"_id":"one"}]}]`})
	runner, err := mongodb.NewRunner(client.Database("catalog_test"), catalog)
	if err != nil {
		t.Fatal(err)
	}
	return runner
}

func TestPlanRequiresVerifiableReplicaSetIdentity(t *testing.T) {
	const secret = "driver-response-with-private-data"
	readConfig := false
	runner := wireRunner(t, func(e *event.CommandStartedEvent) bson.D {
		switch e.CommandName {
		case "hello":
			return bson.D{{Key: "ok", Value: 1}, {Key: "setName", Value: "fixture"}, {Key: "isWritablePrimary", Value: true}}
		case "replSetGetConfig":
			readConfig = true
			return bson.D{{Key: "ok", Value: 0}, {Key: "code", Value: 13}, {Key: "errmsg", Value: secret}}
		case "endSessions", "abortTransaction":
			return bson.D{{Key: "ok", Value: 1}}
		default:
			t.Errorf("unexpected command %q", e.CommandName)
			return bson.D{{Key: "ok", Value: 0}}
		}
	})
	plan, err := runner.Plan(t.Context(), mongodb.Request{Direction: migrate.Up})
	if !readConfig || plan.ID != "" || !errors.Is(err, migrate.ErrApprovalTarget) {
		t.Fatalf("expected unresolved target, got plan %q, err %v", plan.ID, err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatal("plan exposed the driver's error detail")
	}
}

func TestExecuteRequiresReviewedPlanBeforeOpeningTransaction(t *testing.T) {
	runner := wireRunner(t, func(e *event.CommandStartedEvent) bson.D {
		if e.CommandName != "endSessions" {
			t.Errorf("execute without a plan reached the server with %q", e.CommandName)
		}
		return bson.D{{Key: "ok", Value: 1}}
	})
	_, err := runner.Execute(t.Context(), mongodb.Request{Direction: migrate.Up}, "")
	if err == nil {
		t.Fatal("execute accepted an empty plan ID")
	}
}

func TestInitializeRejectsIncompatibleHistoryBeforeWritingCoordinator(t *testing.T) {
	inspected := false
	runner := wireRunner(t, func(e *event.CommandStartedEvent) bson.D {
		ok := bson.D{{Key: "ok", Value: 1}}
		switch e.CommandName {
		case "hello":
			return append(ok, bson.E{Key: "setName", Value: "fixture"}, bson.E{Key: "isWritablePrimary", Value: true})
		case "replSetGetConfig":
			return append(ok, bson.E{Key: "config", Value: bson.M{"settings": bson.M{"replicaSetId": bson.NewObjectID()}}})
		case "create":
			return bson.D{{Key: "ok", Value: 0}, {Key: "code", Value: 48}, {Key: "errmsg", Value: "namespace exists"}}
		case "listCollections":
			inspected = true
			spec := bson.M{
				"name": "gomigrate_history", "type": "collection",
				"options": bson.M{"collation": bson.M{"locale": "en", "alternate": "shifted"}},
				"info":    bson.M{"readOnly": false, "uuid": bson.Binary{Subtype: 4, Data: make([]byte, 16)}},
			}
			return append(ok, bson.E{Key: "cursor", Value: bson.M{"id": int64(0), "ns": "catalog_test.$cmd.listCollections", "firstBatch": bson.A{spec}}})
		case "endSessions":
			return ok
		default:
			t.Errorf("unexpected command %q during bootstrap", e.CommandName)
			return bson.D{{Key: "ok", Value: 0}}
		}
	})
	if err := runner.Initialize(t.Context()); !errors.Is(err, mongodb.ErrControlState) || !inspected {
		t.Fatalf("Initialize handled an incompatible collection incorrectly: inspected=%t err=%v", inspected, err)
	}
}

// Exercise the same public entry points in all three cases. A transaction
// command is identified by both its session ID and its transaction number.
func TestExecuteFencesEffectsAndHistoryInOneTransaction(t *testing.T) {
	for _, scenario := range []string{"success", "write error", "lost commit acknowledgement"} {
		t.Run(scenario, func(t *testing.T) {
			replicaID, identity := bson.NewObjectID(), bson.NewObjectID()
			coordinator := bson.D{{Key: "_id", Value: "__coordinator"}, {Key: "identity", Value: identity}, {Key: "revision", Value: int64(0)}}
			var trace []string
			var session bson.Raw
			var number int64
			runner := wireRunner(t, func(e *event.CommandStartedEvent) bson.D {
				ok := bson.D{{Key: "ok", Value: 1}}
				switch e.CommandName {
				case "hello":
					return append(ok, bson.E{Key: "setName", Value: "fixture"}, bson.E{Key: "isWritablePrimary", Value: true})
				case "replSetGetConfig":
					return append(ok, bson.E{Key: "config", Value: bson.M{"_id": "fixture", "settings": bson.M{"replicaSetId": replicaID}}})
				case "find":
					var batch bson.A
					if key, _ := e.Command.Lookup("filter", "_id").StringValueOK(); key == "__coordinator" {
						batch = bson.A{coordinator}
					} else {
						batch = bson.A{}
					}
					return append(ok, bson.E{Key: "cursor", Value: bson.M{"id": int64(0), "ns": "catalog_test.gomigrate_history", "firstBatch": batch}})
				case "findAndModify":
					session = slices.Clone(e.Command.Lookup("lsid").Document())
					number = e.Command.Lookup("txnNumber").Int64()
					if start, _ := e.Command.Lookup("startTransaction").BooleanOK(); !start {
						t.Error("the fence did not start the execution transaction")
					}
					trace = append(trace, "fence")
					return append(ok, bson.E{Key: "value", Value: coordinator})
				case "insert", "commitTransaction":
					lsid, _ := e.Command.Lookup("lsid").DocumentOK()
					txn, hasTxn := e.Command.Lookup("txnNumber").Int64OK()
					auto, hasAuto := e.Command.Lookup("autocommit").BooleanOK()
					if !hasTxn || number != txn || !bytes.Equal(lsid, session) || !hasAuto || auto {
						t.Errorf("%s ran outside the fenced transaction", e.CommandName)
					}
					if e.CommandName == "commitTransaction" {
						trace = append(trace, "commit")
						if scenario == "lost commit acknowledgement" {
							return bson.D{{Key: "ok", Value: 0}, {Key: "code", Value: 64}, {Key: "errmsg", Value: "fixture-private-value"}, {Key: "errorLabels", Value: bson.A{"UnknownTransactionCommitResult"}}}
						}
						return ok
					}
					name := e.Command.Lookup("insert").StringValue()
					trace = append(trace, name)
					if name == "items" && scenario == "write error" {
						return append(ok, bson.E{Key: "writeErrors", Value: bson.A{bson.M{"index": 0, "code": 11000, "errmsg": "fixture-private-value"}}})
					}
					return append(ok, bson.E{Key: "n", Value: int32(1)})
				case "abortTransaction", "endSessions":
					return ok
				default:
					t.Errorf("unexpected command %q", e.CommandName)
					return bson.D{{Key: "ok", Value: 0}}
				}
			})
			req := mongodb.Request{Direction: migrate.Up}
			plan, err := runner.Plan(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			_, err = runner.Execute(t.Context(), req, plan.ID)
			if err != nil && strings.Contains(err.Error(), "fixture-private-value") {
				t.Fatal("execute exposed the driver's error detail")
			}
			switch scenario {
			case "success":
				if err != nil || !slices.Equal(trace, []string{"fence", "items", "gomigrate_history", "commit"}) {
					t.Fatalf("err %v, commands %v", err, trace)
				}
			case "write error":
				if err == nil || errors.Is(err, migrate.ErrCommitOutcomeUnknown) || !slices.Equal(trace, []string{"fence", "items"}) {
					t.Fatalf("err %v, commands %v", err, trace)
				}
			case "lost commit acknowledgement":
				if !errors.Is(err, migrate.ErrCommitOutcomeUnknown) || len(trace) < 4 || !slices.Equal(trace[:3], []string{"fence", "items", "gomigrate_history"}) {
					t.Fatalf("err %v, commands %v", err, trace)
				}
				for _, retry := range trace[3:] {
					if retry != "commit" {
						t.Fatalf("retried %q after dispatching commit", retry)
					}
				}
			}
		})
	}
}

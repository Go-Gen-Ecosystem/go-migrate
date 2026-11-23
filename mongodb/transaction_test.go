// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package mongodb

import (
	"context"
	"errors"
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

func transactionRaw(t *testing.T, document bson.D) bson.Raw {
	t.Helper()
	raw, err := bson.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestCommandResponseChecksNativeWriteFailures(t *testing.T) {
	const secret = "sensitive-document-and-credential-content"
	for name, document := range map[string]bson.D{
		"ok zero":                   {{Key: "ok", Value: 0}},
		"missing ok":                {{Key: "n", Value: 1}},
		"invalid ok type":           {{Key: "ok", Value: true}},
		"writeErrors":               {{Key: "ok", Value: 1}, {Key: "writeErrors", Value: bson.A{bson.D{{Key: "code", Value: 11000}, {Key: "errmsg", Value: secret}}}}},
		"malformed writeErrors":     {{Key: "ok", Value: 1}, {Key: "writeErrors", Value: secret}},
		"writeConcernError":         {{Key: "ok", Value: 1}, {Key: "writeConcernError", Value: bson.D{{Key: "errmsg", Value: secret}}}},
		"null writeConcernError":    {{Key: "ok", Value: 1}, {Key: "writeConcernError", Value: nil}},
		"plural writeConcernErrors": {{Key: "ok", Value: 1}, {Key: "writeConcernErrors", Value: bson.A{secret}}},
		"shadowed writeErrors":      {{Key: "ok", Value: 1}, {Key: "writeErrors", Value: bson.A{}}, {Key: "writeErrors", Value: bson.A{secret}}},
	} {
		t.Run(name, func(t *testing.T) {
			err := checkCommandResponse(transactionRaw(t, document))
			if !errors.Is(err, ErrCommandFailed) || strings.Contains(err.Error(), secret) {
				t.Fatalf("bad response accepted or leaked: %v", err)
			}
		})
	}
	for _, value := range []any{int32(1), int64(1), float64(1)} {
		if err := checkCommandResponse(transactionRaw(t, bson.D{{Key: "ok", Value: value}, {Key: "writeErrors", Value: bson.A{}}})); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCommitErrorsPreserveUncertaintyAfterPossibleRetry(t *testing.T) {
	const secret = "private-server-document-content"
	for name, err := range map[string]error{
		"naked NoSuchTransaction": mongo.CommandError{Code: 251, Message: secret},
		"retry NoSuchTransaction": mongo.CommandError{Code: 251, Message: secret, Labels: []string{"TransientTransactionError"}},
		"unknown result label":    mongo.CommandError{Code: 112, Message: secret, Labels: []string{"TransientTransactionError", "UnknownTransactionCommitResult"}},
		"network":                 mongo.CommandError{Message: secret, Labels: []string{"NetworkError"}},
		"deadline":                context.DeadlineExceeded,
		"cancellation":            context.Canceled,
		"unclassified":            errors.New(secret),
	} {
		t.Run(name, func(t *testing.T) {
			got := commitError(context.Background(), err)
			if !errors.Is(got, migrate.ErrCommitOutcomeUnknown) || errors.Is(got, ErrNotCommitted) || strings.Contains(got.Error(), secret) {
				t.Fatalf("commit certainty/redaction wrong: %v", got)
			}
			if errors.Is(err, context.Canceled) && !errors.Is(got, context.Canceled) {
				t.Fatal("commit cancellation identity lost")
			}
			if errors.Is(err, context.DeadlineExceeded) && !errors.Is(got, context.DeadlineExceeded) {
				t.Fatal("commit deadline identity lost")
			}
		})
	}
	proven := commitError(context.Background(), mongo.CommandError{Code: 112, Message: secret, Labels: []string{"TransientTransactionError"}})
	if !errors.Is(proven, ErrNotCommitted) || errors.Is(proven, migrate.ErrCommitOutcomeUnknown) || strings.Contains(proven.Error(), secret) {
		t.Fatalf("explicit write-conflict abort=%v", proven)
	}
	if err := commitError(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
}

func TestMongoErrorRedactionPreservesContextAndTransportClass(t *testing.T) {
	const secret = "mongodb://user:secret@private-host/document"
	if got := redactMongoError(context.Background(), errors.New(secret)); !errors.Is(got, ErrCommandFailed) || strings.Contains(got.Error(), secret) {
		t.Fatalf("raw driver error leaked: %v", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := redactMongoError(ctx, errors.New(secret)); !errors.Is(got, context.Canceled) {
		t.Fatalf("context cancellation=%v", got)
	}
	if got := redactMongoError(context.Background(), context.DeadlineExceeded); !errors.Is(got, ErrTimeout) || !errors.Is(got, context.DeadlineExceeded) {
		t.Fatalf("timeout=%v", got)
	}
	if got := redactMongoError(context.Background(), mongo.CommandError{Message: secret, Labels: []string{"NetworkError"}}); !errors.Is(got, ErrNetwork) {
		t.Fatalf("network=%v", got)
	}
}

func TestCoordinatorRequiresPermanentTypedIdentityAndRevision(t *testing.T) {
	identity := bson.NewObjectID()
	valid := transactionRaw(t, bson.D{{Key: "_id", Value: coordinatorKey}, {Key: "identity", Value: identity}, {Key: "revision", Value: int64(7)}})
	control, err := decodeCoordinator(valid)
	if err != nil || control.identity != identity || control.revision != 7 {
		t.Fatalf("coordinator=%v error=%v", control, err)
	}
	for name, document := range map[string]bson.D{
		"missing identity":    {{Key: "_id", Value: coordinatorKey}, {Key: "revision", Value: int64(7)}},
		"wrong identity type": {{Key: "_id", Value: coordinatorKey}, {Key: "identity", Value: identity.Hex()}, {Key: "revision", Value: int64(7)}},
		"zero identity":       {{Key: "_id", Value: coordinatorKey}, {Key: "identity", Value: bson.NilObjectID}, {Key: "revision", Value: int64(7)}},
		"int32 revision":      {{Key: "_id", Value: coordinatorKey}, {Key: "identity", Value: identity}, {Key: "revision", Value: int32(7)}},
		"negative revision":   {{Key: "_id", Value: coordinatorKey}, {Key: "identity", Value: identity}, {Key: "revision", Value: int64(-1)}},
		"wrong document":      {{Key: "_id", Value: "1"}, {Key: "identity", Value: identity}, {Key: "revision", Value: int64(7)}},
		"unexpected metadata": {{Key: "_id", Value: coordinatorKey}, {Key: "identity", Value: identity}, {Key: "revision", Value: int64(7)}, {Key: "extra", Value: true}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeCoordinator(transactionRaw(t, document)); !errors.Is(err, migrate.ErrApprovalTarget) || !errors.Is(err, ErrControlState) {
				t.Fatalf("corrupt control accepted: %v", err)
			}
		})
	}
}

func TestMetadataCollectionRequiresOrdinaryWritableSimpleNamespace(t *testing.T) {
	info := bson.D{{Key: "readOnly", Value: false}, {Key: "uuid", Value: bson.Binary{Subtype: 4, Data: make([]byte, 16)}}}
	collection := func(kind string, options, details bson.D) bson.Raw {
		t.Helper()
		return transactionRaw(t, bson.D{{Key: "name", Value: historyCollection}, {Key: "type", Value: kind}, {Key: "options", Value: options}, {Key: "info", Value: details}})
	}
	if !compatibleCollection(collection("collection", bson.D{}, info)) || !compatibleCollection(collection("collection", bson.D{{Key: "collation", Value: bson.D{{Key: "locale", Value: "simple"}}}}, info)) {
		t.Fatal("ordinary default/simple history namespace was rejected")
	}
	for name, options := range map[string]bson.D{
		"non-simple collation": {{Key: "collation", Value: bson.D{{Key: "locale", Value: "en"}, {Key: "alternate", Value: "shifted"}}}},
		"capped":               {{Key: "capped", Value: true}},
		"timeseries":           {{Key: "timeseries", Value: bson.D{{Key: "timeField", Value: "timestamp"}}}},
		"clustered":            {{Key: "clusteredIndex", Value: bson.D{{Key: "key", Value: bson.D{{Key: "_id", Value: 1}}}}}},
		"validator":            {{Key: "validator", Value: bson.D{}}},
		"encrypted":            {{Key: "encryptedFields", Value: bson.D{}}},
	} {
		t.Run(name, func(t *testing.T) {
			if compatibleCollection(collection("collection", options, info)) {
				t.Fatal("incompatible metadata collection options accepted")
			}
		})
	}
	if compatibleCollection(collection("view", bson.D{}, info)) || compatibleCollection(collection("collection", bson.D{}, bson.D{{Key: "readOnly", Value: true}})) || compatibleCollection(collection("collection", bson.D{}, bson.D{})) {
		t.Fatal("view, read-only or unverifiable collection accepted")
	}
}

func TestMetadataIndexRejectsExpiryAndSecondaryConstraints(t *testing.T) {
	ordinary := bson.D{{Key: "v", Value: 2}, {Key: "key", Value: bson.D{{Key: "_id", Value: 1}}}, {Key: "name", Value: "_id_"}}
	if !compatibleIDIndex(transactionRaw(t, ordinary), "fixture."+historyCollection) {
		t.Fatal("default _id index rejected")
	}
	for name, index := range map[string]bson.D{
		"secondary unique": {{Key: "v", Value: 2}, {Key: "key", Value: bson.D{{Key: "checksum", Value: 1}}}, {Key: "name", Value: "checksum_1"}, {Key: "unique", Value: true}},
		"TTL":              append(append(bson.D{}, ordinary...), bson.E{Key: "expireAfterSeconds", Value: 1}),
		"partial":          append(append(bson.D{}, ordinary...), bson.E{Key: "partialFilterExpression", Value: bson.D{{Key: "rank", Value: bson.D{{Key: "$gt", Value: 0}}}}}),
		"sparse":           append(append(bson.D{}, ordinary...), bson.E{Key: "sparse", Value: true}),
		"wrong namespace":  append(append(bson.D{}, ordinary...), bson.E{Key: "ns", Value: "elsewhere.history"}),
	} {
		t.Run(name, func(t *testing.T) {
			if compatibleIDIndex(transactionRaw(t, index), "fixture."+historyCollection) {
				t.Fatal("unsafe metadata index accepted")
			}
		})
	}
}

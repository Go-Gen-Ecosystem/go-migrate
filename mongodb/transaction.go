// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package mongodb

import (
	"context"
	"errors"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"
)

var (
	// ErrNotCommitted means execution stopped before commit, or the server
	// definitively rejected commit. Cleanup is best effort, not an assertion
	// that an abort acknowledgement was received. No application commands retry.
	ErrNotCommitted = errors.New("mongodb migration batch was not committed")
	// ErrCommandFailed reports a rejected/invalid command without server text.
	ErrCommandFailed = errors.New("mongodb command failed")
	// ErrControlState reports missing/corrupt permanent coordinator or history.
	ErrControlState = errors.New("mongodb migration control state is missing or invalid")
	// ErrNetwork identifies redacted transport failures.
	ErrNetwork = errors.New("mongodb network operation failed")
	// ErrTimeout identifies redacted operation timeouts.
	ErrTimeout = errors.New("mongodb operation timed out")
)

func majorityJournal() *writeconcern.WriteConcern {
	journal := true
	return &writeconcern.WriteConcern{W: writeconcern.WCMajority, Journal: &journal}
}

func beginTransaction(ctx context.Context, client *mongo.Client, concern *readconcern.ReadConcern) (*mongo.Session, context.Context, error) {
	session, err := client.StartSession(options.Session().SetCausalConsistency(false))
	if err != nil {
		return nil, nil, redactMongoError(ctx, err)
	}
	if err := session.StartTransaction(options.Transaction().SetReadConcern(concern).SetReadPreference(readpref.Primary()).SetWriteConcern(majorityJournal())); err != nil {
		closeSession(ctx, session, true)
		return nil, nil, redactMongoError(ctx, err)
	}
	return session, mongo.NewSessionContext(ctx, session), nil
}

func closeSession(ctx context.Context, session *mongo.Session, abort bool) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if abort {
		_ = session.AbortTransaction(cleanup)
	}
	session.EndSession(cleanup)
}

func redactMongoError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return errors.Join(ErrTimeout, context.DeadlineExceeded)
	}
	if mongo.IsTimeout(err) {
		return ErrTimeout
	}
	if mongo.IsNetworkError(err) {
		return ErrNetwork
	}
	return ErrCommandFailed
}

func contention(err error) bool {
	var server mongo.ServerError
	return errors.As(err, &server) && (server.HasErrorCode(112) || server.HasErrorCode(24) || server.HasErrorCode(244) || server.HasErrorLabel("TransientTransactionError"))
}

func commitError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	clean := redactMongoError(ctx, err)
	var server mongo.ServerError
	// NoSuchTransaction alone is not definitive: a retried commit can return
	// it after the original response was lost. Only an explicit write-conflict
	// abort without uncertainty is classified as a proven noncommit here.
	if errors.As(err, &server) && server.HasErrorCode(112) && server.HasErrorLabel("TransientTransactionError") && !server.HasErrorLabel("UnknownTransactionCommitResult") && !mongo.IsNetworkError(err) && !mongo.IsTimeout(err) && ctx.Err() == nil {
		return errors.Join(ErrNotCommitted, clean)
	}
	return errors.Join(migrate.ErrCommitOutcomeUnknown, clean)
}

// RunCommand does not by itself reject every ok:1 write response. In
// particular, a writeErrors array must never allow history to be committed.
func checkCommandResponse(response bson.Raw) error {
	if response.Validate() != nil {
		return ErrCommandFailed
	}
	elements, _ := response.Elements()
	seen := make(map[string]bool, len(elements))
	for _, element := range elements {
		if seen[element.Key()] {
			return ErrCommandFailed
		}
		seen[element.Key()] = true
	}
	ok := response.Lookup("ok")
	success := false
	if value, valid := ok.DoubleOK(); valid {
		success = value == 1
	}
	if value, valid := ok.Int32OK(); valid {
		success = value == 1
	}
	if value, valid := ok.Int64OK(); valid {
		success = value == 1
	}
	if !success {
		return ErrCommandFailed
	}
	if _, err := response.LookupErr("writeConcernError"); err == nil {
		return ErrCommandFailed
	}
	if _, err := response.LookupErr("writeConcernErrors"); err == nil {
		return ErrCommandFailed
	}
	if failures, err := response.LookupErr("writeErrors"); err == nil {
		array, valid := failures.ArrayOK()
		if !valid {
			return ErrCommandFailed
		}
		values, err := array.Values()
		if err != nil || len(values) != 0 {
			return ErrCommandFailed
		}
	}
	return nil
}

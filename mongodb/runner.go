// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package mongodb

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

const historyCollection = "gomigrate_history"
const coordinatorKey = "__coordinator"

type coordinator struct {
	identity bson.ObjectID
	revision int64
}

// Runner executes native catalogs on an authenticated writable replica set.
// It owns no client: callers retain responsibility for disconnecting db.Client.
// The first profile refuses standalone, sharded and admin/local/config targets.
// It requires admin replSetGetConfig permission to bind approval to the stable
// replicaSetId, in addition to application commands and protected history access.
type Runner struct {
	db      *mongo.Database
	catalog *Catalog
	history *mongo.Collection
}

// NewRunner validates local arguments without contacting MongoDB. Initialize
// is an explicit bootstrap operation; Plan and Execute never initialize state.
func NewRunner(db *mongo.Database, catalog *Catalog) (*Runner, error) {
	if db == nil || catalog == nil || db.Name() == "" || strings.ContainsAny(db.Name(), "/\\. \"$*<>:|?\x00") {
		return nil, migrate.ErrInvalidArgument
	}
	switch strings.ToLower(db.Name()) {
	case "admin", "local", "config":
		return nil, migrate.ErrInvalidArgument
	}
	db = db.Client().Database(db.Name(), options.Database().SetReadPreference(readpref.Primary()).SetReadConcern(readconcern.Majority()).SetWriteConcern(majorityJournal()))
	return &Runner{db: db, catalog: catalog, history: db.Collection(historyCollection)}, nil
}

// Initialize idempotently creates the protected collection and permanent
// coordinator identity. Call explicitly during setup, never as an error-recovery
// shortcut: recreating dropped state produces a new approval identity. Existing
// namespaces must be ordinary writable collections with simple collation and
// only the normal _id index. An unrelated nonempty collection is never adopted.
func (r *Runner) Initialize(ctx context.Context) error {
	if err := r.validContext(ctx); err != nil {
		return err
	}
	if _, err := r.deploymentID(ctx); err != nil {
		return err
	}
	if err := r.db.CreateCollection(ctx, historyCollection); err != nil {
		var server mongo.ServerError
		if !errors.As(err, &server) || !server.HasErrorCode(48) {
			return redactMongoError(ctx, err)
		}
	}
	initialized, err := r.prepareMetadata(ctx)
	if err != nil || initialized {
		return err
	}
	_, err = r.history.UpdateOne(ctx, bson.D{{Key: "_id", Value: coordinatorKey}}, bson.D{{Key: "$setOnInsert", Value: bson.D{{Key: "identity", Value: bson.NewObjectID()}, {Key: "revision", Value: int64(0)}}}}, options.UpdateOne().SetUpsert(true))
	if err != nil && !mongo.IsDuplicateKeyError(err) {
		return redactMongoError(ctx, err)
	}
	_, err = r.readCoordinator(ctx)
	return err
}

// Plan reads a consistent snapshot and never creates metadata. A missing or
// invalid coordinator fails with migrate.ErrApprovalTarget. The returned ID
// binds the physical replica set, database, coordinator, revision and history.
func (r *Runner) Plan(ctx context.Context, req Request) (Plan, error) {
	if err := r.validContext(ctx); err != nil {
		return Plan{}, err
	}
	if _, err := canonicalRequest(r.catalog, req); err != nil {
		return Plan{}, err
	}
	deployment, err := r.deploymentID(ctx)
	if err != nil {
		return Plan{}, err
	}
	session, sc, err := beginTransaction(ctx, r.db.Client(), readconcern.Snapshot())
	if err != nil {
		return Plan{}, err
	}
	defer closeSession(ctx, session, true)
	control, err := r.readCoordinator(sc)
	if err != nil {
		return Plan{}, err
	}
	history, err := r.readHistory(sc)
	if err != nil {
		return Plan{}, err
	}
	return makePlan(r.catalog, deployment, r.db.Name(), control.identity.Hex(), control.revision, history, req)
}

// Execute requires the exact nonempty ID from an approved Plan. A single native
// transaction covers the complete selected batch and its history, with primary
// reads, local read concern (needed for DDL) and majority+journal commit concern.
// Its first write increments the existing permanent coordinator before any
// transaction reads or application effects; concurrent batches cannot pass it.
// Commands and the whole batch are never automatically replayed. The driver may
// retry the idempotent commit command. Unknown commit returns the root sentinel.
func (r *Runner) Execute(ctx context.Context, req Request, expectedPlanID string) (Plan, error) {
	if err := r.validContext(ctx); err != nil {
		return Plan{}, err
	}
	if expectedPlanID == "" {
		return Plan{}, migrate.ErrInvalidArgument
	}
	if _, err := canonicalRequest(r.catalog, req); err != nil {
		return Plan{}, err
	}
	deployment, err := r.deploymentID(ctx)
	if err != nil {
		return Plan{}, err
	}
	session, sc, err := beginTransaction(ctx, r.db.Client(), readconcern.Local())
	if err != nil {
		return Plan{}, err
	}
	commitAttempted := false
	defer func() { closeSession(ctx, session, !commitAttempted) }()
	plan, err := r.executeFenced(sc, deployment, req, expectedPlanID)
	if err != nil {
		return Plan{}, errors.Join(ErrNotCommitted, err)
	}
	if len(plan.Migrations) == 0 {
		return plan, nil
	}
	commitAttempted = true
	if err := session.CommitTransaction(ctx); err != nil {
		return plan, commitError(ctx, err)
	}
	return plan, nil
}

func (r *Runner) executeFenced(ctx context.Context, deployment string, req Request, expected string) (Plan, error) {
	control, err := r.fence(ctx)
	if err != nil {
		return Plan{}, err
	}
	history, err := r.readHistory(ctx)
	if err != nil {
		return Plan{}, err
	}
	plan, err := makePlan(r.catalog, deployment, r.db.Name(), control.identity.Hex(), control.revision, history, req)
	if errors.Is(err, migrate.ErrNotEnoughApplied) {
		// A reviewed rollback may have been applied since approval. The same
		// selector can no longer produce the approved plan.
		return Plan{}, errors.Join(migrate.ErrPlanChanged, err)
	}
	if err != nil {
		return Plan{}, err
	}
	if plan.ID != expected {
		return Plan{}, migrate.ErrPlanChanged
	}
	rank := int64(0)
	byVersion := make(map[string]historyRow, len(history))
	for _, row := range history {
		byVersion[row.Version] = row
		if row.Rank > rank {
			rank = row.Rank
		}
	}
	if plan.Direction == migrate.Up && int64(len(plan.Migrations)) > math.MaxInt64-rank {
		return Plan{}, ErrControlState
	}
	for _, migration := range plan.Migrations {
		if err := r.runCommands(ctx, migration, plan.Direction); err != nil {
			return Plan{}, err
		}
		if plan.Direction == migrate.Up {
			rank++
			_, err = r.history.InsertOne(ctx, historyRow{Version: migration.Version, Checksum: migration.Checksum, Rank: rank})
		} else {
			row := byVersion[migration.Version]
			var result *mongo.DeleteResult
			result, err = r.history.DeleteOne(ctx, bson.D{{Key: "_id", Value: row.Version}, {Key: "checksum", Value: row.Checksum}, {Key: "rank", Value: row.Rank}})
			if err == nil && result.DeletedCount != 1 {
				return Plan{}, ErrControlState
			}
		}
		if err != nil {
			return Plan{}, redactMongoError(ctx, err)
		}
	}
	return plan, nil
}

func (r *Runner) runCommands(ctx context.Context, migration Migration, dir migrate.Direction) error {
	commands, err := r.catalog.commandsFor(migration.Version, dir)
	if err != nil {
		return err
	}
	for i, command := range commands {
		response, err := r.db.RunCommand(ctx, command, options.RunCmd().SetReadPreference(readpref.Primary())).Raw()
		if err != nil {
			return fmt.Errorf("mongodb version %s command %d: %w", migration.Version, i+1, redactMongoError(ctx, err))
		}
		if err := checkCommandResponse(response); err != nil {
			return fmt.Errorf("mongodb version %s command %d: %w", migration.Version, i+1, err)
		}
	}
	return nil
}

func (r *Runner) validContext(ctx context.Context) error {
	if r == nil || r.db == nil || r.catalog == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	return ctx.Err()
}

func (r *Runner) deploymentID(ctx context.Context) (string, error) {
	admin := r.db.Client().Database("admin")
	var hello struct {
		SetName  string `bson:"setName"`
		Msg      string `bson:"msg"`
		Writable bool   `bson:"isWritablePrimary"`
	}
	err := admin.RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}, options.RunCmd().SetReadPreference(readpref.Primary())).Decode(&hello)
	if err != nil {
		return "", errors.Join(migrate.ErrApprovalTarget, redactMongoError(ctx, err))
	}
	if hello.SetName == "" || hello.Msg == "isdbgrid" || !hello.Writable {
		return "", migrate.ErrApprovalTarget
	}
	raw, err := admin.RunCommand(ctx, bson.D{{Key: "replSetGetConfig", Value: 1}}, options.RunCmd().SetReadPreference(readpref.Primary())).Raw()
	if err != nil {
		return "", errors.Join(migrate.ErrApprovalTarget, redactMongoError(ctx, err))
	}
	id, ok := raw.Lookup("config", "settings", "replicaSetId").ObjectIDOK()
	if !ok || id == bson.NilObjectID {
		return "", migrate.ErrApprovalTarget
	}
	return id.Hex(), nil
}

func decodeCoordinator(raw bson.Raw) (coordinator, error) {
	fields, err := raw.Elements()
	id, named := raw.Lookup("_id").StringValueOK()
	identity, ok := raw.Lookup("identity").ObjectIDOK()
	revision, valid := raw.Lookup("revision").Int64OK()
	if err != nil || len(fields) != 3 || !named || id != coordinatorKey || !ok || identity == bson.NilObjectID || !valid || revision < 0 || revision == math.MaxInt64 {
		return coordinator{}, errors.Join(migrate.ErrApprovalTarget, ErrControlState)
	}
	return coordinator{identity: identity, revision: revision}, nil
}

func (r *Runner) readCoordinator(ctx context.Context) (coordinator, error) {
	raw, err := r.history.FindOne(ctx, bson.D{{Key: "_id", Value: coordinatorKey}}).Raw()
	if err != nil {
		return coordinator{}, errors.Join(migrate.ErrApprovalTarget, ErrControlState, redactMongoError(ctx, err))
	}
	return decodeCoordinator(raw)
}

func (r *Runner) fence(ctx context.Context) (coordinator, error) {
	filter := bson.D{{Key: "_id", Value: coordinatorKey}, {Key: "identity", Value: bson.D{{Key: "$type", Value: "objectId"}}}, {Key: "revision", Value: bson.D{{Key: "$type", Value: "long"}, {Key: "$gte", Value: int64(0)}, {Key: "$lt", Value: int64(math.MaxInt64)}}}}
	raw, err := r.history.FindOneAndUpdate(ctx, filter, bson.D{{Key: "$inc", Value: bson.D{{Key: "revision", Value: int64(1)}}}}).Raw()
	if err != nil {
		if ctx.Err() == nil && contention(err) {
			return coordinator{}, migrate.ErrLockTimeout
		}
		return coordinator{}, errors.Join(migrate.ErrApprovalTarget, ErrControlState, redactMongoError(ctx, err))
	}
	return decodeCoordinator(raw)
}

func (r *Runner) readHistory(ctx context.Context) ([]historyRow, error) {
	cursor, err := r.history.Find(ctx, bson.D{{Key: "_id", Value: bson.D{{Key: "$ne", Value: coordinatorKey}}}}, options.Find().SetLimit(maxCatalogFiles+1).SetSort(bson.D{{Key: "rank", Value: 1}}))
	if err != nil {
		return nil, redactMongoError(ctx, err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = cursor.Close(cleanup)
	}()
	var rows []historyRow
	bytes := 0
	for cursor.Next(ctx) {
		bytes += len(cursor.Current)
		if len(rows) >= maxCatalogFiles || bytes > maxCatalogBytes {
			return nil, ErrControlState
		}
		raw := cursor.Current
		fields, decodeErr := raw.Elements()
		version, ok := raw.Lookup("_id").StringValueOK()
		checksum, valid := raw.Lookup("checksum").StringValueOK()
		rank, integer := raw.Lookup("rank").Int64OK()
		if decodeErr != nil || len(fields) != 3 || !ok || !valid || !integer {
			return nil, ErrControlState
		}
		rows = append(rows, historyRow{Version: version, Checksum: checksum, Rank: rank})
	}
	if err := cursor.Err(); err != nil {
		return nil, redactMongoError(ctx, err)
	}
	return rows, nil
}

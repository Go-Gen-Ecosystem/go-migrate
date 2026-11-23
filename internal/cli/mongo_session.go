// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	"github.com/go-gen-ecosystem/go-migrate/mongodb"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type mongoSession struct {
	client  *mongo.Client
	runner  *mongodb.Runner
	catalog *mongodb.Catalog
}

func mongoStarterConfig(dsn, dir string) string {
	return fmt.Sprintf("# Native MongoDB commands require a writable replica set.\ndatabase:\n  driver: mongodb\n  dsn: %s\nmigrations:\n  dir: %s\n", strconv.Quote(dsn), strconv.Quote(dir))
}

func (g *globals) openMongo(ctx context.Context, cfg config.Config, operation string) (*session, error) {
	switch operation {
	case "bootstrap", "plan", "up", "down", "apply", "rollback", "status", "validate":
	default:
		return nil, fmt.Errorf("%s is unsupported for native MongoDB migrations: %w", operation, migrate.ErrInvalidArgument)
	}
	m := cfg.Migrations
	if (m.Table != "" && m.Table != "gomigrate_history") || m.LockTimeout != 0 || m.AllowMissing || m.AllowOutOfOrder || m.BaselineOnMigrate != "" {
		return nil, fmt.Errorf("MongoDB uses its own history, transaction locking and ordered versions: %w", migrate.ErrInvalidArgument)
	}
	catalog, err := g.mongoCatalog(ctx, m)
	if err != nil {
		return nil, err
	}
	db := cfg.Database
	name, err := mongoDatabaseName(db)
	if err != nil {
		return nil, err
	}
	opts := options.Client().ApplyURI(db.DSN)
	if db.ConnectTimeout > 0 {
		opts.SetConnectTimeout(db.ConnectTimeout).SetServerSelectionTimeout(db.ConnectTimeout)
	}
	if db.MaxOpenConns > 0 {
		opts.SetMaxPoolSize(uint64(db.MaxOpenConns))
	}
	client, err := mongo.Connect(opts)
	if err != nil {
		// The driver can include an input URI or credential in parse errors.
		return nil, fmt.Errorf("invalid MongoDB connection configuration: %w", migrate.ErrInvalidArgument)
	}
	s := &mongoSession{client: client, catalog: catalog}
	s.runner, err = mongodb.NewRunner(client.Database(name), catalog)
	if err != nil {
		return nil, errors.Join(err, s.close())
	}
	return &session{native: s, cfg: cfg, dialect: config.MongoDBDriver}, nil
}

func (g *globals) mongoCatalog(ctx context.Context, m config.Migrations) (*mongodb.Catalog, error) {
	if g.remoteSource() || len(m.Contexts) != 0 || len(m.Labels) != 0 || len(m.Placeholders) != 0 {
		return nil, fmt.Errorf("MongoDB command validation requires local files without SQL source options, contexts, labels or placeholders: %w", migrate.ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return mongodb.OpenCatalog(os.DirFS(m.Dir))
}

// Extract just the database path. The driver validates the complete URI once,
// including multi-host, SRV and percent-encoded Unix socket authorities.
func mongoDatabaseName(db config.Database) (string, error) {
	if db.Host != "" || db.Port != 0 || db.User != "" || db.Password != "" || db.SSLMode != "" || len(db.Params) != 0 || db.ConnectTimeout < 0 || db.MaxOpenConns < 0 {
		return "", fmt.Errorf("configure MongoDB hosts, credentials and TLS in the connection URI; timeouts and pool sizes must be nonnegative: %w", migrate.ErrInvalidArgument)
	}
	if db.DSN == "" {
		return "", config.ErrNoDatabase
	}
	scheme, authority, _ := strings.Cut(db.DSN, "://")
	if scheme != "mongodb" && scheme != "mongodb+srv" {
		return "", fmt.Errorf("expected a mongodb or mongodb+srv URI: %w", migrate.ErrInvalidArgument)
	}
	target, _, _ := strings.Cut(authority, "?")
	host, escaped, _ := strings.Cut(target, "/")
	name, err := url.QueryUnescape(escaped)
	if err != nil || host == "" || (name != "" && db.Name != "" && name != db.Name) {
		return "", fmt.Errorf("invalid or conflicting MongoDB database selection: %w", migrate.ErrInvalidArgument)
	}
	if name == "" {
		name = db.Name
	}
	if name == "" {
		return "", fmt.Errorf("select a MongoDB database using the URI path or database.name: %w", migrate.ErrInvalidArgument)
	}
	return name, nil
}

func (s *mongoSession) close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.client.Disconnect(ctx); err != nil {
		return errors.New("MongoDB disconnect failed")
	}
	return nil
}

func (s *mongoSession) bootstrap(ctx context.Context) error { return s.runner.Initialize(ctx) }

func (s *mongoSession) validate(ctx context.Context) error {
	_, err := s.runner.Plan(ctx, mongodb.Request{Direction: migrate.Up})
	return err
}

func describeMongo(m mongodb.Migration, dir migrate.Direction) migrationJSON {
	source := m.UpFile
	if dir == migrate.Down {
		source = m.DownFile
	}
	return migrationJSON{Version: m.Version, Description: m.Description, Source: source, Checksum: m.Checksum}
}

func (s *mongoSession) plan(ctx context.Context, request nativeRequest) (planJSON, error) {
	plan, err := s.runner.Plan(ctx, mongoRequest(request))
	if err != nil {
		return planJSON{}, err
	}
	out := planJSON{DryRun: true, Direction: plan.Direction.String(), PlanID: plan.ID, Migrations: make([]migrationJSON, 0, len(plan.Migrations))}
	for _, m := range plan.Migrations {
		row := describeMongo(m, plan.Direction)
		row.Commands, err = s.catalog.ExtendedJSON(m.Version, plan.Direction)
		if err != nil {
			return planJSON{}, err
		}
		out.Migrations = append(out.Migrations, row)
	}
	return out, nil
}

func (s *mongoSession) run(ctx context.Context, request nativeRequest, expectedID string) (runJSON, error) {
	out := runJSON{Direction: request.Direction.String(), Applied: []migrationJSON{}}
	plan, err := s.runner.Execute(ctx, mongoRequest(request), expectedID)
	if err != nil {
		return out, err
	}
	for _, m := range plan.Migrations {
		out.Applied = append(out.Applied, describeMongo(m, plan.Direction))
	}
	return out, nil
}

func mongoRequest(request nativeRequest) mongodb.Request {
	return mongodb.Request{Direction: request.Direction, Target: request.Target, Steps: request.Steps}
}

func (s *mongoSession) status(ctx context.Context) (statusJSON, error) {
	plan, err := s.runner.Plan(ctx, mongodb.Request{Direction: migrate.Up})
	if err != nil {
		return statusJSON{}, err
	}
	pending := make(map[string]bool, len(plan.Migrations))
	for _, m := range plan.Migrations {
		pending[m.Version] = true
	}
	all := s.catalog.Migrations()
	out := statusJSON{Pending: len(pending), Migrations: make([]migrationJSON, 0, len(all))}
	for _, m := range all {
		row := describeMongo(m, migrate.Up)
		row.State = string(migrate.StatePending)
		if !pending[m.Version] {
			row.State, out.Current = string(migrate.StateApplied), m.Version
		}
		out.Migrations = append(out.Migrations, row)
	}
	return out, nil
}

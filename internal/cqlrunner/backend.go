// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package cqlrunner implements the durable single-table CQL coordinator.
// Product adapters supply independent target and physical-schema attestation.
package cqlrunner

import (
	"context"
	"errors"
	"reflect"
	"regexp"
	"slices"
	"strings"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/cqlname"
	"github.com/go-gen-ecosystem/go-migrate/internal/cqlschema"
)

// Statement retains the canonical shared scalar-table representation.
type Statement = cqlschema.Statement

// Migration retains the immutable authoring metadata required by the runner.
type Migration = cqlschema.Migration

// CreateTable identifies the admitted application table creation operation.
const CreateTable = cqlschema.CreateTable

// DropTable identifies the admitted application table removal operation.
const DropTable = cqlschema.DropTable

// Target retains the product's exact opaque snapshot. The coordinator never
// constructs a product snapshot or infers attestation from a compatibility API.
type Target struct {
	Identity, ControlScope string
	Proof                  any
}
type targetSnapshot = Target

// Evidence is an attested table identity and a matcher over its observed shape.
// Absence has an empty ID. Fingerprint covers the complete product evidence.
type Evidence struct {
	ID, Fingerprint string
	Matches         func(Statement) bool
}
type tableEvidence = Evidence

func (e Evidence) matches(s Statement) bool { return e.Matches != nil && e.Matches(s) }

// Backend supplies product-specific physical attestation and dispatch. Query
// pins a coordinator; the shared store enforces SERIAL/ALL,
// no retries, no speculation and no idempotent replay on that query.
type Backend interface {
	Target(context.Context) (Target, error)
	Table(context.Context, Target, string) (Evidence, error)
	ControlTable(context.Context) (string, bool, error)
	Query(string, ...any) (*gocql.Query, error)
	Dispatch(context.Context, Target, string) error
}

// Catalog is snapshotted before any I/O; no caller-owned slices are retained.
type Catalog interface {
	Migrations() []Migration
	Statement(string, migrate.Direction) (Statement, error)
}
type catalog struct {
	migrations []Migration
	statements map[string]statementPair
}
type statementPair struct{ up, down Statement }

func snapshotCatalog(c Catalog) (*catalog, error) {
	if c == nil || reflect.ValueOf(c).Kind() == reflect.Pointer && reflect.ValueOf(c).IsNil() {
		return nil, migrate.ErrInvalidArgument
	}
	out := &catalog{migrations: slices.Clone(c.Migrations()), statements: make(map[string]statementPair)}
	for _, m := range out.migrations {
		up, err := c.Statement(m.Version, migrate.Up)
		if err != nil {
			return nil, err
		}
		pair := statementPair{up: cloneJournalStatement(up)}
		if m.Reversible {
			pair.down, err = c.Statement(m.Version, migrate.Down)
			if err != nil {
				return nil, err
			}
			pair.down = cloneJournalStatement(pair.down)
		}
		out.statements[m.Version] = pair
	}
	return out, nil
}
func (c *catalog) Migrations() []Migration { return c.migrations }

var numericVersion = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)*$`)

// ErrTopology marks a sanitized product topology failure for the control path.
var ErrTopology = errors.New("cannot certify the CQL target topology")

// ErrEvidence marks a sanitized product schema failure for the control path.
var ErrEvidence = errors.New("cannot certify CQL table evidence")

// MetadataError marks already sanitized product evidence errors for the shared
// control path. MapError preserves each public product's sentinel identity.
func MetadataError(err, topology, evidence error) error {
	classified := &metadataError{cause: err, topology: errors.Is(err, topology), evidence: errors.Is(err, evidence)}
	if !classified.topology && !classified.evidence {
		return err
	}
	return classified
}

// Classification belongs to the coordinator, not the operator's diagnostic.
// Unwrapping retains the original product error, its details and cancellation.
type metadataError struct {
	cause              error
	topology, evidence bool
}

func (e *metadataError) Error() string { return e.cause.Error() }
func (e *metadataError) Unwrap() error { return e.cause }
func (e *metadataError) Is(target error) bool {
	return e.topology && target == ErrTopology || e.evidence && target == ErrEvidence
}

// MapError restores the public product sentinels at its API boundary.
func MapError(err, control, topology, evidence error) error {
	if err == nil {
		return nil
	}
	if err == ErrControlState {
		return control
	}
	if err == ErrTopology {
		return topology
	}
	if err == ErrEvidence {
		return evidence
	}
	var mapped []error
	for _, pair := range [][2]error{{ErrControlState, control}, {ErrTopology, topology}, {ErrEvidence, evidence}} {
		if errors.Is(err, pair[0]) && !errors.Is(err, pair[1]) {
			mapped = append(mapped, pair[1])
		}
	}
	if len(mapped) == 0 {
		return err
	}
	return errors.Join(append([]error{err}, mapped...)...)
}

func validKeyspace(s string) bool { return cqlname.ValidKeyspace(s) }
func quote(s string) string       { return cqlschema.Quote(s) }
func protectedName(s string) bool { return cqlschema.ProtectedName(s) }
func canonicalUUID(s string) (string, bool) {
	id, err := gocql.ParseUUID(s)
	return id.String(), err == nil && id != (gocql.UUID{})
}

// Durable statements must already be exact canonical CQL with all identifiers
// quoted, so no product keyword profile can change their interpretation.
func compileStatement(data []byte) (Statement, error) {
	return cqlschema.Compile(data, func(string) bool { return false })
}

// QualifiedDDL binds canonical table CQL to the explicit approved keyspace and
// deterministic physical UUID. Both product backends use this exact command.
func QualifiedDDL(keyspace string, st Statement, createID string) (string, error) {
	if !validKeyspace(keyspace) {
		return "", migrate.ErrInvalidArgument
	}
	compiled, err := compileStatement([]byte(st.CQL))
	if err != nil || !reflect.DeepEqual(compiled, st) {
		return "", migrate.ErrInvalidArgument
	}
	qualified := quote(keyspace) + "." + quote(st.Name)
	if st.Kind == DropTable {
		if createID != "" {
			return "", migrate.ErrInvalidArgument
		}
		return "DROP TABLE " + qualified, nil
	}
	id, ok := canonicalUUID(createID)
	if !ok || id != createID {
		return "", migrate.ErrInvalidArgument
	}
	return "CREATE TABLE " + qualified + strings.TrimPrefix(st.CQL, "CREATE TABLE "+quote(st.Name)) + " WITH ID = " + id, nil
}

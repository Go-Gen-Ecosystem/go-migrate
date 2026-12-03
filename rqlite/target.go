// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package rqlite

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

// Target is operator-provided identity for one deployment and restore epoch.
// DeploymentID is a 1–63 byte lowercase ASCII slug starting with a letter,
// followed by letters, digits or hyphens. RestoreGeneration is 64 lowercase hex
// characters supplied independently of the database, including after restores.
// Generations must never be reused; the external generator owns that history.
// This contract cannot discover a copied database restored at the same address.
type Target struct {
	DeploymentID      string
	RestoreGeneration string
}

// Validate checks the operator-supplied identifiers without contacting a node.
func (t Target) Validate() error {
	if !validTarget(t) {
		return migrate.ErrInvalidArgument
	}
	return nil
}

// Binding is a reviewable snapshot. Endpoint is the client's canonical
// scheme://authority, Instance is a random enrollment identifier, and Revision
// starts at one. Endpoint aliases, default-port spellings and different proxies
// are distinct destinations; use the same endpoint spelling throughout a review.
// The endpoint must continue to route to the intended deployment independently
// of these database records. A copied record is not proof of cluster identity.
type Binding struct {
	Target   Target
	Instance string
	Endpoint string
	Revision int64
}

const bindingSchemaSQL = `CREATE TABLE "gomigrate_target" ("singleton" INTEGER NOT NULL PRIMARY KEY CHECK ("singleton" = 1), "deployment_id" TEXT NOT NULL, "restore_generation" TEXT NOT NULL, "instance" TEXT NOT NULL, "endpoint" TEXT NOT NULL, "revision" INTEGER NOT NULL CHECK ("revision" >= 1), "previous_generation" TEXT NOT NULL, "previous_revision" INTEGER NOT NULL CHECK ("previous_revision" >= 0))`

var bindingSchemaV2SQL = strings.TrimSuffix(bindingSchemaSQL, ")") + `, "journal_epoch" TEXT NOT NULL DEFAULT '', "journal_revision" INTEGER NOT NULL DEFAULT 0, "journal_head" TEXT NOT NULL DEFAULT '')`

const unclaimedObjects = `SELECT name FROM main.sqlite_schema WHERE lower(substr(name, 1, 10)) = 'gomigrate_' OR lower(substr(tbl_name, 1, 10)) = 'gomigrate_'`

const bindingSchemaPredicate = `(SELECT count(*) FROM main.sqlite_schema WHERE name = 'gomigrate_target' COLLATE NOCASE OR tbl_name = 'gomigrate_target' COLLATE NOCASE) = 1 AND EXISTS (SELECT 1 FROM main.sqlite_schema WHERE name = 'gomigrate_target' AND tbl_name = 'gomigrate_target' AND type = 'table' AND sql IN (?, ?))`

// The built-in integer-overflow error is a read-only assertion: a suspicious
// coordinator trigger cannot run before schema validation. rqlite's transaction
// endpoint rolls back the entire batch on either assertion failure.
const schemaAssertion = `SELECT CASE WHEN ` + bindingSchemaPredicate + ` THEN 1 ELSE abs(-9223372036854775808) END`
const changedAssertion = `SELECT CASE WHEN changes() = 1 THEN 1 ELSE abs(-9223372036854775808) END`

const inspectBindingSQL = `SELECT deployment_id, restore_generation, instance, endpoint, revision, previous_generation, previous_revision FROM main.gomigrate_target WHERE singleton = 1 AND (SELECT count(*) FROM main.gomigrate_target) = 1 AND ` + bindingSchemaPredicate

type bindingRecord struct {
	Binding
	previousGeneration string
	previousRevision   int64
}

func validTarget(target Target) bool {
	name := target.DeploymentID
	if len(name) == 0 || len(name) > 63 || name[0] < 'a' || name[0] > 'z' || !targetHex(target.RestoreGeneration) {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

func targetHex(value string) bool {
	if len(value) != 64 {
		return false
	}
	for i := range len(value) {
		c := value[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func (c *Client) targetReady(ctx context.Context, target Target) error {
	if c == nil || c.http == nil || c.endpoint == "" || ctx == nil || !validTarget(target) {
		return migrate.ErrInvalidArgument
	}
	return ctx.Err()
}

// Enroll provisions only a previously unclaimed migration namespace. It never
// adopts an existing binding, even one with matching externally supplied target.
// There is no destructive SQL and no automatic retry after ambiguous delivery.
// After an uncertain reply, explicitly inspect the independently expected target.
func (c *Client) Enroll(ctx context.Context, target Target) (Binding, error) {
	if err := c.targetReady(ctx, target); err != nil {
		return Binding{}, err
	}
	results, err := c.request(ctx, [][]any{{unclaimedObjects}}, false)
	if err != nil {
		return Binding{}, err
	}
	objects, err := queryValues(results[0], []string{"name"}, []string{"text"})
	if err != nil || len(objects) != 0 {
		return Binding{}, errInspection
	}
	var entropy [32]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return Binding{}, errInspection
	}
	binding := Binding{Target: target, Instance: hex.EncodeToString(entropy[:]), Endpoint: c.endpoint, Revision: 1}
	results, err = c.request(ctx, [][]any{
		{`SELECT CASE WHEN NOT EXISTS (` + unclaimedObjects + `) THEN 1 ELSE abs(-9223372036854775808) END`},
		{strings.Replace(bindingSchemaSQL, `CREATE TABLE `, `CREATE TABLE "main".`, 1)},
		{`INSERT INTO "main"."gomigrate_target" (singleton, deployment_id, restore_generation, instance, endpoint, revision, previous_generation, previous_revision) VALUES (1, ?, ?, ?, ?, 1, '', 0)`, target.DeploymentID, target.RestoreGeneration, binding.Instance, binding.Endpoint},
		{changedAssertion},
	}, true)
	if err != nil {
		return Binding{}, err
	}
	if !affectedOne(results[2]) {
		return Binding{}, errors.Join(migrate.ErrCommitOutcomeUnknown, errInspection)
	}
	return binding, nil
}

// InspectBinding reads the exact coordinator schema, associated-object absence
// and singleton row from one strong SQLite snapshot. The caller supplies the
// currently expected external generation; a restored or foreign record is never
// adopted merely because it is internally consistent.
func (c *Client) InspectBinding(ctx context.Context, expected Target) (Binding, error) {
	if err := c.targetReady(ctx, expected); err != nil {
		return Binding{}, err
	}
	record, err := c.readBinding(ctx)
	if err != nil {
		return Binding{}, err
	}
	if record.Target != expected {
		return Binding{}, migrate.ErrApprovalTarget
	}
	return record.Binding, nil
}

func (c *Client) readBinding(ctx context.Context) (bindingRecord, error) {
	results, err := c.request(ctx, [][]any{{inspectBindingSQL, bindingSchemaSQL, bindingSchemaV2SQL}}, false)
	if err != nil {
		return bindingRecord{}, err
	}
	rows, err := queryValues(results[0],
		[]string{"deployment_id", "restore_generation", "instance", "endpoint", "revision", "previous_generation", "previous_revision"},
		[]string{"text", "text", "text", "text", "integer", "text", "integer"})
	if err != nil || len(rows) != 1 {
		return bindingRecord{}, errInspection
	}
	var record bindingRecord
	fields := []any{&record.Target.DeploymentID, &record.Target.RestoreGeneration, &record.Instance, &record.Endpoint, &record.Revision, &record.previousGeneration, &record.previousRevision}
	for i := range fields {
		if bytes.Equal(bytes.TrimSpace(rows[0][i]), []byte("null")) || json.Unmarshal(rows[0][i], fields[i]) != nil {
			return bindingRecord{}, errInspection
		}
	}
	if !validTarget(record.Target) || !targetHex(record.Instance) || record.Revision < 1 || record.Revision == 1 && (record.previousGeneration != "" || record.previousRevision != 0) || record.Revision > 1 && (!targetHex(record.previousGeneration) || record.previousGeneration == record.Target.RestoreGeneration || record.previousRevision != record.Revision-1) {
		return bindingRecord{}, errInspection
	}
	if record.Endpoint != c.endpoint {
		return bindingRecord{}, migrate.ErrApprovalTarget
	}
	return record, nil
}

// Rebind rotates only the generation of a fully reviewed binding on this same
// endpoint. Its transaction checks exact schema and trigger absence before any
// mutation, then requires one full-snapshot CAS update or rolls back. No caller
// SQL is accepted. Administrators must exclude independent coordinator writers.
//
// An uncertain write always returns ErrCommitOutcomeUnknown. A later explicit
// retry can recognize only this exact immediately preceding transition, using
// its durable generation/revision receipt, without dispatching another write.
func (c *Client) Rebind(ctx context.Context, expected Binding, newTarget Target) (Binding, error) {
	if err := c.targetReady(ctx, expected.Target); err != nil {
		return Binding{}, err
	}
	if !validTarget(newTarget) || newTarget.DeploymentID != expected.Target.DeploymentID || newTarget.RestoreGeneration == expected.Target.RestoreGeneration || !targetHex(expected.Instance) || expected.Revision < 1 || expected.Revision == math.MaxInt64 {
		return Binding{}, migrate.ErrInvalidArgument
	}
	if expected.Endpoint != c.endpoint {
		return Binding{}, migrate.ErrApprovalTarget
	}
	current, err := c.readBinding(ctx)
	if err != nil {
		return Binding{}, err
	}
	if current.Binding != expected {
		if current.Target == newTarget && current.Instance == expected.Instance && current.Endpoint == expected.Endpoint && current.Revision == expected.Revision+1 && current.previousGeneration == expected.Target.RestoreGeneration && current.previousRevision == expected.Revision {
			return current.Binding, nil
		}
		return Binding{}, migrate.ErrApprovalTarget
	}
	if newTarget.RestoreGeneration == current.previousGeneration {
		return Binding{}, migrate.ErrInvalidArgument
	}
	results, err := c.request(ctx, [][]any{
		{schemaAssertion, bindingSchemaSQL, bindingSchemaV2SQL},
		{`UPDATE "main"."gomigrate_target" SET restore_generation = ?, revision = revision + 1, previous_generation = restore_generation, previous_revision = revision WHERE singleton = 1 AND deployment_id = ? AND restore_generation = ? AND instance = ? AND endpoint = ? AND revision = ? AND (SELECT count(*) FROM main.gomigrate_target) = 1`, newTarget.RestoreGeneration, expected.Target.DeploymentID, expected.Target.RestoreGeneration, expected.Instance, expected.Endpoint, expected.Revision},
		{changedAssertion},
	}, true)
	if err != nil {
		if !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
			return Binding{}, errors.Join(migrate.ErrApprovalTarget, err)
		}
		return Binding{}, err
	}
	if !affectedOne(results[1]) {
		return Binding{}, errors.Join(migrate.ErrCommitOutcomeUnknown, errInspection)
	}
	return Binding{Target: newTarget, Instance: expected.Instance, Endpoint: expected.Endpoint, Revision: expected.Revision + 1}, nil
}

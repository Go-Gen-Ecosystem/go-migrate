// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package spanner compiles and executes approved GoogleSQL table migrations.
// It uses named Spanner DDL operations to reconcile interrupted executions.
package spanner

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	api "google.golang.org/api/spanner/v1"
)

// DDLState describes a named operation at the instant it was read.
type DDLState string

const (
	// Unknown means the operation or its association with the request could not be verified.
	Unknown DDLState = "unknown"
	// Pending means the service has not reported a terminal result.
	Pending DDLState = "pending"
	// Failed means the service has reported an error. Earlier statements can have committed.
	Failed DDLState = "failed"
	// Complete means every submitted statement has a recorded commit and the operation succeeded.
	Complete DDLState = "complete"
)

// DDLReport exposes only the verified outcome. CommitTimes[i] refers to the
// i-th supplied statement. Server error text and statement contents are omitted.
type DDLReport struct {
	State       DDLState    `json:"state"`
	CommitTimes []time.Time `json:"commit_times,omitempty"`
	ErrorCode   int64       `json:"error_code,omitempty"`
}

// ErrOperationUnverified means the service could not attest the expected
// operation, database and statements. It also covers a missing or expired operation.
var ErrOperationUnverified = errors.New("cannot verify the Spanner DDL operation")

var (
	databaseName   = regexp.MustCompile(`^projects/[a-z0-9][a-z0-9.:\-]*/instances/[a-z][a-z0-9-]*/databases/[a-z][a-z0-9_-]*$`)
	namedOperation = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	// time.Parse also accepts a comma and truncates excess fractional digits.
	protoTimestamp = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|[+-]([01][0-9]|2[0-3]):[0-5][0-9])$`)
)

const ddlMetadataType = "type.googleapis.com/google.spanner.admin.database.v1.UpdateDatabaseDdlMetadata"

// InspectDDL reads one caller-named update operation using the caller's Spanner
// API client. Pass the full database resource, original operation ID and exact,
// ordered statements from UpdateDatabaseDdl. It never submits DDL. A successful
// read can report Failed with a committed prefix. Unknown is always accompanied
// by an error. Operation metadata cannot verify uploaded proto descriptors.
// The observation applies to the database currently at that name.
// After a database is dropped and recreated, its operation IDs can be reused.
func InspectDDL(ctx context.Context, service *api.Service, database, operationID string, statements []string) (DDLReport, error) {
	unknown := DDLReport{State: Unknown}
	if ctx == nil || service == nil || service.Projects == nil || service.Projects.Instances == nil || service.Projects.Instances.Databases == nil || service.Projects.Instances.Databases.Operations == nil ||
		!databaseName.MatchString(database) || !namedOperation.MatchString(operationID) || len(statements) == 0 {
		return unknown, migrate.ErrInvalidArgument
	}
	for _, sql := range statements {
		if strings.TrimSpace(sql) == "" {
			return unknown, migrate.ErrInvalidArgument
		}
	}
	name := database + "/operations/" + operationID
	op, err := service.Projects.Instances.Databases.Operations.Get(name).Context(ctx).Do()
	if err != nil {
		// A client timeout can expire while the caller's context is still live.
		// Preserve its safe cause while discarding any driver or server details.
		if cause := ctx.Err(); cause != nil {
			return unknown, errors.Join(ErrOperationUnverified, cause)
		}
		for _, cause := range []error{context.DeadlineExceeded, context.Canceled} {
			if errors.Is(err, cause) {
				return unknown, errors.Join(ErrOperationUnverified, cause)
			}
		}
		return unknown, ErrOperationUnverified
	}
	if op == nil || op.Name != name {
		return unknown, ErrOperationUnverified
	}
	return inspectMetadata(op, database, statements)
}

func inspectMetadata(op *api.Operation, database string, statements []string) (DDLReport, error) {
	unknown := DDLReport{State: Unknown}
	var metadata struct {
		Type             string   `json:"@type"`
		Database         string   `json:"database"`
		Statements       []string `json:"statements"`
		CommitTimestamps []string `json:"commitTimestamps"`
	}
	if json.Unmarshal(op.Metadata, &metadata) != nil || metadata.Type != ddlMetadataType || metadata.Database != database ||
		!slices.Equal(metadata.Statements, statements) || len(metadata.CommitTimestamps) > len(statements) {
		return unknown, ErrOperationUnverified
	}
	report := DDLReport{State: Pending, CommitTimes: make([]time.Time, len(metadata.CommitTimestamps))}
	for i, value := range metadata.CommitTimestamps {
		stamp, err := time.Parse(time.RFC3339Nano, value)
		stamp = stamp.UTC()
		if err != nil || !protoTimestamp.MatchString(value) || stamp.Year() < 1 || stamp.Year() > 9999 {
			return unknown, ErrOperationUnverified
		}
		report.CommitTimes[i] = stamp
	}
	if !op.Done {
		if op.Error != nil || len(op.Response) != 0 {
			return unknown, ErrOperationUnverified
		}
		return report, nil
	}
	if op.Error != nil {
		if len(op.Response) != 0 || op.Error.Code <= 0 || op.Error.Code > 16 {
			return unknown, ErrOperationUnverified
		}
		report.State, report.ErrorCode = Failed, op.Error.Code
		return report, nil
	}
	var result struct {
		Type string `json:"@type"`
	}
	if json.Unmarshal(op.Response, &result) != nil || result.Type != "type.googleapis.com/google.protobuf.Empty" || len(report.CommitTimes) != len(statements) {
		return unknown, ErrOperationUnverified
	}
	report.State = Complete
	return report, nil
}

// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package clickhouse

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	goch "github.com/ClickHouse/clickhouse-go/v2"
)

// ErrSubmit means the submission acknowledgement is uncertain. Reconciliation
// uses the persisted token; an error must never cause automatic SQL replay.
var ErrSubmit = errors.New("ClickHouse DDL submission was not confirmed; reconcile its persisted token")

const dispatchTimeout = 30 * time.Second

const submissionQuery = `SELECT entry, cluster, settings['log_comment'],
lower(hex(SHA256(formatQuerySingleLine(query))))
FROM system.distributed_ddl_queue
WHERE cluster = ? AND settings['log_comment'] = ?
ORDER BY entry, host, port LIMIT 4097` + evidenceSettings

const canonicalHashQuery = `SELECT lower(hex(SHA256(formatQuerySingleLine(?))))` + evidenceSettings

// Caller SDK options cannot change a bound submission into async INSERT,
// substitute parameters, or change identity through JWT/initial-user options.
// Authentication comes from the supplied pool. Other context values, deadlines
// and cancellation are preserved. The SDK version's key is *QueryOptions.
type dispatchValues struct{ context.Context }

func (c dispatchValues) Value(key any) any {
	if _, sdkOption := key.(*goch.QueryOptions); sdkOption {
		return nil
	}
	return c.Context.Value(key)
}

func validSubmissionInput(ctx context.Context, db *sql.DB, topology Topology, token string) error {
	if !journalToken.MatchString(token) {
		return ErrInvalidInput
	}
	return validDispatchInput(ctx, db, topology)
}

func validDispatchInput(ctx context.Context, db *sql.DB, topology Topology) error {
	if ctx == nil || db == nil || topology.db != db || len(topology.targets) == 0 {
		return ErrInvalidInput
	}
	return ctx.Err()
}

// Compute identity on the same verified server that will admit submission.
// Only the digest comes back; neither payloads nor decoder diagnostics escape.
func canonicalSQLHash(ctx context.Context, db *sql.DB, topology Topology, statement string) (string, error) {
	if err := validDispatchInput(ctx, db, topology); err != nil {
		return "", err
	}
	if strings.TrimSpace(statement) == "" {
		return "", ErrInvalidInput
	}
	ctx, cancel := context.WithTimeout(dispatchValues{ctx}, dispatchTimeout)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		return "", readError(ctx, err)
	}
	defer func() { _ = conn.Close() }()
	matched, err := matchesTopology(ctx, conn, topology)
	if err != nil {
		return "", err
	}
	if !matched {
		return "", ErrTopology
	}
	var digest string
	if err := conn.QueryRowContext(ctx, canonicalHashQuery, statement).Scan(&digest); err != nil {
		return "", readError(ctx, err)
	}
	if !journalHash.MatchString(digest) {
		return "", ErrRead
	}
	matched, err = matchesTopology(ctx, conn, topology)
	if err != nil {
		return "", err
	}
	if !matched {
		return "", ErrTopology
	}
	return digest, nil
}

// statement is rendered by the restricted native catalog, including its frozen
// ON CLUSTER selector. Admission is pinned to one connection, followed by exactly
// one ExecContext. Using DB.ExecContext here would retry driver.ErrBadConn and
// could replay an already accepted DDL task.
func submitDDL(ctx context.Context, db *sql.DB, topology Topology, token, statement string) error {
	if err := validSubmissionInput(ctx, db, topology, token); err != nil {
		return err
	}
	if strings.TrimSpace(statement) == "" {
		return ErrInvalidInput
	}
	ctx, cancel := context.WithTimeout(dispatchValues{ctx}, dispatchTimeout)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		return readError(ctx, err)
	}
	defer func() { _ = conn.Close() }()
	matched, err := matchesTopology(ctx, conn, topology)
	if err != nil {
		return err
	}
	if !matched {
		return ErrTopology
	}
	bound := goch.Context(ctx, goch.WithQueryID(token), goch.WithSettings(goch.Settings{
		"log_comment":                  "go-migrate:" + token,
		"distributed_ddl_task_timeout": 0,
		"distributed_ddl_output_mode":  "none",
	}))
	if _, err := conn.ExecContext(bound, statement); err != nil {
		// In particular, do not expose ErrBadConn as a retry hint or arbitrary
		// server/transport diagnostics containing SQL or credentials.
		if ctx.Err() != nil {
			return errors.Join(ErrSubmit, ctx.Err())
		}
		for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
			if errors.Is(err, cause) {
				return errors.Join(ErrSubmit, cause)
			}
		}
		return ErrSubmit
	}
	return nil
}

func inspectSubmission(ctx context.Context, db *sql.DB, topology Topology, token, sqlHash string) (DDLReport, error) {
	report := DDLReport{Cluster: topology.cluster, State: Unknown, Reason: "invalid_input", Hosts: []HostEvidence{}}
	if err := validSubmissionInput(ctx, db, topology, token); err != nil {
		return report, err
	}
	if !journalHash.MatchString(sqlHash) {
		return report, ErrInvalidInput
	}
	ctx, cancel := context.WithTimeout(dispatchValues{ctx}, dispatchTimeout)
	defer cancel()
	entry, reason, err := admitSubmission(ctx, db, topology, token, sqlHash)
	if err != nil || reason != "" {
		report.Reason = reason
		return report, err
	}
	report, err = InspectDDL(ctx, db, topology, entry)
	if err != nil || report.State != Complete && report.State != Failed {
		return report, err
	}
	// A completed queue read is not enough: retention or an additional entry
	// for this token must not invalidate the binding while we certify it.
	conn, err := db.Conn(ctx)
	if err != nil {
		report.State, report.Reason = Unknown, "read_failed"
		return report, readError(ctx, err)
	}
	defer func() { _ = conn.Close() }()
	current, reason, err := readSubmissionEntry(ctx, conn, topology.cluster, token, sqlHash)
	if err != nil || reason != "" || current != entry {
		report.State, report.Reason = Unknown, "submission_association_changed"
		return report, err
	}
	matched, err := matchesTopology(ctx, conn, topology)
	if err != nil || !matched {
		report.State, report.Reason = Unknown, "topology_changed"
		return report, err
	}
	return report, nil
}

func admitSubmission(ctx context.Context, db *sql.DB, topology Topology, token, sqlHash string) (string, string, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return "", "read_failed", readError(ctx, err)
	}
	defer func() { _ = conn.Close() }()
	matched, err := matchesTopology(ctx, conn, topology)
	if err != nil || !matched {
		return "", "topology_changed", err
	}
	return readSubmissionEntry(ctx, conn, topology.cluster, token, sqlHash)
}

func readSubmissionEntry(ctx context.Context, conn *sql.Conn, cluster, token, sqlHash string) (string, string, error) {
	rows, err := conn.QueryContext(ctx, submissionQuery, cluster, "go-migrate:"+token)
	if err != nil {
		return "", "read_failed", readError(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	count := 0
	selected := ""
	ambiguous := false
	for rows.Next() {
		count++
		if count > maxTargets {
			return "", "submission_ambiguous", nil
		}
		var entry, actualCluster, marker, digest sql.NullString
		if err := rows.Scan(&entry, &actualCluster, &marker, &digest); err != nil {
			return "", "read_failed", readError(ctx, err)
		}
		if !entry.Valid || !entryName.MatchString(entry.String) || !actualCluster.Valid || actualCluster.String != cluster || !marker.Valid || marker.String != "go-migrate:"+token {
			return "", "submission_correlation_invalid", nil
		}
		if !digest.Valid || digest.String != sqlHash {
			return "", "submission_sql_mismatch", nil
		}
		ambiguous = ambiguous || selected != "" && selected != entry.String
		selected = entry.String
	}
	if err := finishRows(ctx, rows); err != nil {
		return "", "read_failed", err
	}
	if count == 0 {
		return "", "submission_not_observed", nil
	}
	if ambiguous {
		return "", "submission_ambiguous", nil
	}
	return selected, "", nil
}

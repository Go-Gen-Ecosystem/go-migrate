// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package clickhouse

import (
	"context"
	"database/sql"
	"errors"
	"slices"
)

// DDLState classifies retained queue evidence, rather than application schema.
type DDLState string

const (
	// Pending means every expected target is present and at least one is active
	// or inactive, with no observed failure or ambiguous evidence.
	Pending DDLState = "pending"
	// Failed means an expected target reports a nonzero exception code.
	Failed DDLState = "failed"
	// Unknown means retained evidence is insufficient or membership changed.
	Unknown DDLState = "unknown"
	// Complete means every frozen endpoint appears exactly once, Finished with
	// an explicit zero exception code, and bracketing topology reads match.
	Complete DDLState = "complete"
)

// HostEvidence contains no SQL or exception message. A nil exception code is
// missing evidence, and Expected distinguishes unrecognized queue endpoints.
type HostEvidence struct {
	Target        Target `json:"target"`
	Status        string `json:"status"`
	ExceptionCode *int64 `json:"exception_code"`
	Expected      bool   `json:"expected"`
}

// DDLReport describes one exact retained queue entry against the supplied
// snapshot. It does not prove which topology a previous deployment intended.
type DDLReport struct {
	Cluster string         `json:"cluster"`
	Entry   string         `json:"entry"`
	State   DDLState       `json:"state"`
	Reason  string         `json:"reason"`
	Hosts   []HostEvidence `json:"hosts"`
}

const ddlQuery = `SELECT entry, cluster, host, port, status, exception_code
FROM system.distributed_ddl_queue WHERE entry = ? AND cluster = ?
ORDER BY host, port LIMIT 4097` + evidenceSettings

// InspectDDL reads only exact-entry metadata on a pinned connection. Topology
// reads bracket the queue read; disappearance, truncation, duplicates, extra or
// missing endpoints can never certify success. Queue retention is finite.
func InspectDDL(ctx context.Context, db *sql.DB, topology Topology, entry string) (DDLReport, error) {
	report := DDLReport{Cluster: topology.cluster, Entry: entry, State: Unknown, Hosts: []HostEvidence{}}
	if ctx == nil || db == nil || topology.db != db || len(topology.targets) == 0 || !entryName.MatchString(entry) {
		report.Reason = "invalid_input"
		return report, ErrInvalidInput
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		report.Reason = "read_failed"
		return report, readError(ctx, err)
	}
	defer func() { _ = conn.Close() }()
	if ok, err := matchesTopology(ctx, conn, topology); err != nil || !ok {
		report.Reason = "topology_changed"
		return report, err
	}
	report, err = readDDL(ctx, conn, topology, entry)
	if err != nil {
		return report, err
	}
	if ok, err := matchesTopology(ctx, conn, topology); err != nil || !ok {
		report.State, report.Reason = Unknown, "topology_changed"
		return report, err
	}
	return report, nil
}

func matchesTopology(ctx context.Context, conn *sql.Conn, expected Topology) (bool, error) {
	actual, err := readTopology(ctx, conn, expected.cluster)
	if errors.Is(err, ErrTopology) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return actual.server == expected.server && slices.Equal(actual.targets, expected.targets), nil
}

func readDDL(ctx context.Context, conn *sql.Conn, topology Topology, entry string) (DDLReport, error) {
	report := DDLReport{Cluster: topology.cluster, Entry: entry, State: Unknown, Hosts: []HostEvidence{}}
	rows, err := conn.QueryContext(ctx, ddlQuery, entry, topology.cluster)
	if err != nil {
		report.Reason = "read_failed"
		return report, readError(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	expected := make(map[endpoint]Target, len(topology.targets))
	for _, target := range topology.targets {
		expected[endpoint{target.Host, target.NativePort}] = target
	}
	seen := make(map[endpoint]bool, len(expected))
	var ambiguous, failed, pending bool
	for rows.Next() {
		if len(report.Hosts) == maxTargets {
			report.Reason = "queue_limit"
			return report, nil
		}
		var rowEntry, cluster string
		var host, status sql.NullString
		var port, code sql.NullInt64
		if err := rows.Scan(&rowEntry, &cluster, &host, &port, &status, &code); err != nil {
			report.Reason = "read_failed"
			return report, readError(ctx, err)
		}
		validHost := host.Valid && hostName.MatchString(host.String)
		validPort := port.Valid && port.Int64 > 0 && port.Int64 <= 65535
		if rowEntry != entry || cluster != topology.cluster || !validHost || !validPort {
			ambiguous = true
		}
		var key endpoint
		if validHost {
			key.host = host.String
		}
		if validPort {
			key.port = uint16(port.Int64)
		}
		target, known := expected[key]
		known = known && validHost && validPort
		if !known {
			target = Target{Host: key.host, NativePort: key.port}
		}
		evidence := HostEvidence{Target: target, Status: safeStatus(status.String), Expected: known}
		if code.Valid {
			evidence.ExceptionCode = &code.Int64
		}
		report.Hosts = append(report.Hosts, evidence)
		if seen[key] || !known {
			ambiguous = true
		}
		seen[key] = true
		switch evidence.Status {
		case "Finished":
			ambiguous = ambiguous || !code.Valid
		case "Active", "Inactive":
			pending = true
		default:
			ambiguous = true
		}
		failed = failed || (code.Valid && code.Int64 != 0)
	}
	if err := finishRows(ctx, rows); err != nil {
		report.Reason = "read_failed"
		return report, err
	}
	for key := range expected {
		if !seen[key] {
			ambiguous = true
			report.Hosts = append(report.Hosts, HostEvidence{Target: expected[key], Status: "Missing", Expected: true})
		}
	}
	slices.SortStableFunc(report.Hosts, func(a, b HostEvidence) int { return compareTargets(a.Target, b.Target) })
	switch {
	case ambiguous:
		report.Reason = "incomplete_or_ambiguous_evidence"
	case failed:
		report.State, report.Reason = Failed, "target_failed"
	case pending:
		report.State, report.Reason = Pending, "targets_pending"
	default:
		report.State, report.Reason = Complete, "all_targets_finished"
	}
	return report, nil
}

func safeStatus(status string) string {
	switch status {
	case "Inactive", "Active", "Finished", "Removing", "Unknown":
		return status
	default:
		return "Unknown"
	}
}

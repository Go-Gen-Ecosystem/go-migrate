// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cassandra

import (
	"context"
	"errors"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
)

type cqlJournal struct {
	session             *gocql.Session
	keyspace, tableName string
}

func (s *cqlJournal) table(ctx context.Context) (string, bool, error) {
	return inspectJournalTable(ctx, s.session, s.keyspace)
}

func (s *cqlJournal) query(cql string, args ...any) (*gocql.Query, error) {
	// Metadata attestation visits every host. Keep the single control partition
	// on one deterministic coordinator to avoid gratuitous Paxos ballot handoff
	// between driver-balanced reads and LWTs; SERIAL/ALL still supplies safety.
	routes, err := (sessionMetadata{session: s.session}).routes()
	if err != nil {
		return nil, err
	}
	return configureJournalQuery(s.session.Query(cql, args...), routes[0].ID), nil
}

func configureJournalQuery(query *gocql.Query, host string) *gocql.Query {
	return query.SetHostID(host).Consistency(gocql.All).SerialConsistency(gocql.Serial).
		RetryPolicy(&gocql.SimpleRetryPolicy{NumRetries: 0}).SetSpeculativeExecutionPolicy(gocql.NonSpeculativeExecution{}).
		Idempotent(false).PageSize(2).NoSkipMetadata()
}

func (s *cqlJournal) create(ctx context.Context, id string) error {
	if !isCanonicalJournalUUID(id) {
		return ErrControlState
	}
	query, err := s.query("CREATE TABLE " + s.tableName + " (slot text PRIMARY KEY, identity text, revision bigint, payload text) WITH ID = " + id)
	if err != nil {
		return err
	}
	return query.ExecContext(ctx)
}

func (s *cqlJournal) read(ctx context.Context) (journalRow, bool, error) {
	// A foreign partition is never silently adopted as control state. This
	// bounded ALL scan is separate from the linearizable singleton SERIAL read.
	query, err := s.query("SELECT slot FROM " + s.tableName + " LIMIT 2")
	if err != nil {
		return journalRow{}, false, err
	}
	iter := query.IterContext(ctx)
	var slot string
	count := 0
	for iter.Scan(&slot) {
		count++
		if count > 1 || slot != journalSlot {
			_ = iter.Close()
			return journalRow{}, false, ErrControlState
		}
	}
	if err := iter.Close(); err != nil {
		return journalRow{}, false, err
	}
	if count == 0 {
		return journalRow{}, false, nil
	}
	// SERIAL SELECT participates in Paxos, resolving in-progress LWT instead
	// of relying on an ordinary potentially stale read from a coordinator.
	query, err = s.query("SELECT identity, revision, payload, TTL(identity) AS identity_ttl, TTL(revision) AS revision_ttl, TTL(payload) AS payload_ttl FROM "+s.tableName+" WHERE slot = ?", journalSlot)
	if err != nil {
		return journalRow{}, false, err
	}
	iter = query.Consistency(gocql.Serial).IterContext(ctx)
	var row journalRow
	var revision *int64
	var identityTTL, revisionTTL, payloadTTL *int
	if !iter.Scan(&row.Identity, &revision, &row.Payload, &identityTTL, &revisionTTL, &payloadTTL) {
		err := iter.Close()
		return journalRow{}, false, err
	}
	valid := revision != nil && identityTTL == nil && revisionTTL == nil && payloadTTL == nil && len(row.Payload) <= journalMaxBytes
	if revision != nil {
		row.Revision = *revision
	}
	if iter.Scan(nil, nil, nil, nil, nil, nil) {
		valid = false
	}
	err = iter.Close()
	if err != nil {
		return journalRow{}, false, err
	}
	if !valid {
		return journalRow{}, false, ErrControlState
	}
	return row, true, nil
}

func (s *cqlJournal) cas(ctx context.Context, initial bool, expected, next journalRow) (bool, error) {
	var query *gocql.Query
	var err error
	if initial {
		query, err = s.query("INSERT INTO "+s.tableName+" (slot, identity, revision, payload) VALUES (?, ?, ?, ?) IF NOT EXISTS", journalSlot, next.Identity, next.Revision, next.Payload)
	} else {
		query, err = s.query("UPDATE "+s.tableName+" SET revision = ?, payload = ? WHERE slot = ? IF identity = ? AND revision = ?", next.Revision, next.Payload, journalSlot, expected.Identity, expected.Revision)
	}
	if err != nil {
		return false, err
	}
	iter := query.IterContext(ctx)
	columns := iter.Columns()
	if len(columns) < 1 || len(columns) > 5 || columns[0].Name != "[applied]" {
		err := iter.Close()
		return false, errors.Join(ErrControlState, err)
	}
	var applied bool
	dest := make([]any, len(columns))
	dest[0] = &applied
	// Nil destinations skip returned old values on a failed conditional insert
	// or update. In particular do not copy a conflicting payload into a map.
	valid := iter.Scan(dest...)
	if iter.Scan(dest...) {
		valid = false
	}
	if err := iter.Close(); err != nil {
		return false, err
	}
	if !valid {
		return false, ErrControlState
	}
	return applied, nil
}

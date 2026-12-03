// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"errors"
	"slices"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/cassandra"
	"github.com/go-gen-ecosystem/go-migrate/clickhouse"
	"github.com/go-gen-ecosystem/go-migrate/cockroachdb"
	"github.com/go-gen-ecosystem/go-migrate/cratedb"
	"github.com/go-gen-ecosystem/go-migrate/firebird"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	"github.com/go-gen-ecosystem/go-migrate/mongodb"
	"github.com/go-gen-ecosystem/go-migrate/neo4j"
	"github.com/go-gen-ecosystem/go-migrate/ql"
	"github.com/go-gen-ecosystem/go-migrate/redshift"
	"github.com/go-gen-ecosystem/go-migrate/scylladb"
	"github.com/go-gen-ecosystem/go-migrate/spanner"
	"github.com/go-gen-ecosystem/go-migrate/sqlcipher"
	"github.com/go-gen-ecosystem/go-migrate/yugabytedb"
)

// This file defines the machine-readable contract shared by `--output json`
// and the MCP server: one set of types and builders, so the CLI and agents
// always see identical shapes. Changing a JSON name is a breaking change.

// envelope wraps every result: {ok, command, data} or {ok:false, error}.
type envelope struct {
	OK      bool       `json:"ok"`
	Command string     `json:"command"`
	Data    any        `json:"data,omitempty"`
	Error   *errorJSON `json:"error,omitempty"`
}

type errorJSON struct {
	// Code is the most specific stable code; Codes lists all that apply.
	Code      string         `json:"code"`
	Codes     []string       `json:"codes"`
	Message   string         `json:"message"`
	Migration *migrationFail `json:"migration,omitempty"`
}

type migrationFail struct {
	Version   string `json:"version"`
	Direction string `json:"direction"`
	Statement int    `json:"statement,omitempty"`
	SQL       string `json:"sql,omitempty"`
	Dirty     bool   `json:"dirty"`
}

// cliCodes are the stable codes of errors defined by the CLI and MCP layers.
var cliCodes = []struct {
	err  error
	code string
}{
	{errConfirmationRequired, "confirmation_required"},
	{errOperatorApprovalRequired, "operator_approval_required"},
	{errLintBlocked, "lint_blocked"},
	{errDDLUnconfirmed, "ddl_unconfirmed"},
	{clickhouse.ErrInvalidInput, "invalid_argument"},
	{clickhouse.ErrTopology, "clickhouse_topology_unavailable"},
	{clickhouse.ErrRead, "clickhouse_metadata_unavailable"},
	{errDirectiveNotAllowed, "directive_not_allowed"},
	{config.ErrCassandraConfig, "invalid_argument"},
	{config.ErrScyllaDBConfig, "invalid_argument"},
	{config.ErrCockroachDBConfig, "invalid_argument"},
	{config.ErrYugabyteDBConfig, "invalid_argument"},
	{config.ErrRedshiftConfig, "invalid_argument"},
	{config.ErrClickHouseCloudConfig, "invalid_argument"},
	{clickhouse.ErrCloudUnresolved, "clickhouse_cloud_unresolved"},
	{clickhouse.ErrJournalConflict, "clickhouse_journal_conflict"},
	{redshift.ErrConfig, "invalid_argument"},
	{config.ErrRQLiteConfig, "invalid_argument"},
	{config.ErrCrateDBConfig, "invalid_argument"},
	{config.ErrFirebirdConfig, "invalid_argument"},
	{config.ErrSpannerConfig, "invalid_argument"},
	{config.ErrNoDatabase, "no_database"},
	{config.ErrQLConfig, "invalid_argument"},
	{ql.ErrUnsupportedFormat, "ql_unsupported_format"},
	{ql.ErrConfig, "invalid_argument"},
	{sqlcipher.ErrInvalidConfig, "invalid_argument"},
	{sqlcipher.ErrUnsupported, "sqlcipher_unsupported"},
	{sqlcipher.ErrKeyDenied, "sqlcipher_key_denied"},
	{errNoMigrationsDir, "no_migrations_dir"},
	{ErrPending, "pending"},
	{ErrLintFailed, "lint_failed"},
}

func errorCodes(err error) []string {
	if outcome := clickHouseOutcomeCodes(err); len(outcome) != 0 {
		return outcome
	}
	for _, c := range cliCodes {
		if errors.Is(err, c.err) {
			return []string{c.code}
		}
	}
	base := migrate.ErrorCodes(err)
	if errors.Is(err, migrate.ErrPlanChanged) && !errors.Is(err, migrate.ErrDirty) && !errors.Is(err, migrate.ErrCommitOutcomeUnknown) && len(base) > 1 {
		primary := []string{"plan_changed"}
		for _, code := range base {
			if code != "plan_changed" {
				primary = append(primary, code)
			}
		}
		base = primary
	}
	// Native backends can report both an execution outcome and the evidence that
	// kept it from completing. Clients need both to decide whether to recover.
	for _, cause := range [...]struct {
		err  error
		code string
	}{
		{cassandra.ErrControlState, "cassandra_control_state"},
		{cassandra.ErrTopology, "cassandra_topology_unavailable"},
		{cassandra.ErrEvidence, "cassandra_schema_unverified"},
		{scylladb.ErrControlState, "scylladb_control_state"},
		{scylladb.ErrTopology, "scylladb_topology_unavailable"},
		{scylladb.ErrEvidence, "scylladb_schema_unverified"},
		{cockroachdb.ErrControlState, "cockroachdb_control_state"},
		{cratedb.ErrControlState, "cratedb_control_state"},
		{cratedb.ErrEvidence, "cratedb_schema_unverified"},
		{cratedb.ErrVisibility, "cratedb_visibility_insufficient"},
		{cratedb.ErrDatabase, "cratedb_database_unavailable"},
		{yugabytedb.ErrControlState, "yugabytedb_control_state"},
		{yugabytedb.ErrEvidence, "yugabytedb_schema_unverified"},
		{yugabytedb.ErrDatabase, "yugabytedb_database_unavailable"},
		{firebird.ErrControlState, "firebird_control_state"},
		{firebird.ErrEvidence, "firebird_schema_unverified"},
		{firebird.ErrCoordinatorBusy, "firebird_coordinator_busy"},
		{redshift.ErrControlState, "redshift_control_state"},
		{redshift.ErrWrongServer, "redshift_wrong_server"},
		{redshift.ErrEvidence, "redshift_schema_unverified"},
		{redshift.ErrDatabase, "redshift_database_unavailable"},
		{spanner.ErrControlState, "spanner_control_state"},
		{spanner.ErrTableEvidence, "spanner_schema_unverified"},
		{spanner.ErrOperationUnverified, "spanner_operation_unverified"},
		{spanner.ErrBackend, "spanner_service_unavailable"},
		{ql.ErrControlState, "ql_control_state"},
		{ql.ErrEvidence, "ql_schema_unverified"},
		{ql.ErrDatabase, "ql_database_unavailable"},
	} {
		if errors.Is(err, cause.err) {
			if len(base) == 1 && base[0] == "error" {
				base = base[:0]
			}
			base = append(base, cause.code)
		}
	}
	if len(base) != 1 || base[0] != "error" {
		return base
	}
	// Preserve shared outcomes such as plan_changed and commit_outcome_unknown
	// above. Native driver details are redacted, but the caller can still
	// distinguish a definite noncommit from a failed read or bad metadata.
	for _, native := range []struct {
		err  error
		code string
	}{
		{mongodb.ErrControlState, "mongodb_control_state"},
		{mongodb.ErrNotCommitted, "transaction_not_committed"},
		{mongodb.ErrTimeout, "mongodb_timeout"},
		{mongodb.ErrNetwork, "mongodb_network"},
		{mongodb.ErrCommandFailed, "mongodb_command_failed"},
		{neo4j.ErrControlState, "neo4j_control_state"},
		{neo4j.ErrDatabase, "neo4j_database_unavailable"},
		{cockroachdb.ErrDatabase, "cockroachdb_database_unavailable"},
		{firebird.ErrDatabase, "firebird_database_unavailable"},
		{config.ErrFirebirdConnect, "firebird_database_unavailable"},
		{config.ErrSpannerConnect, "spanner_service_unavailable"},
	} {
		if errors.Is(err, native.err) {
			return []string{native.code}
		}
	}
	return base
}

// A read failure after a durable claim is recovery-required. Backend diagnostics
// must not replace that execution outcome with a safe-to-retry metadata error.
func clickHouseOutcomeCodes(err error) []string {
	if !errors.Is(err, migrate.ErrDirty) && !errors.Is(err, clickhouse.ErrJournalWriteUnknown) {
		return nil
	}
	diagnostics := []struct {
		err  error
		code string
	}{
		{clickhouse.ErrJournalWriteUnknown, "clickhouse_journal_write_unknown"},
		{clickhouse.ErrSubmit, "clickhouse_submission_unknown"},
		{clickhouse.ErrCloudUnresolved, "clickhouse_cloud_unresolved"},
		{clickhouse.ErrJournalConflict, "clickhouse_journal_conflict"},
		{clickhouse.ErrJournalState, "clickhouse_journal_state"},
		{clickhouse.ErrRead, "clickhouse_metadata_unavailable"},
		{clickhouse.ErrTopology, "clickhouse_topology_unavailable"},
		{clickhouse.ErrInvalidInput, "invalid_argument"},
	}
	matched := make([]string, 0, len(diagnostics))
	for _, diagnostic := range diagnostics {
		if errors.Is(err, diagnostic.err) {
			matched = append(matched, diagnostic.code)
		}
	}
	if len(matched) == 0 {
		return nil
	}
	outcome := make([]string, 0, len(matched)+3)
	if errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
		outcome = append(outcome, "commit_outcome_unknown")
	}
	if errors.Is(err, migrate.ErrDirty) {
		outcome = append(outcome, "dirty")
	}
	if errors.Is(err, clickhouse.ErrJournalWriteUnknown) {
		outcome = append(outcome, "clickhouse_journal_write_unknown")
	}
	for _, code := range append(migrate.ErrorCodes(err), matched...) {
		if code != "error" && !slices.Contains(outcome, code) {
			outcome = append(outcome, code)
		}
	}
	return outcome
}

func newErrorJSON(err error) *errorJSON {
	codes := errorCodes(err)
	ej := &errorJSON{Code: codes[0], Codes: codes, Message: err.Error()}
	var me *migrate.MigrationError
	if errors.As(err, &me) {
		ej.Migration = &migrationFail{Version: me.Version, Direction: me.Direction.String(),
			Statement: me.Statement, SQL: me.SQL, Dirty: me.Dirty}
	}
	return ej
}

// dataError carries a partial result alongside an error, so a failed run's
// JSON envelope still reports what completed (e.g. migrations applied before
// the failing one).
type dataError struct {
	err  error
	data any
}

func (e dataError) Error() string { return e.err.Error() }
func (e dataError) Unwrap() error { return e.err }

// withData attaches data to a non-nil err.
func withData(err error, data any) error {
	if err == nil {
		return nil
	}
	return dataError{err: err, data: data}
}

func okEnvelope(command string, data any) envelope {
	return envelope{OK: true, Command: command, Data: data}
}

func errEnvelope(command string, err error) envelope {
	env := envelope{OK: false, Command: command, Error: newErrorJSON(err)}
	var de dataError
	if errors.As(err, &de) {
		env.Data = de.data
	}
	return env
}

// migrationJSON describes one migration in plans, results and status.
type migrationJSON struct {
	Version     string     `json:"version,omitempty"`
	Description string     `json:"description"`
	Repeatable  bool       `json:"repeatable,omitempty"`
	Source      string     `json:"source"`
	State       string     `json:"state,omitempty"`
	Checksum    string     `json:"checksum,omitempty"`
	Tag         string     `json:"tag,omitempty"`
	InstalledOn *time.Time `json:"installed_on,omitempty"`
	InstalledBy string     `json:"installed_by,omitempty"`
	ExecutionMS *int64     `json:"execution_ms,omitempty"`
	DurationMS  *int64     `json:"duration_ms,omitempty"`
	MarkedRan   bool       `json:"marked_ran,omitempty"`
	HistoryOnly bool       `json:"history_only,omitempty"`
	// Conditional is set when preconditions decide at run time whether the
	// migration executes, is recorded without running, or is skipped.
	Conditional bool `json:"conditional,omitempty"`
	// NoTransaction is set when the migration runs outside a transaction
	// (a partial failure leaves the database dirty).
	NoTransaction bool     `json:"no_transaction,omitempty"`
	Statements    []string `json:"statements,omitempty"`
	// Each command is canonical Extended JSON text. Keeping it as a string
	// preserves BSON field order across clients that use unordered JSON maps.
	Commands []string `json:"commands,omitempty"`
	// AutomaticRollback records eligibility from the native installation
	// policy and Down file. The runner checks physical evidence at rollback.
	AutomaticRollback *bool `json:"automatic_rollback,omitempty"`
}

func describe(m migrate.Migration) migrationJSON {
	return migrationJSON{Version: m.Version, Description: m.Description, Repeatable: m.Repeatable, Source: m.Source,
		NoTransaction: m.NoTx, Conditional: m.Conditional && !m.HistoryOnly, HistoryOnly: m.HistoryOnly}
}

func (m migrationJSON) label() string {
	return migrate.Migration{Version: m.Version, Description: m.Description, Repeatable: m.Repeatable}.Label()
}

// Native review metadata stays at the top level of both JSON envelopes. One
// projection carries the same trusted target and ownership policy to CLI/MCP.
type nativeReviewMetadata struct {
	OwnershipMode   string                   `json:"ownership_mode,omitempty"`
	Warning         string                   `json:"warning,omitempty"`
	Target          *rqliteReviewTargetJSON  `json:"target,omitempty"`
	RedshiftBinding *redshift.Binding        `json:"redshift_binding,omitempty"`
	CloudBinding    *clickhouse.CloudBinding `json:"cloud_binding,omitempty"`
}

func (review nativeReviewMetadata) afterExecute(applied bool) nativeReviewMetadata {
	if applied && review.Target != nil {
		target := *review.Target
		target.JournalRevision++
		review.Target = &target
	}
	return review
}

type planJSON struct {
	nativeReviewMetadata
	DryRun    bool   `json:"dry_run"`
	Direction string `json:"direction"`
	// PlanID binds an approval to execution: pass it to --expect-plan (CLI)
	// or plan_id (MCP) and the run fails with plan_changed if anything differs.
	PlanID     string          `json:"plan_id"`
	Migrations []migrationJSON `json:"migrations"`
	// Callbacks run around the migrations, even when none is pending.
	Callbacks []callbackJSON `json:"callbacks,omitempty"`
}

// callbackJSON is one SQL callback file in a plan.
type callbackJSON struct {
	Event      string   `json:"event"`
	Source     string   `json:"source"`
	Statements []string `json:"statements,omitempty"`
}

// newPlan describes a dry run; with sql each migration carries its exact statements.
func newPlan(m *migrate.Migrator, dir migrate.Direction, ms []migrate.Migration, id string, sql bool) planJSON {
	out := planJSON{DryRun: true, Direction: dir.String(), PlanID: id, Migrations: make([]migrationJSON, 0, len(ms))}
	for _, mig := range ms {
		mj := describe(mig)
		if sql {
			mj.Statements = m.Statements(mig, dir)
		}
		out.Migrations = append(out.Migrations, mj)
	}
	for _, cb := range m.Callbacks(dir) {
		cj := callbackJSON{Event: cb.Event, Source: cb.Source}
		if sql {
			cj.Statements = cb.Statements
		}
		out.Callbacks = append(out.Callbacks, cj)
	}
	return out
}

type runJSON struct {
	nativeReviewMetadata
	Direction string          `json:"direction"`
	Applied   []migrationJSON `json:"applied"`
}

func newRun(r *migrate.Result) runJSON {
	out := runJSON{Applied: []migrationJSON{}}
	if r == nil {
		return out
	}
	out.Direction = r.Direction.String()
	for _, a := range r.Applied {
		mj := describe(a.Migration)
		ms := a.Duration.Milliseconds()
		mj.DurationMS, mj.MarkedRan = &ms, a.MarkedRan
		out.Applied = append(out.Applied, mj)
	}
	return out
}

type statusJSON struct {
	Current                  string          `json:"current,omitempty"`
	Dirty                    bool            `json:"dirty"`
	CallbackRecoveryRequired bool            `json:"callback_recovery_required,omitempty"`
	Pending                  int             `json:"pending"`
	Migrations               []migrationJSON `json:"migrations"`
}

func newStatus(st *migrate.Status) statusJSON {
	out := statusJSON{Current: st.Current, Dirty: st.Dirty, CallbackRecoveryRequired: st.CallbackRecoveryRequired,
		Pending: st.Pending, Migrations: make([]migrationJSON, 0, len(st.Migrations))}
	for _, mi := range st.Migrations {
		mj := describe(mi.Migration)
		mj.State, mj.Checksum, mj.Tag, mj.InstalledBy = string(mi.State), mi.Checksum, mi.Tag, mi.InstalledBy
		if !mi.InstalledOn.IsZero() {
			on, ms := mi.InstalledOn, mi.ExecutionTime.Milliseconds()
			mj.InstalledOn, mj.ExecutionMS = &on, &ms
		}
		out.Migrations = append(out.Migrations, mj)
	}
	return out
}

type findingJSON struct {
	Rule      string `json:"rule"`
	Severity  string `json:"severity"`
	Message   string `json:"message"`
	Hint      string `json:"hint"`
	Version   string `json:"version"`
	Source    string `json:"source"`
	Event     string `json:"event,omitempty"` // set for callback files
	Statement int    `json:"statement,omitempty"`
	SQL       string `json:"sql,omitempty"`
}

type findingsJSON struct {
	Findings []findingJSON `json:"findings"`
}

func newFindings(fs []migrate.Finding) findingsJSON {
	out := findingsJSON{Findings: make([]findingJSON, 0, len(fs))}
	for _, f := range fs {
		out.Findings = append(out.Findings, findingJSON(f))
	}
	return out
}

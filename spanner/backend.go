// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package spanner

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/spannername"
	"google.golang.org/api/googleapi"
	api "google.golang.org/api/spanner/v1"
)

// ErrBackend identifies a service failure without exposing server diagnostics,
// SQL, authorization headers or connection credentials.
var ErrBackend = errors.New("request to Spanner failed")

const controlTable = "GoMigrateControl"
const controlDDL = "CREATE TABLE `GoMigrateControl` (`Slot` STRING(16) NOT NULL, `Epoch` STRING(32) NOT NULL, `Generation` INT64 NOT NULL, `Payload` STRING(MAX) NOT NULL) PRIMARY KEY (`Slot` ASC)"
const controlSelect = "SELECT `Slot`, `Epoch`, `Generation`, `Payload` FROM `GoMigrateControl` LIMIT 2"

type serviceBackend struct {
	service  *api.Service
	database string
	endpoint string
	emulator bool
}

func newServiceBackend(service *api.Service, database string) (coordinatorBackend, error) {
	if service == nil || service.Projects == nil || service.Projects.Instances == nil || service.Projects.Instances.Databases == nil || service.Projects.Instances.Databases.Operations == nil || service.Projects.Instances.Databases.Sessions == nil || !spannername.ValidDatabase(database) {
		return nil, migrate.ErrInvalidArgument
	}
	endpoint, emulator, err := backendEndpoint(service.BasePath)
	if err != nil {
		return nil, err
	}
	return &serviceBackend{service: service, database: database, endpoint: endpoint, emulator: emulator}, nil
}

func backendEndpoint(value string) (string, bool, error) {
	base, err := url.Parse(value)
	if err != nil || base.Hostname() == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" || (base.Scheme != "https" && base.Scheme != "http") || (base.Path != "" && base.Path != "/") {
		return "", false, migrate.ErrInvalidArgument
	}
	base.Scheme, base.Host = strings.ToLower(base.Scheme), strings.ToLower(base.Host)
	base.Path = "/"
	emulator := base.Scheme == "http" && net.ParseIP(base.Hostname()) != nil && net.ParseIP(base.Hostname()).IsLoopback() && base.Port() != ""
	if base.Scheme == "http" && !emulator {
		return "", false, migrate.ErrInvalidArgument
	}
	return base.String(), emulator, nil
}

func (b *serviceBackend) bound() bool {
	endpoint, _, err := backendEndpoint(b.service.BasePath)
	return err == nil && endpoint == b.endpoint
}

func backendFailure(ctx context.Context, err error) error {
	if ctx != nil && ctx.Err() != nil {
		return errors.Join(ErrBackend, ctx.Err())
	}
	if errors.Is(err, context.Canceled) {
		return errors.Join(ErrBackend, context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.Join(ErrBackend, context.DeadlineExceeded)
	}
	return ErrBackend
}

func backendPrecommitFailure(ctx context.Context, err error) error {
	var response *googleapi.Error
	if errors.As(err, &response) && response.Code == http.StatusConflict {
		// ABORTED/ALREADY_EXISTS at a pre-commit RPC cannot have published
		// this transaction. The caller must review a new plan; never retry.
		return errors.Join(migrate.ErrPlanChanged, backendFailure(ctx, err))
	}
	return backendFailure(ctx, err)
}

func (b *serviceBackend) databaseIdentity(ctx context.Context) (string, error) {
	if !b.bound() {
		return "", ErrControlState
	}
	database, err := b.service.Projects.Instances.Databases.Get(b.database).Context(ctx).Do()
	if err != nil {
		return "", backendFailure(ctx, err)
	}
	if !b.bound() {
		return "", ErrControlState
	}
	if database == nil || database.Name != b.database || database.State != "READY" || database.DatabaseDialect != "GOOGLE_STANDARD_SQL" {
		return "", ErrControlState
	}
	if database.CreateTime == "" {
		if b.emulator {
			return "", nil
		}
		return "", ErrControlState
	}
	stamp, err := time.Parse(time.RFC3339Nano, database.CreateTime)
	if err != nil || !protoTimestamp.MatchString(database.CreateTime) || stamp.UTC().Year() < 1 || stamp.UTC().Year() > 9999 {
		return "", ErrControlState
	}
	return stamp.UTC().Format(time.RFC3339Nano), nil
}

func (b *serviceBackend) Snapshot(ctx context.Context) (serviceSnapshot, error) {
	if ctx == nil {
		return serviceSnapshot{}, migrate.ErrInvalidArgument
	}
	if !b.bound() {
		return serviceSnapshot{}, ErrControlState
	}
	identity, err := b.databaseIdentity(ctx)
	if err != nil {
		return serviceSnapshot{}, err
	}
	if !b.bound() {
		return serviceSnapshot{}, ErrControlState
	}
	ddl, err := b.service.Projects.Instances.Databases.GetDdl(b.database).Context(ctx).Do()
	if err != nil {
		return serviceSnapshot{}, backendFailure(ctx, err)
	}
	if ddl == nil || len(ddl.Statements) > 10000 {
		return serviceSnapshot{}, ErrControlState
	}
	total := 0
	for _, sql := range ddl.Statements {
		total += len(sql)
		if total > 64<<20 || !utf8.ValidString(sql) || strings.TrimSpace(sql) == "" {
			return serviceSnapshot{}, ErrControlState
		}
	}
	after, err := b.databaseIdentity(ctx)
	if err != nil {
		return serviceSnapshot{}, err
	}
	if after != identity {
		return serviceSnapshot{}, ErrControlState
	}
	if !b.bound() {
		return serviceSnapshot{}, ErrControlState
	}
	return serviceSnapshot{Database: b.database, Endpoint: b.endpoint, Incarnation: identity, DDL: append([]string(nil), ddl.Statements...)}, nil
}

func (b *serviceBackend) Submit(ctx context.Context, operationID string, statements []string) error {
	if ctx == nil || !namedOperation.MatchString(operationID) || len(statements) == 0 {
		return migrate.ErrInvalidArgument
	}
	if !b.bound() {
		return ErrControlState
	}
	for _, sql := range statements {
		if strings.TrimSpace(sql) == "" {
			return migrate.ErrInvalidArgument
		}
	}
	_, err := b.service.Projects.Instances.Databases.UpdateDdl(b.database, &api.UpdateDatabaseDdlRequest{OperationId: operationID, Statements: append([]string(nil), statements...)}).Context(ctx).Do()
	if err != nil {
		return backendFailure(ctx, err)
	}
	if !b.bound() {
		return ErrControlState
	}
	return nil
}

func (b *serviceBackend) Inspect(ctx context.Context, operationID string, statements []string) (DDLReport, error) {
	if !b.bound() {
		return DDLReport{State: Unknown}, ErrControlState
	}
	report, err := InspectDDL(ctx, b.service, b.database, operationID, statements)
	if !b.bound() {
		return DDLReport{State: Unknown}, ErrControlState
	}
	return report, err
}

func backendPayload(payload []byte) bool {
	return len(payload) > 0 && len(payload) <= maxJournalBytes && utf8.Valid(payload)
}

func (b *serviceBackend) session(ctx context.Context) (string, func(), error) {
	if !b.bound() {
		return "", nil, ErrControlState
	}
	session, err := b.service.Projects.Instances.Databases.Sessions.Create(b.database, &api.CreateSessionRequest{}).Context(ctx).Do()
	if err != nil {
		return "", nil, backendFailure(ctx, err)
	}
	prefix := b.database + "/sessions/"
	if session == nil || !strings.HasPrefix(session.Name, prefix) || len(session.Name) == len(prefix) || strings.Contains(session.Name[len(prefix):], "/") {
		return "", nil, ErrControlState
	}
	return session.Name, func() {
		if !b.bound() {
			return
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		// Session deletion is bounded best effort and never changes the known
		// result of a transaction which may already have committed.
		_, _ = b.service.Projects.Instances.Databases.Sessions.Delete(session.Name).Context(cleanup).Do()
	}, nil
}

func (b *serviceBackend) readRows(ctx context.Context, session string, selector *api.TransactionSelector) ([][]any, error) {
	if !b.bound() {
		return nil, ErrControlState
	}
	result, err := b.service.Projects.Instances.Databases.Sessions.ExecuteSql(session, &api.ExecuteSqlRequest{Sql: controlSelect, Transaction: selector}).Context(ctx).Do()
	if err != nil {
		if selector != nil && selector.Id != "" {
			return nil, backendPrecommitFailure(ctx, err)
		}
		return nil, backendFailure(ctx, err)
	}
	if !b.bound() {
		return nil, ErrControlState
	}
	if result == nil {
		return nil, ErrControlState
	}
	return result.Rows, nil
}

func (b *serviceBackend) readRow(ctx context.Context, session string, selector *api.TransactionSelector) (storedState, error) {
	rows, err := b.readRows(ctx, session, selector)
	if err != nil {
		return storedState{}, err
	}
	if len(rows) != 1 || len(rows[0]) != 4 {
		return storedState{}, ErrControlState
	}
	row := rows[0]
	slot, slotOK := row[0].(string)
	epoch, epochOK := row[1].(string)
	generation, generationOK := row[2].(string)
	payload, payloadOK := row[3].(string)
	parsed, err := strconv.ParseInt(generation, 10, 64)
	if !slotOK || slot != "state" || !epochOK || !epochPattern.MatchString(epoch) || !generationOK || err != nil || parsed < 0 || strconv.FormatInt(parsed, 10) != generation || !payloadOK || !backendPayload([]byte(payload)) {
		return storedState{}, ErrControlState
	}
	return storedState{Epoch: epoch, Generation: parsed, Payload: []byte(payload)}, nil
}

func (b *serviceBackend) controlSnapshot(ctx context.Context) (bool, error) {
	snapshot, err := b.Snapshot(ctx)
	if err != nil {
		return false, err
	}
	return verifyControlSnapshot(snapshot.DDL)
}

func (b *serviceBackend) Load(ctx context.Context) (storedState, error) {
	if ctx == nil {
		return storedState{}, migrate.ErrInvalidArgument
	}
	present, err := b.controlSnapshot(ctx)
	if err != nil {
		return storedState{}, err
	}
	if !present {
		return storedState{}, ErrControlState
	}
	session, closeSession, err := b.session(ctx)
	if err != nil {
		return storedState{}, err
	}
	defer closeSession()
	if !b.bound() {
		return storedState{}, ErrControlState
	}
	return b.readRow(ctx, session, &api.TransactionSelector{SingleUse: &api.TransactionOptions{ReadOnly: &api.ReadOnly{Strong: true}}})
}

func (b *serviceBackend) Initialize(ctx context.Context, initialPayload []byte) (storedState, error) {
	if ctx == nil || !backendPayload(initialPayload) {
		return storedState{}, migrate.ErrInvalidArgument
	}
	// Respect an operator's explicit DDL budget. Bound bootstrap monitoring to
	// thirty seconds only when the caller did not supply a deadline.
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	present, err := b.controlSnapshot(ctx)
	if err != nil {
		return storedState{}, err
	}
	if present {
		// An empty existing table may be an interrupted or destroyed authority;
		// only this invocation's positively verified CREATE permits publication.
		return b.Load(ctx)
	}
	var entropy [16]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return storedState{}, ErrBackend
	}
	epoch := hex.EncodeToString(entropy[:])
	op := "gomigrate_bootstrap_" + epoch
	submitErr := b.Submit(ctx, op, []string{controlDDL})
	report, inspectErr := waitDDL(ctx, func(attempt context.Context) (DDLReport, error) { return b.Inspect(attempt, op, []string{controlDDL}) })
	if inspectErr != nil || report.State != Complete {
		// A concurrent creator may already have published a complete authority.
		// Read-only reentry is safe; never insert into its empty table.
		if state, err := b.Load(ctx); err == nil {
			return state, nil
		}
		return storedState{}, errors.Join(ErrControlState, submitErr, inspectErr, ctx.Err())
	}
	present, err = b.controlSnapshot(ctx)
	if err != nil || !present {
		return storedState{}, errors.Join(ErrControlState, err)
	}
	state := storedState{Epoch: epoch, Generation: 0, Payload: append([]byte(nil), initialPayload...)}
	if err := b.write(ctx, nil, state); err != nil {
		return storedState{}, err
	}
	return state, nil
}

func (b *serviceBackend) CompareAndSwap(ctx context.Context, before storedState, payload []byte) (storedState, error) {
	if ctx == nil || !epochPattern.MatchString(before.Epoch) || before.Generation < 0 || before.Generation == math.MaxInt64 || !backendPayload(before.Payload) || !backendPayload(payload) {
		return storedState{}, migrate.ErrInvalidArgument
	}
	present, err := b.controlSnapshot(ctx)
	if err != nil || !present {
		return storedState{}, errors.Join(ErrControlState, err)
	}
	next := storedState{Epoch: before.Epoch, Generation: before.Generation + 1, Payload: append([]byte(nil), payload...)}
	if err := b.write(ctx, &before, next); err != nil {
		return storedState{}, err
	}
	return next, nil
}

func (b *serviceBackend) write(ctx context.Context, before *storedState, next storedState) error {
	session, closeSession, err := b.session(ctx)
	if err != nil {
		return err
	}
	defer closeSession()
	if !b.bound() {
		return ErrControlState
	}
	transaction, err := b.service.Projects.Instances.Databases.Sessions.BeginTransaction(session, &api.BeginTransactionRequest{Options: &api.TransactionOptions{ReadWrite: &api.ReadWrite{}}}).Context(ctx).Do()
	if err != nil {
		return backendPrecommitFailure(ctx, err)
	}
	if transaction == nil || transaction.Id == "" {
		return ErrControlState
	}
	commitStarted := false
	defer func() {
		if !commitStarted && b.bound() {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			_, _ = b.service.Projects.Instances.Databases.Sessions.Rollback(session, &api.RollbackRequest{TransactionId: transaction.Id}).Context(cleanup).Do()
		}
	}()
	if before != nil {
		current, err := b.readRow(ctx, session, &api.TransactionSelector{Id: transaction.Id})
		if err != nil {
			return err
		}
		if current.Epoch != before.Epoch || current.Generation != before.Generation || !bytes.Equal(current.Payload, before.Payload) {
			return migrate.ErrPlanChanged
		}
	} else {
		rows, err := b.readRows(ctx, session, &api.TransactionSelector{Id: transaction.Id})
		if err != nil {
			return err
		}
		if len(rows) != 0 {
			return ErrControlState
		}
	}
	values := map[string]any{"slot": "state", "epoch": next.Epoch, "generation": strconv.FormatInt(next.Generation, 10), "payload": string(next.Payload)}
	sql := "INSERT INTO `GoMigrateControl` (`Slot`, `Epoch`, `Generation`, `Payload`) VALUES (@slot, @epoch, @generation, @payload)"
	if before != nil {
		sql = "UPDATE `GoMigrateControl` SET `Generation`=@generation, `Payload`=@payload WHERE `Slot`=@slot AND `Epoch`=@epoch AND `Generation`=@previous"
		values["previous"] = strconv.FormatInt(before.Generation, 10)
	}
	params, err := json.Marshal(values)
	if err != nil {
		return ErrBackend
	}
	types := map[string]api.Type{"slot": {Code: "STRING"}, "epoch": {Code: "STRING"}, "generation": {Code: "INT64"}, "payload": {Code: "STRING"}}
	if before != nil {
		types["previous"] = api.Type{Code: "INT64"}
	}
	if !b.bound() {
		return ErrControlState
	}
	result, err := b.service.Projects.Instances.Databases.Sessions.ExecuteSql(session, &api.ExecuteSqlRequest{Sql: sql, Params: params, ParamTypes: types, Transaction: &api.TransactionSelector{Id: transaction.Id}, Seqno: 1}).Context(ctx).Do()
	if err != nil {
		return backendPrecommitFailure(ctx, err)
	}
	if result == nil || result.Stats == nil || result.Stats.RowCountExact != 1 {
		return migrate.ErrPlanChanged
	}
	commitStarted = true
	if !b.bound() {
		commitStarted = false
		return ErrControlState
	}
	commit, err := b.service.Projects.Instances.Databases.Sessions.Commit(session, &api.CommitRequest{TransactionId: transaction.Id}).Context(ctx).Do()
	if err != nil {
		// Never retry a possibly committed transaction or overwrite its state.
		return errors.Join(migrate.ErrCommitOutcomeUnknown, backendFailure(ctx, err))
	}
	if commit == nil {
		return errors.Join(migrate.ErrCommitOutcomeUnknown, ErrBackend)
	}
	if !b.bound() {
		return errors.Join(migrate.ErrCommitOutcomeUnknown, ErrControlState)
	}
	stamp, parseErr := time.Parse(time.RFC3339Nano, commit.CommitTimestamp)
	if parseErr != nil || !protoTimestamp.MatchString(commit.CommitTimestamp) || stamp.UTC().Year() < 1 || stamp.UTC().Year() > 9999 {
		return errors.Join(migrate.ErrCommitOutcomeUnknown, ErrBackend)
	}
	return nil
}

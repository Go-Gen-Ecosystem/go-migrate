// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package ql

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/fieldhash"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
)

const controlName = "gomigrate_ql_control"
const historyName = "gomigrate_ql_history"
const controlDDL = "CREATE TABLE gomigrate_ql_control (singleton int64 NOT NULL, instance string NOT NULL, target string NOT NULL, revision int64 NOT NULL, head string NOT NULL);"
const historyDDL = "CREATE TABLE gomigrate_ql_history (revision int64 NOT NULL, plan_id string NOT NULL, payload string NOT NULL, hash string NOT NULL);"
const controlIndexDDL = "CREATE UNIQUE INDEX gomigrate_ql_control_pk ON gomigrate_ql_control (singleton);"
const historyRevisionDDL = "CREATE UNIQUE INDEX gomigrate_ql_history_pk ON gomigrate_ql_history (revision);"
const historyPlanDDL = "CREATE UNIQUE INDEX gomigrate_ql_plan ON gomigrate_ql_history (plan_id);"
const maxEventBytes = 16 << 10

var eventVersion = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)*$`)

type journalState struct {
	Instance, Target, Head string
	Revision               int64
	Applied                []journalEvent
	Found                  *Receipt
}
type journalEvent struct {
	Receipt
	Description, Source, SQLHash, BeforeShape string
	CreateRevision                            int64
}

func journalGenesis(instance, target string) string {
	return fieldhash.Sum("go-migrate/ql/journal/v1", instance, target)
}
func eventHash(previous, payload string) string {
	return fieldhash.Sum("go-migrate/ql/event/v1", previous, payload)
}

func journalShapes(tx *nativeTx) (bool, error) {
	control, err := readObject(tx, controlName)
	if err != nil {
		return false, err
	}
	history, err := readObject(tx, historyName)
	if err != nil {
		return false, err
	}
	if !control.Exists && !history.Exists {
		return false, nil
	}
	if !control.Exists || !history.Exists {
		return false, ErrControlState
	}
	wantControl := objectShape(controlDDL, []objectIndex{{Name: "gomigrate_ql_control_pk", Column: "singleton", Unique: true}})
	wantHistory := objectShape(historyDDL, []objectIndex{{Name: "gomigrate_ql_history_pk", Column: "revision", Unique: true}, {Name: "gomigrate_ql_plan", Column: "plan_id", Unique: true}})
	if control.Shape != wantControl || history.Shape != wantHistory {
		return false, ErrControlState
	}
	return true, nil
}

func namespace(tx *nativeTx, initial bool) error {
	if err := tx.each("SELECT Name FROM __Table;", nil, func(row []any) error {
		if len(row) != 1 {
			return ErrControlState
		}
		name, ok := row[0].(string)
		if !ok {
			return ErrControlState
		}
		if strings.HasPrefix(strings.ToLower(name), "gomigrate_") && (initial || name != controlName && name != historyName) {
			return ErrControlState
		}
		return nil
	}); err != nil {
		return err
	}
	if !initial {
		return nil
	}
	return tx.each("SELECT Name FROM __Index;", nil, func(row []any) error {
		if len(row) != 1 {
			return ErrControlState
		}
		name, ok := row[0].(string)
		if !ok || strings.HasPrefix(strings.ToLower(name), "gomigrate_") {
			return ErrControlState
		}
		return nil
	})
}

func initializeStore(tx *nativeTx, target string) error {
	exists, err := journalShapes(tx)
	if err != nil {
		return err
	}
	if exists {
		_, err := loadStore(tx, target, "")
		return err
	}
	if err := namespace(tx, true); err != nil {
		return err
	}
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return ErrDatabase
	}
	instance := hex.EncodeToString(random[:])
	head := journalGenesis(instance, target)
	for _, ddl := range []string{controlDDL, controlIndexDDL, historyDDL, historyRevisionDDL, historyPlanDDL} {
		if err := tx.exec(ddl); err != nil {
			return err
		}
	}
	if err := tx.exec("INSERT INTO gomigrate_ql_control (singleton, instance, target, revision, head) VALUES ($1, $2, $3, $4, $5);", int64(1), instance, target, int64(0), head); err != nil {
		return err
	}
	if tx.native.RowsAffected != 1 {
		return ErrControlState
	}
	_, err = loadStore(tx, target, "")
	return err
}

func loadStore(tx *nativeTx, target, receiptID string) (journalState, error) {
	exists, err := journalShapes(tx)
	if err != nil {
		return journalState{}, err
	}
	if !exists {
		return journalState{}, ErrControlState
	}
	if err := namespace(tx, false); err != nil {
		return journalState{}, err
	}
	rows, err := tx.rows("SELECT singleton, instance, target, revision, head FROM gomigrate_ql_control;")
	if err != nil {
		return journalState{}, err
	}
	if len(rows) != 1 || len(rows[0]) != 5 {
		return journalState{}, ErrControlState
	}
	singleton, ok0 := rows[0][0].(int64)
	instance, ok1 := rows[0][1].(string)
	storedTarget, ok2 := rows[0][2].(string)
	revision, ok3 := rows[0][3].(int64)
	head, ok4 := rows[0][4].(string)
	if !ok0 || !ok1 || !ok2 || !ok3 || !ok4 || singleton != 1 || !validDigest(instance) || !validDigest(storedTarget) || revision < 0 || !validDigest(head) {
		return journalState{}, ErrControlState
	}
	if storedTarget != target {
		return journalState{}, migrate.ErrApprovalTarget
	}
	state := journalState{Instance: instance, Target: target, Head: journalGenesis(instance, target)}
	live := make(map[string]bool)
	err = tx.each("SELECT revision, plan_id, payload, hash FROM gomigrate_ql_history ORDER BY revision;", nil, func(row []any) error {
		return state.replay(row, live, receiptID)
	})
	if err != nil {
		return journalState{}, err
	}
	if state.Revision != revision || state.Head != head {
		return journalState{}, ErrControlState
	}
	return state, nil
}

// replay verifies one link, applies its stack transition and records the new
// head. The persisted head is checked after scanning the complete journal.
func (state *journalState) replay(row []any, live map[string]bool, receiptID string) error {
	if len(row) != 4 {
		return ErrControlState
	}
	revision, okRevision := row[0].(int64)
	id, okID := row[1].(string)
	payload, okPayload := row[2].(string)
	hash, okHash := row[3].(string)
	if !okRevision || !okID || !okPayload || !okHash || revision != state.Revision+1 ||
		len(payload) > maxEventBytes || hash != eventHash(state.Head, payload) {
		return ErrControlState
	}
	var event journalEvent
	if err := json.Unmarshal([]byte(payload), &event); err != nil {
		return ErrControlState
	}
	// Check the writer's exact encoding, including rejection of duplicate,
	// unknown and trailing fields even if their decoded values look valid.
	canonical, err := encodeEvent(event)
	if err != nil || canonical != payload || event.Revision != revision || event.PlanID != id || !event.matches(*state) {
		return ErrControlState
	}
	if err := state.applyEvent(event, live); err != nil {
		return err
	}
	if id == receiptID {
		if state.Found != nil {
			return ErrControlState
		}
		receipt := event.Receipt
		state.Found = &receipt
	}
	state.Head, state.Revision = hash, revision
	return nil
}

func (e journalEvent) matches(state journalState) bool {
	if e.Target != state.Target || e.Instance != state.Instance || e.CreateRevision < 1 || e.CreateRevision > e.Revision {
		return false
	}
	if len(e.Version) > 128 || !eventVersion.MatchString(e.Version) || source.Canonical(e.Version) != e.Version ||
		!identifier.MatchString(e.Table) || profile.Protected(e.Table) {
		return false
	}
	return validDigest(e.Checksum) && validDigest(e.Shape) && validDigest(e.SQLHash) &&
		e.Marker == markerFor(e.Instance, e.Target, e.CreateRevision, e.Version, e.Checksum, e.Table) &&
		e.PlanID == eventID(state, e)
}

func (state *journalState) applyEvent(event journalEvent, live map[string]bool) error {
	n := len(state.Applied)
	switch event.Direction {
	case migrate.Up:
		if event.CreateRevision != event.Revision || event.BeforeShape != "" || live[event.Table] ||
			n > 0 && source.Compare(state.Applied[n-1].Version, event.Version) >= 0 {
			return ErrControlState
		}
		live[event.Table] = true
		state.Applied = append(state.Applied, event)
	case migrate.Down:
		if n == 0 || !event.reverts(state.Applied[n-1]) {
			return ErrControlState
		}
		delete(live, event.Table)
		state.Applied[n-1] = journalEvent{}
		state.Applied = state.Applied[:n-1]
	default:
		return ErrControlState
	}
	return nil
}

func (e journalEvent) reverts(up journalEvent) bool {
	return e.Version == up.Version && e.Table == up.Table && e.Checksum == up.Checksum &&
		e.Marker == up.Marker && e.Shape == up.Shape && e.BeforeShape == up.Shape && e.CreateRevision == up.CreateRevision
}

func encodeEvent(event journalEvent) (string, error) {
	data, err := json.Marshal(event)
	if err != nil || len(data) > maxEventBytes-128 {
		return "", migrate.ErrInvalidArgument
	}
	return string(data), nil
}

func appendStore(tx *nativeTx, state journalState, plan Plan) error {
	payload, err := encodeEvent(plan.event)
	if err != nil {
		return err
	}
	head := eventHash(state.Head, payload)
	if err := tx.exec("UPDATE gomigrate_ql_control SET revision = $1, head = $2 WHERE singleton == $3 && instance == $4 && target == $5 && revision == $6 && head == $7;", state.Revision+1, head, int64(1), state.Instance, state.Target, state.Revision, state.Head); err != nil {
		return err
	}
	if tx.native.RowsAffected != 1 {
		return errors.Join(migrate.ErrPlanChanged, ErrControlState)
	}
	if err := tx.exec("INSERT INTO gomigrate_ql_history (revision, plan_id, payload, hash) VALUES ($1, $2, $3, $4);", state.Revision+1, plan.ID, payload, head); err != nil {
		return err
	}
	if tx.native.RowsAffected != 1 {
		return ErrControlState
	}
	return nil
}

// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package rqlite_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/go-gen-ecosystem/go-migrate/rqlite"
)

// The shared scenario crosses a real loopback admission listener with two
// independent HTTP clients. Only the trusted admin client bypasses admission;
// it uses the exact same canonical endpoint for real backup/load and rebinding.
func TestNativeRestoreWriteWindow(t *testing.T) {
	f := newExclusiveRqliteFixture(t)
	empty := f.snapshot()
	var binding rqlite.Binding
	definitions := make(map[string]map[string]bool)
	var controls [][]any
	admin, err := rqlite.NewClient(f.endpoint, f.http)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("project=go-migrate owner=%s resources=exclusive node %s; owned main tables gomigrate_target,gomigrate_events,window_before,window_after; window_blocked must remain absent; bounded backups in memory; termination=close admission children/listener then independently verify exact binding/schema/rows before restoring original empty snapshot", t.Name(), f.endpoint)
	t.Cleanup(func() {
		if binding.Instance == "" {
			t.Error("retained fixture without a confirmed enrollment owner")
			return
		}
		current, err := admin.InspectBinding(f.ctx, binding.Target)
		if err != nil || current != binding {
			t.Error("retained fixture: maintenance binding identity changed")
			return
		}
		schema := f.schema()
		observedControls := make([][]any, 0, len(controls))
		for _, row := range schema {
			if len(row) != 4 || row[0] != "table" || row[1] != row[2] {
				t.Error("retained fixture: unexpected schema object")
				return
			}
			name, ok := row[1].(string)
			if !ok {
				t.Error("retained fixture: invalid schema name")
				return
			}
			if name == "gomigrate_target" || name == "gomigrate_events" {
				observedControls = append(observedControls, row)
				continue
			}
			sql, ok := row[3].(string)
			if !ok || !definitions[name][sql] {
				t.Error("retained fixture: application SQL differs from this run's exact reviewed definitions")
				return
			}
			rows := f.sql(true, "SELECT id,owner FROM main."+name)[0].Values
			expected := [][]any(nil)
			if name == "window_before" {
				expected = [][]any{{float64(1), "acknowledged-before-backup"}}
			}
			if name == "window_after" && len(rows) > 0 {
				expected = [][]any{{float64(1), "acknowledged-after-backup"}}
			}
			if !reflect.DeepEqual(rows, expected) {
				t.Error("retained fixture: owned application row inventory changed")
				return
			}
		}
		if !reflect.DeepEqual(observedControls, controls) {
			t.Error("retained fixture: coordinator definitions changed")
			return
		}
		t.Log("verified exclusive maintenance fixture ownership; restoring its original empty in-memory backup")
		f.load(empty)
		f.assertEmpty()
	})
	runRestoreWindow(t, windowBackend{
		endpoint: f.endpoint, transport: f.http.Transport, snapshot: f.snapshot, restore: f.load,
		query: func(statement string, args ...any) [][]any {
			return f.sql(true, append([]any{statement}, args...))[0].Values
		},
		exec: func(statement string, args ...any) { f.sql(false, append([]any{statement}, args...)) },
		registered: func(next rqlite.Binding) {
			binding = next
			t.Logf("project=go-migrate owner=%s run=%s restore_generation=%s binding_revision=%d", t.Name(), binding.Instance, binding.Target.RestoreGeneration, binding.Revision)
		},
		reviewed: func(plan rqlite.Plan) {
			if controls == nil {
				controls = f.controlSchema("gomigrate_target", "gomigrate_events")
			}
			stored := strings.Replace(plan.SQL, `CREATE TABLE "main".`, "CREATE TABLE ", 1)
			if definitions[plan.Table] == nil {
				definitions[plan.Table] = make(map[string]bool)
			}
			definitions[plan.Table][stored] = true
		},
	})
}

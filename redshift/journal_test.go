// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package redshift

import (
	"errors"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

func TestJournalDeletionReplacementAndDuplicateEventsRefuseApproval(t *testing.T) {
	for _, change := range []string{"deleted_history", "missing_history", "duplicate_event", "replaced_epoch"} {
		t.Run(change, func(t *testing.T) {
			w, _, r := testRunner(t)
			p, err := r.Plan(t.Context(), migrate.Up)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = r.Execute(t.Context(), migrate.Up, p.ID); err != nil {
				t.Fatal(err)
			}
			next, err := r.Plan(t.Context(), migrate.Up)
			if err != nil {
				t.Fatal(err)
			}
			switch change {
			case "deleted_history":
				mustExec(t, w, `DELETE FROM stage.gomigrate_rs_events`)
			case "missing_history":
				conn := &wireConn{w: w}
				if _, err = conn.ExecContext(t.Context(), `DROP TABLE "stage"."gomigrate_rs_events" RESTRICT`, nil); err != nil {
					t.Fatal(err)
				}
			case "duplicate_event":
				mustExec(t, w, `INSERT INTO stage.gomigrate_rs_events SELECT * FROM stage.gomigrate_rs_events`)
			case "replaced_epoch":
				mustExec(t, w, `UPDATE stage.gomigrate_rs_control SET instance=$1`, p.Marker)
				mustExec(t, w, `UPDATE rs_meta SET comment=$1 WHERE name IN ('gomigrate_rs_control','gomigrate_rs_events')`, "gomigrate:redshift:v1:"+p.Marker)
			}
			before := w.ddl
			if _, err = r.Execute(t.Context(), migrate.Up, next.ID); !errors.Is(err, ErrControlState) || w.ddl != before || objectCount(t, w, "more") != 0 {
				t.Fatalf("corrupt journal admitted approval: %v", err)
			}
		})
	}
}

func TestExplicitRebootstrapCreatesFreshEpochAndInvalidatesOldApproval(t *testing.T) {
	w, _, r := testRunner(t)
	p, err := r.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	old, err := r.InspectBinding(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	conn := &wireConn{w: w}
	for _, name := range []string{historyName, controlName} {
		if _, err = conn.ExecContext(t.Context(), "DROP TABLE "+qualified("stage", name)+" RESTRICT", nil); err != nil {
			t.Fatal(err)
		}
	}
	if err = r.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	fresh, err := r.InspectBinding(t.Context())
	if err != nil || fresh.Instance == old.Instance {
		t.Fatalf("bootstrap reused wiped epoch: %v", err)
	}
	before := w.ddl
	if _, err = r.Execute(t.Context(), migrate.Up, p.ID); !errors.Is(err, migrate.ErrPlanChanged) || w.ddl != before {
		t.Fatalf("old approval survived new journal: %v", err)
	}
}

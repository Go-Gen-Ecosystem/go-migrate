// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	"github.com/go-gen-ecosystem/go-migrate/internal/dialect"
)

// printer renders a command's result (see model.go) as text or as the JSON
// envelope, and remembers the first write error ("errors are values").
type printer struct {
	w       io.Writer
	err     error
	json    bool
	command string
}

func newPrinter(cmd *cobra.Command, g *globals) *printer {
	return &printer{w: cmd.OutOrStdout(), json: g.json(), command: cmd.Name()}
}

func (p *printer) printf(format string, a ...any) {
	if p.err == nil && !p.json {
		_, p.err = fmt.Fprintf(p.w, format, a...)
	}
}

// emit writes data as the JSON envelope, or runs text in text mode.
func (p *printer) emit(data any, text func()) {
	if !p.json {
		text()
		return
	}
	if p.err == nil {
		p.err = encode(p.w, okEnvelope(p.command, data))
	}
}

// result combines the command's error with any output error.
func (p *printer) result(err error) error { return errors.Join(err, p.err) }

func encode(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func writeErrorJSON(w io.Writer, command string, err error) {
	_ = encode(w, errEnvelope(command, err))
}

func (p *printer) plan(s *session, dir migrate.Direction, ms []migrate.Migration, id string, sql bool) {
	data := newPlan(s.m, dir, ms, id, sql)
	p.planData(data, s.dialect)
}

func (p *printer) planData(data planJSON, dialectName string) {
	p.emit(data, func() {
		p.rqliteTarget(data.Target)
		if b := data.RedshiftBinding; b != nil {
			p.printf("Redshift namespace: %s | Database: %s | Schema: %s | Restore generation: %s\n", b.Target.Namespace, b.Target.Database, b.Target.Schema, b.Target.RestoreGeneration)
		}
		p.cloudReview(data.nativeReviewMetadata)
		if data.Target != nil && data.OwnershipMode != "" {
			p.printf("Ownership mode: %s\nWarning: %s\n", data.OwnershipMode, data.Warning)
		}
		if len(data.Migrations) == 0 && len(data.Callbacks) == 0 {
			p.printf("Nothing to do.\n")
			p.printf("Plan ID: %s\n", data.PlanID)
			return
		}
		verb := map[string]string{"up": "apply", "down": "roll back"}[data.Direction]
		if profile, ok := nativeProfileFor(dialectName); ok && profile.previewLanguage != "" {
			p.printf("Native %s %s preview:\n", profile.name, profile.previewLanguage)
		}
		if data.OwnershipMode != "" && data.Target == nil {
			p.printf("Ownership mode: %s\nWarning: %s\n", data.OwnershipMode, data.Warning)
		}
		p.printf("Would %s %d migration(s):\n", verb, len(data.Migrations))
		for _, mj := range data.Migrations {
			note := ""
			switch {
			case mj.HistoryOnly:
				note = "\t(remove history row only)"
			case mj.Conditional:
				note = "\t(conditional: preconditions decide at run time)"
			}
			p.printf("  %s\t%s%s\n", mj.label(), mj.Source, note)
			if (data.Target != nil || dialectName == config.QLDriver || data.RedshiftBinding != nil || data.CloudBinding != nil) && mj.AutomaticRollback != nil {
				p.printf("    Automatic rollback eligible: %t (physical guards still apply)\n", *mj.AutomaticRollback)
			}
			for _, stmt := range mj.Statements {
				p.planSQL(dialectName, stmt)
			}
			for _, command := range mj.Commands {
				p.printf("    %s\n", command)
			}
		}
		if len(data.Callbacks) > 0 {
			p.printf("Callbacks:\n")
		}
		for _, cb := range data.Callbacks {
			p.printf("  %s\t%s\n", cb.Event, cb.Source)
			for _, stmt := range cb.Statements {
				p.planSQL(dialectName, stmt)
			}
		}
		p.printf("Plan ID: %s (pass --expect-plan to run exactly this plan)\n", data.PlanID)
	})
}

func (p *printer) planSQL(dialectName, stmt string) {
	if dialectName == dialect.SQLServer {
		p.printf("    %s\n    GO\n", stmt)
		return
	}
	if dialectName == dialect.Oracle || dialectName == config.SpannerDriver {
		p.printf("    %s\n", stmt)
		return
	}
	p.printf("    %s;\n", stmt)
}

// run renders what a run did. It is also called when the run failed part-way,
// so the user sees which migrations completed; in JSON mode a failed run is
// reported by the error envelope instead.
func (p *printer) run(verb string, r *migrate.Result, runErr error) {
	if p.json && runErr != nil {
		return
	}
	data := newRun(r)
	p.emit(data, func() {
		if len(data.Applied) == 0 {
			if runErr == nil {
				p.printf("Nothing to do.\n")
			}
			return
		}
		for _, a := range r.Applied {
			note := ""
			if a.MarkedRan {
				note = " [marked ran: precondition]"
			}
			p.printf("%s %s (%s) in %s%s\n", verb, a.Label(), a.Description, a.Duration.Round(time.Millisecond), note)
		}
		p.printf("%s %d migration(s).\n", verb, len(r.Applied))
	})
}

func (p *printer) statusData(data statusJSON) {
	p.emit(data, func() {
		tab := tabwriter.NewWriter(p.w, 0, 0, 2, ' ', 0)
		tw := &printer{w: tab}
		showPolicy := len(data.Migrations) > 0 && data.Migrations[0].AutomaticRollback != nil
		tw.printf("VERSION\tDESCRIPTION\tSTATE\tINSTALLED ON\tTAG\tSOURCE")
		if showPolicy {
			tw.printf("\tAUTOMATIC ROLLBACK")
		}
		tw.printf("\n")
		for _, mj := range data.Migrations {
			on := ""
			if mj.InstalledOn != nil {
				on = mj.InstalledOn.Format(time.RFC3339)
			}
			tw.printf("%s\t%s\t%s\t%s\t%s\t%s", mj.label(), mj.Description, mj.State, on, mj.Tag, mj.Source)
			if showPolicy && mj.AutomaticRollback != nil {
				tw.printf("\t%t", *mj.AutomaticRollback)
			}
			tw.printf("\n")
		}
		if tw.err == nil {
			tw.err = tab.Flush()
		}
		if p.err = tw.err; p.err != nil {
			return
		}
		current := data.Current
		if current == "" {
			current = "none"
		}
		p.printf("\nCurrent version: %s | Pending: %d | Dirty: %t\n", current, data.Pending, data.Dirty)
		if data.CallbackRecoveryRequired {
			p.printf("Run-level SQL callbacks need recovery. Inspect their effects before running repair %s --clear-failed.\n", migrate.RunCallbacksRepairKey)
		}
	})
}

func (p *printer) repairPlan(plan *migrate.RepairPlan) {
	data := map[string]any{"dry_run": true, "migration": plan.Migration, "action": plan.Action,
		"state": plan.State, "stored_checksum": plan.StoredChecksum, "stored_kind": plan.StoredKind}
	if plan.Action == migrate.RepairAcceptChecksum {
		data["new_checksum"], data["new_kind"] = plan.NewChecksum, plan.NewKind
	}
	p.emit(data, func() {
		if plan.Action == migrate.RepairClearFailed {
			if plan.Migration == migrate.RunCallbacksRepairKey {
				p.printf("Would remove the %s marker. Inspect callback effects and make another run safe before clearing it.\n", plan.Migration)
				return
			}
			p.printf("Would remove history row for %s (state: %s). Restore the schema by hand before clearing it.\n", plan.Migration, plan.State)
			return
		}
		p.printf("Would realign history for %s (state: %s):\n", plan.Migration, plan.State)
		p.printf("  Stored checksum: %q (%s)\n  New checksum:    %q (%s)\n", plan.StoredChecksum, plan.StoredKind, plan.NewChecksum, plan.NewKind)
	})
}

func (p *printer) findings(findings []migrate.Finding) {
	p.emit(newFindings(findings), func() {
		if len(findings) == 0 {
			p.printf("No findings.\n")
			return
		}
		for _, f := range findings {
			where := f.Source
			if f.Statement > 0 {
				where = fmt.Sprintf("%s statement %d", f.Source, f.Statement)
			}
			p.printf("%s [%s] %s: %s\n    hint: %s\n", where, f.Severity, f.Rule, f.Message, f.Hint)
		}
		p.printf("%d finding(s).\n", len(findings))
	})
}

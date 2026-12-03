// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package managedcli

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestRunUsesProductionCLIWithOnlyInjectedDatabaseSettings(t *testing.T) {
	t.Setenv("GOMIGRATE_DRIVER", "postgres")
	t.Setenv("GOMIGRATE_DSN", "postgres://ambient-secret@not-used.invalid/db")
	// Bootstrap is source-free. Missing required target selectors rejects this
	// explicit native profile before DNS, credential lookup or database access.
	result, err := Run(t.Context(), "redshift", "redshift://test-user:private-secret-never-print@not-used.invalid/staging", ".", "bootstrap")
	if err != nil || result.OK || result.ExitCode == 0 || result.Error == nil || result.Error.Code != "invalid_argument" {
		t.Fatalf("production CLI failure contract: result=%+v err=%v", result, err)
	}
	raw, err := json.Marshal(result)
	if err != nil || strings.Contains(string(raw), "private-secret") || strings.Contains(string(raw), "ambient-secret") {
		t.Fatal("managed harness exposed credential-bearing output")
	}
}

func TestCaptureBoundsAndHarnessFailuresExposeNoRawOutput(t *testing.T) {
	w := boundedOutput{limit: 4}
	for _, part := range []string{"abc", "private-secret"} {
		if n, err := w.Write([]byte(part)); err != nil || n != len(part) {
			t.Fatal("capture altered the CLI write result")
		}
	}
	if !w.overflow || w.buffer.Len() != 4 || w.total != 17 {
		t.Fatalf("unbounded capture: bytes=%d total=%d", w.buffer.Len(), w.total)
	}
	err := contractError(1, w.total, 0)
	if !errors.Is(err, ErrEnvelope) || strings.Contains(err.Error(), "private-secret") {
		t.Fatalf("unsafe failure diagnostic: %v", err)
	}
	if !echoedCredentials([]byte(`{"error":"redshift://user:secret@host/db"}`), "redshift://user:secret@host/db") {
		t.Fatal("full DSN echo was not rejected")
	}
}

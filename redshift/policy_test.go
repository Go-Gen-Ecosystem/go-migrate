// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package redshift

import (
	"errors"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

func TestDownRequiresVisibleAndAbsentSecurityPolicies(t *testing.T) {
	for _, change := range []string{"invisible", "rls", "masking", "security_admin"} {
		t.Run(change, func(t *testing.T) {
			w, _, r := testRunner(t)
			// Up does not require security-administrator privileges.
			w.superuser = false
			up, err := r.Plan(t.Context(), migrate.Up)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = r.Execute(t.Context(), migrate.Up, up.ID); err != nil {
				t.Fatal(err)
			}
			w.superuser = true
			down, err := r.Plan(t.Context(), migrate.Down)
			if err != nil {
				t.Fatal(err)
			}
			w.policyReads = 0
			switch change {
			case "invisible":
				w.superuser = false
			case "rls", "masking":
				w.policyKind = change
			case "security_admin":
				w.superuser, w.securityAdmin = false, true
			}
			before := w.ddl
			_, err = r.Execute(t.Context(), migrate.Down, down.ID)
			if change == "security_admin" {
				if err != nil || objectCount(t, w, "events") != 0 || w.policyReads < 2 {
					t.Fatalf("visible clean table refused: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrEvidence) || w.ddl != before || objectCount(t, w, "events") != 1 {
				t.Fatalf("unproven policy state admitted DROP: %v", err)
			}
			if change == "invisible" && w.policyReads != 0 {
				t.Fatal("invisible zero-row policy views were trusted")
			}
			if _, found, err := r.Receipt(t.Context(), up.ID); err != nil || !found {
				t.Fatalf("policy refusal changed receipt: %t %v", found, err)
			}
		})
	}
}

// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cqlrunner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

func TestMetadataClassificationKeepsOneProductDiagnosticAndOriginalChain(t *testing.T) {
	for _, product := range []string{"Cassandra", "ScyllaDB"} {
		t.Run(product, func(t *testing.T) {
			control := errors.New("the " + product + " control state is inconsistent")
			topology := errors.New("cannot certify the " + product + " target topology")
			evidence := errors.New("cannot certify " + product + " table evidence")
			for _, tc := range []struct {
				name            string
				public, private error
			}{{"topology", topology, ErrTopology}, {"evidence", evidence, ErrEvidence}} {
				t.Run(tc.name, func(t *testing.T) {
					original := fmt.Errorf("member observation: %w", errors.Join(tc.public, context.DeadlineExceeded))
					classified := MetadataError(original, topology, evidence)
					if classified.Error() != original.Error() || !errors.Is(classified, tc.private) || !errors.Is(classified, tc.public) || !errors.Is(classified, context.DeadlineExceeded) {
						t.Fatalf("classification changed original evidence: %v", classified)
					}
					mapped := MapError(classified, control, topology, evidence)
					if mapped.Error() != original.Error() || strings.Count(mapped.Error(), tc.public.Error()) != 1 || strings.Contains(mapped.Error(), tc.private.Error()) {
						t.Fatalf("duplicate or internal metadata diagnostic: %v", mapped)
					}
					if !errors.Is(mapped, original) || !errors.Is(mapped, tc.public) || !errors.Is(mapped, tc.private) || !errors.Is(mapped, context.DeadlineExceeded) {
						t.Fatal("mapping lost the original error chain")
					}
					if again := MapError(mapped, control, topology, evidence); again.Error() != original.Error() {
						t.Fatalf("repeated boundary mapping changed text: %v", again)
					}
				})
			}
			for _, pair := range [][2]error{{ErrControlState, control}, {ErrTopology, topology}, {ErrEvidence, evidence}} {
				if MapError(pair[0], control, topology, evidence) != pair[1] {
					t.Fatal("direct sentinel identity changed")
				}
			}
			plain := fmt.Errorf("caller validation: %w", migrate.ErrInvalidArgument)
			if MapError(plain, control, topology, evidence) != plain || MetadataError(plain, topology, evidence) != plain || MetadataError(nil, topology, evidence) != nil {
				t.Fatal("unclassified errors were changed")
			}
		})
	}
}

func TestControlErrorMappingPreservesContextAndRedactsUntrustedCause(t *testing.T) {
	control := errors.New("public control state is unavailable")
	topology := errors.New("public topology evidence is unavailable")
	evidence := errors.New("public table evidence is unavailable")
	// Raw server text must be removed by controlError before public mapping.
	classified := MetadataError(fmt.Errorf("private-password/coordinator-query: %w", errors.Join(topology, context.Canceled)), topology, evidence)
	err := fmt.Errorf("journal schema evidence: %w", controlError(context.Background(), classified))
	mapped := MapError(err, control, topology, evidence)
	if !strings.HasPrefix(mapped.Error(), "journal schema evidence: ") || strings.Contains(mapped.Error(), "private") {
		t.Fatalf("redaction or useful journal context changed: %v", mapped)
	}
	for _, sentinel := range []error{control, ErrControlState, migrate.ErrApprovalTarget, context.Canceled, topology, ErrTopology} {
		if !errors.Is(mapped, sentinel) {
			t.Fatalf("mapping lost %v", sentinel)
		}
	}
}

func TestMetadataMappingRetainsBothCategoriesAndTypedWrappedDetails(t *testing.T) {
	control := errors.New("public control")
	topology := errors.New("public topology")
	evidence := errors.New("public table")
	detail := &contextDetail{message: "bounded observation could not complete"}
	original := fmt.Errorf("physical preflight: %w", errors.Join(topology, evidence, detail))
	mapped := MapError(MetadataError(original, topology, evidence), control, topology, evidence)
	var retained *contextDetail
	if mapped.Error() != original.Error() || !errors.As(mapped, &retained) || retained != detail {
		t.Fatalf("meaningful wrapped detail lost: %v", mapped)
	}
	for _, sentinel := range []error{topology, evidence, ErrTopology, ErrEvidence} {
		if !errors.Is(mapped, sentinel) {
			t.Fatalf("lost metadata category %v", sentinel)
		}
	}
}

type contextDetail struct{ message string }

func (e *contextDetail) Error() string { return e.message }

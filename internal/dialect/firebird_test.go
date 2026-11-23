// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package dialect_test

import (
	"errors"
	"testing"

	"github.com/go-gen-ecosystem/go-migrate/internal/dialect"
)

func TestFirebirdCatalogRegistrationCannotSelectExecution(t *testing.T) {
	for _, name := range []string{"firebird", " FIREBIRD "} {
		catalog, err := dialect.LookupCatalog(name)
		if err != nil || catalog.Name() != "firebird" || !catalog.Lexical().Firebird || !catalog.TransactionalDDL() {
			t.Fatalf("Firebird catalog registration=%v error=%v", catalog, err)
		}
		if _, err := dialect.Lookup(name); !errors.Is(err, dialect.ErrUnsupported) {
			t.Fatalf("offline profile exposed execution: %v", err)
		}
	}
	redshift, err := dialect.LookupCatalog("redshift")
	if err != nil || !redshift.Lexical().DollarQuotes || redshift.Lexical().Firebird {
		t.Fatal("offline registration changed Redshift lexical behavior")
	}
	if _, err := dialect.LookupCatalog("not-a-dialect"); !errors.Is(err, dialect.ErrUnsupported) {
		t.Fatal("catalog registration widened unsupported execution")
	}
}

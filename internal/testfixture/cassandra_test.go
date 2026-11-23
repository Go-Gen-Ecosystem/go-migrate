// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package testfixture

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestCassandraSharedFixtureAdmission(t *testing.T) {
	addresses, err := CassandraAddresses(" 127.0.0.1:09042 , [::1]:9042 ", "1")
	if err != nil || len(addresses) != 2 || addresses[0] != "127.0.0.1:9042" || addresses[1] != "[::1]:9042" {
		t.Fatalf("loopback normalization: %v %v", addresses, err)
	}
	if _, err := CassandraAddresses("127.0.0.1:09042,127.0.0.1:9042", "1"); err == nil {
		t.Fatal("alternate port spelling bypassed distinct-node guard")
	}
	owner := strings.Repeat("a", 32)
	if !safeCassandraNamespace("gm_cli_cql_"+owner, owner) {
		t.Fatal("owned namespace rejected")
	}
	for _, name := range []string{owner, "gm_cql_" + strings.Repeat("b", 32), `gm_";DROP` + owner, strings.Repeat("x", 17) + owner} {
		if safeCassandraNamespace(name, owner) {
			t.Fatal("unowned or unsafe namespace admitted")
		}
	}
}

func TestWaitCassandraUsesBoundedContextAndPreservesCancellation(t *testing.T) {
	called := false
	if err := WaitCassandra(t.Context(), func(ctx context.Context) error {
		called = true
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("fixture observation has no deadline")
		}
		return nil
	}); err != nil || !called {
		t.Fatalf("bounded observation: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := WaitCassandra(ctx, func(context.Context) error { t.Fatal("canceled waiter performed IO"); return nil }); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

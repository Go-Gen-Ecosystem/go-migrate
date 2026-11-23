// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"errors"
	"maps"
	"slices"
	"testing"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
)

// Both engines accept the same native protocol. An operator can supply a
// syntactically valid DSN for the wrong product and reach a writable cluster.
func TestNativeCQLWrongProductCannotBootstrap(t *testing.T) {
	t.Run("cassandra", func(t *testing.T) {
		f := cassandraNativeOpen(t)
		keyspace, env := f.keyspace(t)
		checkWrongCQLProduct(t, f, keyspace, env, "scylladb")
	})
	t.Run("scylladb", func(t *testing.T) {
		f := scyllaNativeOpen(t)
		keyspace, env := scyllaNativeKeyspace(t, f)
		checkWrongCQLProduct(t, f, keyspace, env, "cassandra")
	})
}

func checkWrongCQLProduct(t *testing.T, f cassandraNativeFixture, keyspace string, env map[string]string, other string) {
	t.Helper()
	wrong := maps.Clone(env)
	wrong["GOMIGRATE_DRIVER"] = other
	wrong["GOMIGRATE_DSN"] = other + "://" + f.addresses[0] + "/" + keyspace
	result, code := cassandraNativeRun(t, wrong, "--dir", "missing", "bootstrap")
	if code == ExitOK || result.OK || result.Error == nil || !slices.Contains(result.Error.Codes, other+"_topology_unavailable") {
		t.Fatalf("bootstrap against %s through %s returned exit %d, error %+v", env["GOMIGRATE_DRIVER"], other, code, result.Error)
	}
	for _, node := range f.nodes {
		var id gocql.UUID
		err := node.Query("SELECT id FROM system_schema.tables WHERE keyspace_name=? AND table_name='gomigrate_history'", keyspace).ScanContext(t.Context(), &id)
		if !errors.Is(err, gocql.ErrNotFound) {
			t.Fatalf("wrong product created a journal or table absence could not be established: %v", err)
		}
	}
	cassandraNativeSuccess(t, env, "--dir", "missing", "bootstrap")
	f.journal(t, keyspace, 0)
}

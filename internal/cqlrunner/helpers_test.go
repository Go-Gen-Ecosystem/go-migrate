// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cqlrunner

import (
	"context"
	"testing"
	"testing/fstest"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	"github.com/go-gen-ecosystem/go-migrate/internal/cqlschema"
)

func catalogFixture(cql string) fstest.MapFS {
	return fstest.MapFS{"001_events.up.cql": {Data: []byte(cql)}}
}
func testCatalog(files fstest.MapFS) (*cqlschema.Catalog, error) {
	return cqlschema.ParseCatalog(files, func(string) bool { return false })
}
func catalogStatement(t *testing.T, cql string) Statement {
	t.Helper()
	s, err := compileStatement([]byte(cql))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

type testBackend struct{}

func (testBackend) Target(context.Context) (Target, error) { return Target{}, ErrTopology }
func (testBackend) Table(context.Context, Target, string) (Evidence, error) {
	return Evidence{}, ErrEvidence
}
func (testBackend) ControlTable(context.Context) (string, bool, error) { return "", false, ErrTopology }
func (testBackend) Query(string, ...any) (*gocql.Query, error)         { return nil, ErrTopology }
func (testBackend) Dispatch(context.Context, Target, string) error     { return ErrTopology }

// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"errors"
	"slices"
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	"github.com/go-gen-ecosystem/go-migrate/mongodb"
)

func TestMongoDatabaseSelection(t *testing.T) {
	for _, tc := range []struct {
		dsn, configured, want string
	}{
		{"mongodb://one:27017,two:27017/store?replicaSet=rs", "", "store"},
		{"mongodb+srv://deployment/store?authSource=admin", "store", "store"},
		{"mongodb://%2Ftmp%2Fmongodb.sock/?authSource=admin", "store", "store"},
		{"mongodb://user:private-value@host/tenant%2B1", "", "tenant+1"},
		{"mongodb://host/?authSource=admin", "", ""},
		{"mongodb://host/a", "b", ""},
		{"mongodb://user:private-value@host/%2", "", ""},
		{"postgres://user:private-value@host/db", "", ""},
	} {
		got, err := mongoDatabaseName(config.Database{DSN: tc.dsn, Name: tc.configured})
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("got database %q, err %v; want %q", got, err, tc.want)
		}
		if err != nil && strings.Contains(err.Error(), "private-value") {
			t.Fatal("database validation disclosed URI credentials")
		}
	}
}

func TestMongoErrorsPreserveApprovalAndCommitOutcomes(t *testing.T) {
	stale := errors.Join(mongodb.ErrNotCommitted, migrate.ErrNotEnoughApplied, migrate.ErrPlanChanged)
	if got := errorCodes(stale); !slices.Equal(got, []string{"plan_changed", "not_enough_applied"}) {
		t.Fatalf("stale rollback lost its primary outcome or underlying cause: %v", got)
	}
	for _, item := range []struct {
		err  error
		code string
	}{
		{errors.Join(migrate.ErrCommitOutcomeUnknown, mongodb.ErrTimeout), "commit_outcome_unknown"},
		{errors.Join(mongodb.ErrNotCommitted, migrate.ErrPlanChanged), "plan_changed"},
		{errors.Join(mongodb.ErrNotCommitted, mongodb.ErrCommandFailed), "transaction_not_committed"},
		{mongodb.ErrControlState, "mongodb_control_state"},
	} {
		if got := errorCodes(item.err); !slices.Equal(got, []string{item.code}) {
			t.Errorf("got %v, want %s", got, item.code)
		}
	}
}

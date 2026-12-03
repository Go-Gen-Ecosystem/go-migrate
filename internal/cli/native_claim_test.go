// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
)

type legacyClaimFixture struct {
	nativeSessionFixture
	resumed int
}

func (*legacyClaimFixture) inspectClaim(context.Context, *printer) error { return nil }
func (s *legacyClaimFixture) resume(context.Context) error               { s.resumed++; return nil }

type tokenClaimFixture struct {
	nativeSessionFixture
	token string
}

func (*tokenClaimFixture) inspectClaim(context.Context, *printer) error { return nil }
func (s *tokenClaimFixture) resumeClaim(_ context.Context, token string) error {
	s.token = token
	return nil
}

func TestNativeRecoveryCapabilitiesPreserveLegacyAndRequireExactTokens(t *testing.T) {
	token := strings.Repeat("a", 32)
	legacy := &legacyClaimFixture{}
	if err := resumeNativeClaim(t.Context(), &session{native: legacy}, ""); err != nil || legacy.resumed != 1 {
		t.Fatalf("legacy resume changed: %v", err)
	}
	if err := resumeNativeClaim(t.Context(), &session{native: legacy}, token); !errors.Is(err, migrate.ErrInvalidArgument) || legacy.resumed != 1 {
		t.Fatal("legacy driver silently ignored supplied token")
	}
	native := &tokenClaimFixture{}
	for _, token := range []string{"", "invalid-private-token", strings.Repeat("A", 32)} {
		if err := resumeNativeClaim(t.Context(), &session{native: native}, token); !errors.Is(err, migrate.ErrInvalidArgument) || native.token != "" {
			t.Fatal("token-bound recovery accepted an invalid token")
		}
	}
	if err := resumeNativeClaim(t.Context(), &session{native: native}, token); err != nil || native.token != token {
		t.Fatalf("reviewed token changed: %v", err)
	}
	for _, driver := range []string{config.CockroachDBDriver, config.YugabyteDBDriver, config.CrateDBDriver, config.Neo4jDriver, config.CassandraDriver, config.ScyllaDBDriver, config.ClickHouseDriver} {
		var out, stderr bytes.Buffer
		code := Run(t.Context(), "test", []string{"--driver", driver, "--dsn", "${UNUSED_RECOVERY_DSN}", "-o", "json", "resume", "--token", "invalid-private-token"}, &out, &stderr, func(name string) (string, bool) {
			if name == "UNUSED_RECOVERY_DSN" {
				t.Fatal("invalid token expanded database credentials")
			}
			return "", false
		})
		if code != ExitError || decode(t, out.String()).Error.Code != "invalid_argument" || strings.Contains(out.String()+stderr.String(), "invalid-private-token") {
			t.Fatalf("invalid token reached connection: %s %d %s %s", driver, code, &out, &stderr)
		}
	}
	// Cancellation is a separate optional capability; legacy resume support
	// alone cannot grant cancellation to ClickHouse or Cassandra.
	if _, ok := any(legacy).(nativeClaimCanceler); ok {
		t.Fatal("legacy resume exposed cancellation")
	}
	var neo nativeClaimCanceler = (*neo4jSession)(nil)
	if err := neo.cancelClaim(t.Context(), token); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal("nil Neo4j cancellation adapter lost guard")
	}
}

func TestNativeTokenRecoveryConfirmsOnlyItsReceipt(t *testing.T) {
	for _, tc := range []struct {
		native nativeSession
		driver string
		want   string
		absent string
	}{
		{&tokenClaimFixture{}, config.CockroachDBDriver, "resumed", "dirty"},
		{&yugabyteDBSession{}, config.YugabyteDBDriver, "resumed", "dirty"},
		{&crateDBSession{}, config.CrateDBDriver, "resumed", "dirty"},
		{&legacyClaimFixture{}, config.CassandraDriver, "dirty", "resumed"},
	} {
		var out bytes.Buffer
		p := &printer{w: &out, json: true}
		emitNativeResume(p, &session{native: tc.native, dialect: tc.driver})
		env := decode(t, out.String())
		var data map[string]bool
		if err := json.Unmarshal(env.Data, &data); err != nil {
			t.Fatal(err)
		}
		if _, ok := data[tc.want]; !ok {
			t.Fatalf("missing recovery result: %+v", data)
		}
		if _, ok := data[tc.absent]; ok {
			t.Fatalf("token receipt falsely certified overall claim state: %+v", data)
		}
	}
}

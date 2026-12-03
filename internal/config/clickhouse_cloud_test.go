// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"context"
	"crypto/tls"
	"errors"
	"strings"
	"testing"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
)

const validCloudURI = "clickhouse://operator:private-password@service.region.clickhouse.cloud:9440/warehouse?secure=true&gomigrate_service=12345678-1234-1234-1234-123456789abc&gomigrate_generation="

func TestClickHouseCloudVerifiedNativeProfile(t *testing.T) {
	db := Database{Driver: ClickHouseCloudDriver, DSN: validCloudURI + strings.Repeat("a", 64)}
	options, target, err := cloudOptions(db)
	if err != nil {
		t.Fatal(err)
	}
	if options.Protocol != chdriver.Native || len(options.Addr) != 1 || options.Addr[0] != target.Endpoint || options.TLS == nil || options.TLS.InsecureSkipVerify || options.TLS.ServerName != "service.region.clickhouse.cloud" || options.TLS.MinVersion != tls.VersionTLS12 || options.Auth.Database != "warehouse" || options.Auth.Username != "operator" || options.Auth.Password != "private-password" || len(options.Settings) != 0 {
		t.Fatal("unsafe managed transport")
	}
	if _, _, err = Resolve(db); !errors.Is(err, ErrClickHouseCloudConfig) {
		t.Fatal("generic SQL route accepted Cloud")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if pool, _, err := OpenClickHouseCloud(ctx, db); pool != nil || !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled connection did not stop locally")
	}
}

func TestClickHouseCloudURIOverridesUnusedCredentials(t *testing.T) {
	db := Database{Driver: ClickHouseCloudDriver, User: "${UNUSED_USER}", Password: "${UNUSED_PASSWORD}", Name: "${UNUSED_DATABASE}"}
	err := db.resolve(Overrides{DSN: validCloudURI + strings.Repeat("a", 64)}, true, func(name string) (string, bool) {
		if strings.HasPrefix(name, "UNUSED_") {
			t.Fatal("superseded credentials expanded")
		}
		return "", false
	}, ForConnection)
	if err != nil || db.Driver != ClickHouseCloudDriver || db.Name != "" || db.User != "" || db.Password != "" {
		t.Fatal("URI override lost explicit Cloud profile")
	}
	if _, err = ParseClickHouseCloudTarget(db); err != nil {
		t.Fatal(err)
	}
}

func TestClickHouseCloudMalformedSettingsAreRedacted(t *testing.T) {
	original := validCloudURI + strings.Repeat("a", 64)
	for _, uri := range []string{
		strings.ReplaceAll(original, "clickhouse://", "https://"),
		strings.ReplaceAll(original, "service.region.clickhouse.cloud", "127.0.0.1"),
		strings.ReplaceAll(original, "service.region.clickhouse.cloud", "service.region.clickhouse.cloud.attacker.invalid"),
		strings.ReplaceAll(original, "service.region.clickhouse.cloud", "first.clickhouse.cloud,second.clickhouse.cloud"),
		strings.ReplaceAll(original, "secure=true", "secure=false"), original + "&skip_verify=false", original + "&debug=true", original + "&gomigrate_service=secret", original + "&database=other", strings.ReplaceAll(original, "private-password@", "@"), original + "#private-fragment",
	} {
		t.Run("reject", func(t *testing.T) {
			db := Database{Driver: ClickHouseCloudDriver, DSN: uri}
			_, err := ParseClickHouseCloudTarget(db)
			if !errors.Is(err, ErrClickHouseCloudConfig) || strings.Contains(err.Error(), "private-password") || strings.Contains(err.Error(), "private-fragment") {
				t.Fatal("unsafe malformed configuration response")
			}
		})
	}
	for _, mutate := range []func(*Database){func(db *Database) { db.Cluster = "shared" }, func(db *Database) { db.SSLMode = "disable" }, func(db *Database) { db.User = "ambient" }, func(db *Database) { db.Params = map[string]string{"skip_verify": "true"} }, func(db *Database) { db.MaxOpenConns = -1 }} {
		db := Database{Driver: ClickHouseCloudDriver, DSN: original}
		mutate(&db)
		if _, err := ParseClickHouseCloudTarget(db); !errors.Is(err, ErrClickHouseCloudConfig) {
			t.Fatal("mixed configuration accepted")
		}
	}
}

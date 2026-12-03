// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package clickhousecloudtarget validates operator-supplied Cloud bindings
// without importing a SQL driver or opening a connection.
package clickhousecloudtarget

import (
	"errors"
	"net"
	"regexp"
	"strconv"
	"strings"
)

// Target identifies one managed service and its externally managed restore
// generation. ServiceID is an operator assertion, not a SQL attestation.
type Target struct {
	Endpoint          string `json:"endpoint"`
	ServiceID         string `json:"service_id"`
	Database          string `json:"database"`
	RestoreGeneration string `json:"restore_generation"`
}

var (
	uuid = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	name = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	host = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9.-]{0,249}[a-z0-9])?\.clickhouse\.cloud$`)
	gen  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Validate requires a canonical public managed native endpoint. Custom DNS,
// URI settings, alternate aliases and numeric/local routes are unsupported.
func Validate(t Target) error {
	h, p, err := net.SplitHostPort(t.Endpoint)
	n, numberErr := strconv.Atoi(p)
	if err != nil || numberErr != nil || n < 1 || n > 65535 || strconv.Itoa(n) != p || !host.MatchString(h) ||
		len(h) > 253 || strings.Contains(h, "..") || !uuid.MatchString(t.ServiceID) || t.ServiceID == "00000000-0000-0000-0000-000000000000" ||
		!name.MatchString(t.Database) || strings.EqualFold(t.Database, "system") || strings.EqualFold(t.Database, "information_schema") ||
		strings.HasPrefix(strings.ToLower(t.Database), "gomigrate_") || !gen.MatchString(t.RestoreGeneration) {
		return errors.New("invalid ClickHouse Cloud target binding")
	}
	for _, label := range strings.Split(h, ".") {
		if len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return errors.New("invalid ClickHouse Cloud target binding")
		}
	}
	for _, unsupported := range []string{"ttl", "projection", "constraint", "attach"} {
		if strings.EqualFold(t.Database, unsupported) {
			return errors.New("unsupported ClickHouse Cloud database identifier")
		}
	}
	return nil
}

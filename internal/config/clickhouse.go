// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"errors"
	"net/url"
	"strings"
)

// ClickHouseDatabase resolves the database selected by database.name, the URI
// path or its database query parameter. Every explicit choice must agree.
func ClickHouseDatabase(dsn, configured string) (string, error) {
	return clickHouseDatabase(dsn, configured, "")
}

const maskedComponent = "__gomigrate_unresolved_component__"

func (s setting) clickHouseLintDatabase(configured string, lookup lookupEnv) (string, error) {
	name, _ := ExpandEnv(configured, lookup)
	raw := s.raw
	if s.source == fromYAML {
		// Inspect literal path/query components without ever reading or
		// expanding credentials from URI userinfo.
		raw, _ = ExpandEnv(raw, func(string) (string, bool) { return maskedComponent, true })
	}
	if !strings.HasPrefix(strings.ToLower(raw), "clickhouse://") {
		return name, nil
	}
	authority := raw[len("clickhouse://"):]
	suffix := ""
	if i := strings.IndexAny(authority, "/?#"); i >= 0 {
		suffix = authority[i:]
	}
	return clickHouseDatabase("clickhouse://offline"+suffix, name, maskedComponent)
}

func clickHouseDatabase(dsn, name, mask string) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil || !strings.EqualFold(u.Scheme, "clickhouse") || u.Host == "" || u.Fragment != "" {
		return "", errors.New("invalid ClickHouse connection URI")
	}
	params, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(params["database"]) > 1 || (params.Has("database") && params.Get("database") == "") {
		return "", errors.New("invalid ClickHouse connection URI parameters")
	}
	for _, candidate := range []string{strings.TrimPrefix(u.Path, "/"), params.Get("database")} {
		if candidate == "" || (mask != "" && strings.Contains(candidate, mask)) {
			continue
		}
		if name != "" && name != candidate {
			return "", errors.New("conflicting ClickHouse database selections")
		}
		name = candidate
	}
	return name, nil
}

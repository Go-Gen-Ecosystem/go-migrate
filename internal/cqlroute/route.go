// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package cqlroute admits bounded canonical numeric CQL host routes.
package cqlroute

import (
	"errors"
	"net"
	"slices"
	"strconv"
	"strings"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
)

// MaxRoutes is the maximum independently addressable active roster.
const MaxRoutes = 64

// Route identifies one physical host and its numeric native endpoint.
type Route struct {
	ID, Address string
	Port        int
}

var errRoute = errors.New("invalid CQL host routes")

// Normalize returns an independent host-ID-ordered slice. It requires canonical
// nonzero UUIDs and IP literals, valid ports, unique hosts and unique endpoints.
// Callers translate failure to their product-specific topology sentinel.
func Normalize(routes []Route) ([]Route, error) {
	if len(routes) == 0 || len(routes) > MaxRoutes {
		return nil, errRoute
	}
	out := slices.Clone(routes)
	slices.SortFunc(out, func(a, b Route) int { return strings.Compare(a.ID, b.ID) })
	addresses := make(map[string]bool, len(out))
	for i, r := range out {
		id, err := gocql.ParseUUID(r.ID)
		ip := net.ParseIP(r.Address)
		address := net.JoinHostPort(r.Address, strconv.Itoa(r.Port))
		if err != nil || id == (gocql.UUID{}) || id.String() != r.ID || !UsableIP(ip) || ip.String() != r.Address || r.Port < 1 || r.Port > 65535 || i > 0 && out[i-1].ID == r.ID || addresses[address] {
			return nil, errRoute
		}
		addresses[address] = true
	}
	return out, nil
}

// UsableIP excludes unspecified, multicast and absent native addresses.
func UsableIP(ip net.IP) bool { return ip != nil && !ip.IsUnspecified() && !ip.IsMulticast() }

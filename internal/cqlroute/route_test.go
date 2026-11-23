// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cqlroute

import (
	"fmt"
	"strings"
	"testing"
)

func TestNormalizeCanonicalIndependentRoutes(t *testing.T) {
	routes := []Route{{"bbbbbbbb-1111-4111-8111-111111111111", "::1", 9142}, {"aaaaaaaa-1111-4111-8111-111111111111", "127.0.0.1", 9042}}
	got, err := Normalize(routes)
	if err != nil || got[0] != routes[1] || routes[0].Address != "::1" {
		t.Fatal("normalization changed input", err)
	}
	got[0].Address = "changed"
	if routes[1].Address != "127.0.0.1" {
		t.Fatal("retained route aliases input")
	}
	for _, change := range []func(*Route){
		func(r *Route) { r.ID = "00000000-0000-0000-0000-000000000000" },
		func(r *Route) { r.ID = strings.ToUpper(r.ID) },
		func(r *Route) { r.ID = "not-a-host-id" },
		func(r *Route) { r.Address = "0.0.0.0" }, func(r *Route) { r.Address = "::" },
		func(r *Route) { r.Address = "224.0.0.1" }, func(r *Route) { r.Address = "ff02::1" },
		func(r *Route) { r.Address = "host.invalid" }, func(r *Route) { r.Address = "::ffff:127.0.0.1" },
		func(r *Route) { r.Port = 0 }, func(r *Route) { r.Port = 65536 },
	} {
		bad := routes[1]
		change(&bad)
		if got, err := Normalize([]Route{bad}); err == nil || got != nil {
			t.Fatalf("invalid route accepted: %+v", bad)
		}
	}
	duplicate := routes[0]
	duplicate.Address = routes[1].Address
	duplicate.Port = routes[1].Port
	if _, err := Normalize([]Route{routes[1], duplicate}); err == nil {
		t.Fatal("duplicate endpoint accepted")
	}
	if _, err := Normalize([]Route{routes[1], routes[1]}); err == nil {
		t.Fatal("duplicate host accepted")
	}
}

func TestNormalizeRosterBound(t *testing.T) {
	if _, err := Normalize(nil); err == nil {
		t.Fatal("empty roster accepted")
	}
	routes := make([]Route, MaxRoutes+1)
	for i := range routes {
		routes[i] = Route{fmt.Sprintf("%08x-1111-4111-8111-111111111111", i+1), fmt.Sprintf("127.0.0.%d", i+1), 9042}
	}
	if _, err := Normalize(routes[:MaxRoutes]); err != nil {
		t.Fatal(err)
	}
	if _, err := Normalize(routes); err == nil {
		t.Fatal("oversized roster accepted")
	}
}

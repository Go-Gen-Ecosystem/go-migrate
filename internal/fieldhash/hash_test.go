// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package fieldhash

import "testing"

func TestApprovalV1Framing(t *testing.T) {
	// The v1 input bytes are 01 61 02 62 63 00 02 c3 a9.
	const want = "313d3114d97bbea9659bfe181ad1dfa3f42cc7d12bfea66014437b245de0b3ad"
	if got := Sum("a", "bc", "", "é"); got != want {
		t.Fatalf("approval digest changed: %s", got)
	}
	if Sum("ab", "c", "", "é") == want {
		t.Fatal("field boundaries were lost")
	}
}

// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package fieldhash fingerprints ordered, length-delimited fields.
package fieldhash

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
)

// Sum hashes the length in bytes and the contents of each field in order.
// Field boundaries are unambiguous even when the inputs contain binary data.
func Sum(fields ...string) string {
	h := sha256.New()
	var length [binary.MaxVarintLen64]byte
	for _, field := range fields {
		n := binary.PutUvarint(length[:], uint64(len(field)))
		_, _ = h.Write(length[:n])
		_, _ = io.WriteString(h, field)
	}
	return hex.EncodeToString(h.Sum(nil))
}

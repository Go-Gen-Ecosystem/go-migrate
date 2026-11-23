// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cqlrunner

import (
	"bytes"
	"encoding/json"
)

// Bounded elements are decoded before retention. A one-megabyte corrupt array
// of tiny objects must not allocate an arbitrarily larger slice of state rows.
type appliedRows []journalApplied
type ownedTables []journalTable

func (rows *appliedRows) UnmarshalJSON(data []byte) error {
	decoded, err := decodeJournalRows[journalApplied](data, 80, 512, func(row journalApplied) bool {
		return len(row.Version) > 0 && len(row.Version) <= 128 && numericVersion.MatchString(row.Version) && journalHash.MatchString(row.Checksum)
	})
	*rows = decoded
	return err
}

func (rows *ownedTables) UnmarshalJSON(data []byte) error {
	decoded, err := decodeJournalRows[journalTable](data, 40, 256, func(row journalTable) bool {
		return len(row.Name) > 0 && len(row.Name) <= 48 && isCanonicalJournalUUID(row.ID)
	})
	*rows = decoded
	return err
}

func decodeJournalRows[T any](data []byte, minBytes, maxBytes int, valid func(T) bool) ([]T, error) {
	if bytes.Equal(data, []byte("null")) {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	start, err := decoder.Token()
	if err != nil || start != json.Delim('[') {
		return nil, ErrControlState
	}
	out := make([]T, 0)
	var raw json.RawMessage
	for decoder.More() {
		if len(out) >= journalMaxEntries || decoder.Decode(&raw) != nil || len(raw) < minBytes || len(raw) > maxBytes {
			return nil, ErrControlState
		}
		var row T
		if json.Unmarshal(raw, &row) != nil || !valid(row) {
			return nil, ErrControlState
		}
		out = append(out, row)
	}
	if end, err := decoder.Token(); err != nil || end != json.Delim(']') {
		return nil, ErrControlState
	}
	return out, nil
}

func (claim *journalClaim) UnmarshalJSON(data []byte) error {
	// A maximum compiler input plus its bounded typed representation fits well
	// below this limit; reject corrupt oversized nested columns before decode.
	if len(data) > 192<<10 {
		return ErrControlState
	}
	type plainClaim journalClaim
	var decoded plainClaim
	if err := json.Unmarshal(data, &decoded); err != nil {
		return ErrControlState
	}
	*claim = journalClaim(decoded)
	return nil
}

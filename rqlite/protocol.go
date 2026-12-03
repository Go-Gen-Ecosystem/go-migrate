// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package rqlite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"unicode/utf8"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

type protocolResult struct {
	Columns      []string        `json:"columns"`
	Types        []string        `json:"types"`
	Values       json.RawMessage `json:"values"`
	Error        json.RawMessage `json:"error"`
	ErrorV2      json.RawMessage `json:"error_v2"`
	Rows         json.RawMessage `json:"rows"`
	RowsAffected json.RawMessage `json:"rows_affected"`
	LastInsertID json.RawMessage `json:"last_insert_id"`
}

// request sends one fixed internal batch. Once a write is handed to HTTP, a
// transport or protocol failure cannot certify rollback. There is no retry or
// read-after-error reconciliation that could erase this uncertainty.
func (c *Client) request(ctx context.Context, statements [][]any, write bool) ([]protocolResult, error) {
	if c == nil || c.http == nil || ctx == nil || c.queryURL == "" || write && c.executeURL == "" {
		return nil, migrate.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := json.Marshal(statements)
	if err != nil {
		return nil, errInspection
	}
	endpoint := c.queryURL
	if write {
		endpoint = c.executeURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return nil, inspectionError(ctx, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	uncertain := func(err error) error {
		redacted := inspectionError(ctx, err)
		if write {
			return errors.Join(migrate.ErrCommitOutcomeUnknown, redacted)
		}
		return redacted
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, uncertain(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK || res.ContentLength > maxInspectionBody {
		return nil, uncertain(errInspection)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxInspectionBody+1))
	if err != nil {
		return nil, uncertain(err)
	}
	if len(body) > maxInspectionBody || !utf8.Valid(body) || !uniqueJSON(body) {
		return nil, uncertain(errInspection)
	}
	var response struct {
		Results []json.RawMessage `json:"results"`
		Error   json.RawMessage   `json:"error"`
		ErrorV2 json.RawMessage   `json:"error_v2"`
	}
	if err := json.Unmarshal(body, &response); err != nil || response.Error != nil || response.ErrorV2 != nil {
		return nil, uncertain(errInspection)
	}
	if len(response.Results) == 0 || len(response.Results) > len(statements) {
		return nil, uncertain(errInspection)
	}
	results := make([]protocolResult, len(response.Results))
	failed := false
	for i, raw := range response.Results {
		if len(bytes.TrimSpace(raw)) == 0 || bytes.TrimSpace(raw)[0] != '{' || json.Unmarshal(raw, &results[i]) != nil {
			return nil, uncertain(errInspection)
		}
		row := results[i]
		if row.Error != nil || row.ErrorV2 != nil {
			if !sqlError(row.Error, row.ErrorV2) {
				return nil, uncertain(errInspection)
			}
			failed = true
		}
		if row.Rows != nil || !optionalInteger(row.RowsAffected) || !optionalInteger(row.LastInsertID) {
			return nil, uncertain(errInspection)
		}
	}
	// A well-formed SQL error in this transaction response establishes rollback
	// of the whole batch. Malformed evidence cannot establish either outcome.
	if failed {
		return nil, errInspection
	}
	if len(results) != len(statements) {
		return nil, uncertain(errInspection)
	}
	return results, nil
}

func optionalInteger(raw json.RawMessage) bool {
	if raw == nil {
		return true
	}
	var n int64
	return !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) && json.Unmarshal(raw, &n) == nil && n >= 0
}

func affectedOne(result protocolResult) bool {
	var n int64
	return result.RowsAffected != nil && json.Unmarshal(result.RowsAffected, &n) == nil && n == 1
}

func sqlError(legacy, current json.RawMessage) bool {
	if legacy != nil {
		var message string
		if json.Unmarshal(legacy, &message) != nil || len(bytes.TrimSpace([]byte(message))) == 0 {
			return false
		}
	}
	if current != nil {
		var detail struct {
			Message string `json:"message"`
			SQLite  *struct {
				Code         int64 `json:"code"`
				ExtendedCode int64 `json:"extended_code"`
			} `json:"sqlite"`
		}
		if json.Unmarshal(current, &detail) != nil || len(bytes.TrimSpace([]byte(detail.Message))) == 0 || detail.SQLite == nil || detail.SQLite.Code < 1 || detail.SQLite.ExtendedCode < 0 {
			return false
		}
	}
	return legacy != nil || current != nil
}

func queryValues(result protocolResult, columns, types []string) ([][]json.RawMessage, error) {
	if result.RowsAffected != nil || result.LastInsertID != nil || len(result.Columns) != len(columns) || len(result.Types) != len(types) {
		return nil, errInspection
	}
	for i := range columns {
		if result.Columns[i] != columns[i] || result.Types[i] != types[i] {
			return nil, errInspection
		}
	}
	if result.Values == nil {
		return nil, nil
	}
	var values [][]json.RawMessage
	if err := json.Unmarshal(result.Values, &values); err != nil || bytes.Equal(bytes.TrimSpace(result.Values), []byte("null")) {
		return nil, errInspection
	}
	for _, row := range values {
		if len(row) != len(columns) {
			return nil, errInspection
		}
	}
	return values, nil
}

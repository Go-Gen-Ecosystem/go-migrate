// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package rqlite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/nativecatalog"
)

const maxInspectionBody = 128 << 10

const inspectTableQuery = "SELECT type, sql FROM main.sqlite_schema WHERE name = ? COLLATE NOCASE AND type IN ('table', 'view')"

var errInspection = errors.New("rqlite schema inspection failed or returned unverified metadata")

// TableObservation is observed main-schema metadata, not an ownership or
// rollback decision. Kind is "table" or "view"; SQLite virtual tables also have
// kind "table". SQL is opaque server-reported definition text. A zero value
// means this single strong query found no table or view with the requested name.
type TableObservation struct {
	Exists bool
	Kind   string
	SQL    string
}

// Client offers only fixed read-only schema queries; callers cannot submit SQL.
// Its strong reads do not establish a persistent target or object identity.
type Client struct {
	queryURL string
	http     *http.Client
}

// NewClient accepts an HTTPS authority, or HTTP on a numeric loopback address.
// An optional root slash is allowed; credentials, query strings, fragments and
// path prefixes are rejected. The supplied HTTP client is copied, retaining its
// transport and positive timeout; otherwise a ten-second timeout applies.
// Redirects are always refused, regardless of the supplied CheckRedirect.
// Custom transports remain caller-owned and must preserve the endpoint and TLS
// verification. The caller owns any idle transport connections and cookies.
func NewClient(endpoint string, client *http.Client) (*Client, error) {
	u, err := url.Parse(endpoint)
	if err != nil || strings.TrimSpace(endpoint) != endpoint || strings.Contains(endpoint, "#") || u == nil || u.Opaque != "" || u.User != nil || u.Hostname() == "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" || u.RawPath != "" || u.Path != "" && u.Path != "/" || strings.HasSuffix(u.Host, ":") {
		return nil, invalidEndpoint()
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme != "https" && (u.Scheme != "http" || !net.ParseIP(u.Hostname()).IsLoopback()) {
		return nil, invalidEndpoint()
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return nil, invalidEndpoint()
		}
	}
	var transport http.Client
	if client != nil {
		transport = *client
	}
	if transport.Timeout <= 0 {
		transport.Timeout = 10 * time.Second
	}
	transport.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	queryURL := (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: "/db/query", RawQuery: "level=strong"}).String()
	return &Client{queryURL: queryURL, http: &transport}, nil
}

func invalidEndpoint() error {
	return fmt.Errorf("rqlite requires an HTTPS authority or numeric-loopback HTTP authority without credentials, query, fragment or path prefix: %w", migrate.ErrInvalidArgument)
}

// InspectTable performs one strong read with a bound, case-insensitive ASCII
// name. Names have the catalog's bounded identifier shape, without SQL quote
// delimiters; protected catalog names may be inspected. Response and definition
// sizes are bounded, and malformed evidence never becomes an absent result.
func (c *Client) InspectTable(ctx context.Context, name string) (TableObservation, error) {
	if c == nil || c.http == nil || c.queryURL == "" || ctx == nil || !validIdentifier(asciiFold(name)) {
		return TableObservation{}, migrate.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return TableObservation{}, err
	}
	data, err := json.Marshal([][]string{{inspectTableQuery, name}})
	if err != nil {
		return TableObservation{}, errInspection
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.queryURL, bytes.NewReader(data))
	if err != nil {
		return TableObservation{}, inspectionError(ctx, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return TableObservation{}, inspectionError(ctx, err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK || res.ContentLength > maxInspectionBody {
		return TableObservation{}, errInspection
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxInspectionBody+1))
	if err != nil {
		return TableObservation{}, inspectionError(ctx, err)
	}
	if len(body) > maxInspectionBody || !utf8.Valid(body) || !uniqueJSON(body) {
		return TableObservation{}, errInspection
	}
	var response struct {
		Results []struct {
			Columns      []string        `json:"columns"`
			Types        []string        `json:"types"`
			Values       json.RawMessage `json:"values"`
			Error        json.RawMessage `json:"error"`
			ErrorV2      json.RawMessage `json:"error_v2"`
			Rows         json.RawMessage `json:"rows"`
			RowsAffected json.RawMessage `json:"rows_affected"`
			LastInsertID json.RawMessage `json:"last_insert_id"`
		} `json:"results"`
		Error   json.RawMessage `json:"error"`
		ErrorV2 json.RawMessage `json:"error_v2"`
	}
	if err := json.Unmarshal(body, &response); err != nil || len(response.Results) != 1 || response.Error != nil || response.ErrorV2 != nil {
		return TableObservation{}, errInspection
	}
	row := response.Results[0]
	if row.Error != nil || row.ErrorV2 != nil || row.Rows != nil || row.RowsAffected != nil || row.LastInsertID != nil || len(row.Columns) != 2 || row.Columns[0] != "type" || row.Columns[1] != "sql" || len(row.Types) != 2 || row.Types[0] != "text" || row.Types[1] != "text" {
		return TableObservation{}, errInspection
	}
	if row.Values == nil {
		return TableObservation{}, nil
	}
	var values [][]json.RawMessage
	if err := json.Unmarshal(row.Values, &values); err != nil || bytes.Equal(bytes.TrimSpace(row.Values), []byte("null")) || len(values) > 1 {
		return TableObservation{}, errInspection
	}
	if len(values) == 0 {
		return TableObservation{}, nil
	}
	if len(values[0]) != 2 {
		return TableObservation{}, errInspection
	}
	var kind, definition string
	if err := json.Unmarshal(values[0][0], &kind); err != nil || kind != "table" && kind != "view" {
		return TableObservation{}, errInspection
	}
	if err := json.Unmarshal(values[0][1], &definition); err != nil || strings.TrimSpace(definition) == "" || len(definition) > nativecatalog.MaxFileBytes || strings.IndexByte(definition, 0) >= 0 || !utf8.ValidString(definition) {
		return TableObservation{}, errInspection
	}
	return TableObservation{Exists: true, Kind: kind, SQL: definition}, nil
}

// Transport errors can include credentials, response bodies or endpoint details.
// Preserve only the cancellation/deadline identities useful to callers.
func inspectionError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return errors.Join(errInspection, ctx.Err())
	}
	if errors.Is(err, context.Canceled) {
		return errors.Join(errInspection, context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.Join(errInspection, context.DeadlineExceeded)
	}
	return errInspection
}

// Duplicate fields and trailing documents make evidence ambiguous even when a
// JSON decoder would silently accept the last field. Unknown additive metadata
// is allowed, but its JSON must still be well formed and bounded in depth.
func uniqueJSON(data []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value func(int) bool
	value = func(depth int) bool {
		if depth > 16 {
			return false
		}
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		delim, container := token.(json.Delim)
		if !container {
			return true
		}
		switch delim {
		case '{':
			seen := make(map[string]bool)
			for decoder.More() {
				key, err := decoder.Token()
				name, ok := key.(string)
				if err != nil || !ok {
					return false
				}
				// encoding/json also accepts Unicode case equivalents of its ASCII
				// field tags, including the long s in "results".
				name = strings.ToUpper(name)
				if seen[name] {
					return false
				}
				seen[name] = true
				if !value(depth + 1) {
					return false
				}
			}
			end, err := decoder.Token()
			return err == nil && end == json.Delim('}')
		case '[':
			for decoder.More() {
				if !value(depth + 1) {
					return false
				}
			}
			end, err := decoder.Token()
			return err == nil && end == json.Delim(']')
		default:
			return false
		}
	}
	if !value(0) {
		return false
	}
	_, err := decoder.Token()
	return err == io.EOF
}

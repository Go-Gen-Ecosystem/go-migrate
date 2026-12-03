// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package rqlite_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/go-gen-ecosystem/go-migrate/rqlite"
)

type readTransport func(*http.Request) (*http.Response, error)

func (f readTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func reply(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func TestInspectTableStrongRead(t *testing.T) {
	const prefix = `{"results":[{"columns":["type","sql"],"types":["text","text"]`
	for _, tc := range []struct {
		name string
		rows string
		want rqlite.TableObservation
	}{
		{name: "absent"},
		{name: "table", rows: `,"values":[["table","CREATE TABLE FoO (id INTEGER)"]]`, want: rqlite.TableObservation{Exists: true, Kind: "table", SQL: "CREATE TABLE FoO (id INTEGER)"}},
		{name: "view", rows: `,"values":[["view","CREATE VIEW foo AS SELECT 1"]]`, want: rqlite.TableObservation{Exists: true, Kind: "view", SQL: "CREATE VIEW foo AS SELECT 1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			h := &http.Client{Transport: readTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Method != http.MethodPost || r.URL.Path != "/db/query" || r.URL.RawQuery != "level=strong" || r.Header.Get("Content-Type") != "application/json" {
					t.Errorf("unexpected request: %s %s (%s)", r.Method, r.URL, r.Header.Get("Content-Type"))
				}
				var stmts [][]string
				if err := json.NewDecoder(r.Body).Decode(&stmts); err != nil {
					return nil, err
				}
				if len(stmts) != 1 || len(stmts[0]) != 2 || !strings.EqualFold(stmts[0][1], "FoO") {
					t.Fatalf("expected one parameterized statement, got %v", stmts)
				}
				q := strings.ToLower(stmts[0][0])
				if !strings.Contains(q, "main.sqlite_schema") || !strings.Contains(q, "collate nocase") || strings.Contains(q, "foo") {
					t.Errorf("unexpected catalog query %q", q)
				}
				return reply(http.StatusOK, prefix+tc.rows+`}]} `), nil
			})}
			c, err := rqlite.NewClient("https://node.example/", h)
			if err != nil {
				t.Fatal(err)
			}
			got, err := c.InspectTable(t.Context(), "FoO")
			if err != nil || got != tc.want || calls != 1 {
				t.Fatalf("InspectTable() = %+v, %v; requests = %d", got, err, calls)
			}
		})
	}
}

func TestInspectTableInconclusive(t *testing.T) {
	const meta = `"columns":["type","sql"],"types":["text","text"]`
	for name, body := range map[string]string{
		"no results": `{}`, "missing columns": `{"results":[{}]}`,
		"root error":         `{"error":"sensitive-detail","results":[{` + meta + `}]}`,
		"SQL error":          `{"results":[{"error":"sensitive-detail"}]}`,
		"ambiguous values":   `{"results":[{` + meta + `,"values":[["table","DDL"]],"VALUES":[]}]}`,
		"Unicode alias":      `{"results":[{` + meta + `,"values":[["table","DDL"]],"valueſ":[]}]}`,
		"null values":        `{"results":[{` + meta + `,"values":null}]}`,
		"unexpected columns": `{"results":[{"columns":["sql","type"],"types":["text","text"]}]}`,
		"associative rows":   `{"results":[{` + meta + `,"rows":[{"type":"table","sql":"sensitive-detail"}]}]}`,
		"duplicate rows":     `{"results":[{` + meta + `,"values":[["table","DDL"],["table","DDL"]]}]}`,
		"unknown kind":       `{"results":[{` + meta + `,"values":[["index","DDL"]]}]}`,
		"null definition":    `{"results":[{` + meta + `,"values":[["table",null]]}]}`,
		"extra document":     `{"results":[{` + meta + `}]}{}`,
		"oversize":           `{"results":[{` + meta + `}],"padding":"` + strings.Repeat("x", 256<<10) + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			c, err := rqlite.NewClient("https://node.example", &http.Client{Transport: readTransport(func(*http.Request) (*http.Response, error) {
				return reply(http.StatusOK, body), nil
			})})
			if err != nil {
				t.Fatal(err)
			}
			got, err := c.InspectTable(t.Context(), "foo")
			if err == nil || got != (rqlite.TableObservation{}) || strings.Contains(err.Error(), "sensitive-detail") {
				t.Fatalf("expected inconclusive redacted error, got %+v, %v", got, err)
			}
		})
	}
}

func TestInspectionEndpointAndRedirect(t *testing.T) {
	for _, endpoint := range []string{"", "node.example", "http://node.example", "https://user:secret@node.example", "https://node.example/path", "https://node.example?token=secret", "https://node.example/#secret"} {
		if _, err := rqlite.NewClient(endpoint, nil); err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("expected redacted endpoint error")
		}
	}
	for _, endpoint := range []string{"http://127.0.0.1:4001", "http://[::1]:4001", "https://node.example"} {
		if _, err := rqlite.NewClient(endpoint, nil); err != nil {
			t.Errorf("valid endpoint %q: %v", endpoint, err)
		}
	}
	calls := 0
	h := &http.Client{Transport: readTransport(func(*http.Request) (*http.Response, error) {
		calls++
		if calls > 1 {
			return nil, errors.New("redirect reached")
		}
		resp := reply(http.StatusTemporaryRedirect, "sensitive-detail")
		resp.Header.Set("Location", "https://other.example/?token=secret")
		return resp, nil
	})}
	c, err := rqlite.NewClient("https://node.example", h)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.InspectTable(t.Context(), "foo"); err == nil || calls != 1 || h.CheckRedirect != nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("expected one redacted redirect refusal; calls = %d, err = %v", calls, err)
	}
}

func TestInspectionPreservesCancellation(t *testing.T) {
	c, err := rqlite.NewClient("https://node.example", &http.Client{Transport: readTransport(func(r *http.Request) (*http.Response, error) {
		return nil, r.Context().Err()
	})})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.InspectTable(ctx, "foo"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package spanner_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	native "github.com/go-gen-ecosystem/go-migrate/spanner"
	"google.golang.org/api/option"
	api "google.golang.org/api/spanner/v1"
)

const (
	operationDatabase = "projects/fixture-project/instances/fixture-instance/databases/fixture_db"
	operationID       = "fixture_ddl"
	metadataType      = "type.googleapis.com/google.spanner.admin.database.v1.UpdateDatabaseDdlMetadata"
	emptyType         = "type.googleapis.com/google.protobuf.Empty"
)

var operationStatements = []string{"CREATE TABLE Fixture (ID INT64) PRIMARY KEY (ID)", "CREATE INDEX FixtureID ON Fixture (ID)"}

type operationTransport func(*http.Request) (*http.Response, error)

func (f operationTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func operationService(t *testing.T, transport operationTransport) *api.Service {
	t.Helper()
	service, err := api.NewService(t.Context(), option.WithHTTPClient(&http.Client{Transport: transport}), option.WithEndpoint("https://fixture.invalid/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func operationJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func operationFixture() map[string]any {
	return map[string]any{
		"name": operationDatabase + "/operations/" + operationID,
		"metadata": map[string]any{
			"@type": metadataType, "database": operationDatabase,
			"statements":       append([]string(nil), operationStatements...),
			"commitTimestamps": []string{"2026-11-23T10:01:02.123456789Z", "2026-11-23T12:01:03+02:00"},
		},
		"done": true, "response": map[string]any{"@type": emptyType},
	}
}

func operationReply(t *testing.T, status int, raw []byte, calls *int) operationTransport {
	t.Helper()
	return func(r *http.Request) (*http.Response, error) {
		(*calls)++
		if r.Method != http.MethodGet || r.URL.Host != "fixture.invalid" || r.URL.Path != "/v1/"+operationDatabase+"/operations/"+operationID || r.Body != nil || r.Header.Get("Authorization") != "" {
			t.Fatalf("operation inspection escaped its exact read-only resource: method=%s path=%s", r.Method, r.URL.Path)
		}
		for key := range r.URL.Query() {
			if key != "alt" && key != "prettyPrint" {
				t.Fatalf("unexpected operation query field %q", key)
			}
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(string(raw))), Request: r}, nil
	}
}

func TestInspectDDLReadsExactOperationOutcome(t *testing.T) {
	for _, tc := range []struct {
		name  string
		done  bool
		count int
		code  int64
		state native.DDLState
	}{
		{"pending", false, 0, 0, native.Pending},
		{"pending committed prefix", false, 1, 0, native.Pending},
		{"pending all commits is not completion", false, 2, 0, native.Pending},
		{"failed before first commit", true, 0, 3, native.Failed},
		{"failed after committed prefix", true, 1, 9, native.Failed},
		{"complete", true, 2, 0, native.Complete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := operationFixture()
			fixture["done"] = tc.done
			fixture["metadata"].(map[string]any)["commitTimestamps"] = fixture["metadata"].(map[string]any)["commitTimestamps"].([]string)[:tc.count]
			if !tc.done || tc.code != 0 {
				delete(fixture, "response")
			}
			if tc.code != 0 {
				fixture["error"] = map[string]any{"code": tc.code, "message": "secret-token; authored SQL must not be exposed", "details": []any{map[string]any{"private": "secret-token"}}}
			}
			calls := 0
			service := operationService(t, operationReply(t, 200, operationJSON(t, fixture), &calls))
			report, err := native.InspectDDL(t.Context(), service, operationDatabase, operationID, operationStatements)
			if err != nil || report.State != tc.state || len(report.CommitTimes) != tc.count || report.ErrorCode != tc.code || calls != 1 {
				t.Fatalf("report=%+v error=%v GETs=%d", report, err, calls)
			}
			if strings.Contains(string(operationJSON(t, report)), "secret-token") {
				t.Fatal("server diagnostic escaped the report")
			}
			for i, stamp := range report.CommitTimes {
				want, parseErr := time.Parse(time.RFC3339Nano, fixture["metadata"].(map[string]any)["commitTimestamps"].([]string)[i])
				if parseErr != nil || !stamp.Equal(want) || stamp.Location() != time.UTC {
					t.Fatal("ordered timestamp or UTC normalization lost")
				}
			}
		})
	}
}

func TestInspectDDLRejectsUnverifiedEvidence(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(map[string]any, map[string]any)
	}{
		{"wrong operation", func(op, _ map[string]any) { op["name"] = operationDatabase + "/operations/other" }},
		{"missing name", func(op, _ map[string]any) { delete(op, "name") }},
		{"missing metadata", func(op, _ map[string]any) { delete(op, "metadata") }},
		{"metadata wrong type", func(_, m map[string]any) { m["@type"] = emptyType }},
		{"metadata missing type", func(_, m map[string]any) { delete(m, "@type") }},
		{"different database", func(_, m map[string]any) { m["database"] = operationDatabase + "_other" }},
		{"reordered statements", func(_, m map[string]any) { m["statements"] = []string{operationStatements[1], operationStatements[0]} }},
		{"statement byte mismatch", func(_, m map[string]any) {
			m["statements"] = []string{operationStatements[0] + " ", operationStatements[1]}
		}},
		{"missing statement", func(_, m map[string]any) { m["statements"] = operationStatements[:1] }},
		{"extra statement", func(_, m map[string]any) {
			m["statements"] = append(append([]string(nil), operationStatements...), "DROP TABLE Fixture")
		}},
		{"timestamp wrong type", func(_, m map[string]any) { m["commitTimestamps"] = []int{1, 2} }},
		{"timestamp malformed", func(_, m map[string]any) { m["commitTimestamps"] = []string{"not-a-timestamp"} }},
		{"timestamp year zero", func(_, m map[string]any) { m["commitTimestamps"] = []string{"0000-01-01T00:00:00Z"} }},
		{"timestamp excess fractional precision", func(_, m map[string]any) { m["commitTimestamps"] = []string{"2026-01-01T00:00:00.1234567891Z"} }},
		{"timestamp comma fraction", func(_, m map[string]any) { m["commitTimestamps"] = []string{"2026-01-01T00:00:00,123Z"} }},
		{"timestamp invalid zone minute", func(_, m map[string]any) { m["commitTimestamps"] = []string{"2026-01-01T00:00:00+00:60"} }},
		{"timestamp invalid zone hour", func(_, m map[string]any) { m["commitTimestamps"] = []string{"2026-01-01T00:00:00+24:00"} }},
		{"timestamp UTC year underflow", func(_, m map[string]any) { m["commitTimestamps"] = []string{"0001-01-01T00:00:00+01:00"} }},
		{"too many commits", func(_, m map[string]any) {
			m["commitTimestamps"] = []string{"2026-01-01T00:00:00Z", "2026-01-01T00:00:00Z", "2026-01-01T00:00:00Z"}
		}},
		{"success missing commit", func(_, m map[string]any) { m["commitTimestamps"] = []string{"2026-01-01T00:00:00Z"} }},
		{"success without response", func(op, _ map[string]any) { delete(op, "response") }},
		{"success wrong response", func(op, _ map[string]any) { op["response"] = map[string]any{"@type": metadataType} }},
		{"error and response", func(op, _ map[string]any) { op["error"] = map[string]any{"code": 9} }},
		{"invalid error code", func(op, _ map[string]any) { delete(op, "response"); op["error"] = map[string]any{"code": 17} }},
		{"zero error code", func(op, _ map[string]any) { delete(op, "response"); op["error"] = map[string]any{"code": 0} }},
		{"unfinished error", func(op, _ map[string]any) {
			op["done"] = false
			delete(op, "response")
			op["error"] = map[string]any{"code": 9}
		}},
		{"unfinished response", func(op, _ map[string]any) { op["done"] = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := operationFixture()
			tc.edit(fixture, fixture["metadata"].(map[string]any))
			calls := 0
			service := operationService(t, operationReply(t, 200, operationJSON(t, fixture), &calls))
			report, err := native.InspectDDL(t.Context(), service, operationDatabase, operationID, operationStatements)
			if !errors.Is(err, native.ErrOperationUnverified) || report.State != native.Unknown || len(report.CommitTimes) != 0 || report.ErrorCode != 0 || calls != 1 {
				t.Fatalf("unverified report=%+v error=%v GETs=%d", report, err, calls)
			}
		})
	}
}

func TestInspectDDLReadFailureIsRedactedAndNeverReplayed(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusForbidden, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			calls := 0
			service := operationService(t, operationReply(t, status, []byte(`{"error":{"code":404,"message":"Bearer private-credential; confidential DDL"}}`), &calls))
			report, err := native.InspectDDL(t.Context(), service, operationDatabase, operationID, operationStatements)
			if !errors.Is(err, native.ErrOperationUnverified) || report.State != native.Unknown || calls != 1 || strings.Contains(err.Error(), "private-credential") || strings.Contains(err.Error(), "confidential") {
				t.Fatalf("unsafe failed read: report=%+v error=%v GETs=%d", report, err, calls)
			}
		})
	}
}

func TestInspectDDLReportsHaveIndependentValues(t *testing.T) {
	calls := 0
	service := operationService(t, operationReply(t, 200, operationJSON(t, operationFixture()), &calls))
	statements := append([]string(nil), operationStatements...)
	first, err := native.InspectDDL(t.Context(), service, operationDatabase, operationID, statements)
	if err != nil {
		t.Fatal(err)
	}
	want := first.CommitTimes[0]
	first.CommitTimes[0] = time.Time{}
	first.State = native.Failed
	second, err := native.InspectDDL(t.Context(), service, operationDatabase, operationID, statements)
	if err != nil || second.State != native.Complete || second.CommitTimes[0] != want || !reflect.DeepEqual(statements, operationStatements) || calls != 2 {
		t.Fatal("report or caller statements retained mutable shared state")
	}
}

func TestInspectDDLMalformedWireAndTransportErrorsStayUnknown(t *testing.T) {
	for _, raw := range []string{"{", "null", `{"metadata":false}`, `{"name":17}`} {
		t.Run(raw, func(t *testing.T) {
			calls := 0
			service := operationService(t, operationReply(t, 200, []byte(raw), &calls))
			report, err := native.InspectDDL(t.Context(), service, operationDatabase, operationID, operationStatements)
			if !errors.Is(err, native.ErrOperationUnverified) || report.State != native.Unknown || calls != 1 {
				t.Fatal("malformed wire response became authoritative")
			}
		})
	}
	service := operationService(t, func(*http.Request) (*http.Response, error) {
		return nil, errors.New("private-credential in transport diagnostic")
	})
	report, err := native.InspectDDL(t.Context(), service, operationDatabase, operationID, operationStatements)
	if !errors.Is(err, native.ErrOperationUnverified) || report.State != native.Unknown || strings.Contains(err.Error(), "private-credential") {
		t.Fatal("raw transport failure escaped inspection")
	}
}

func TestInspectDDLCancellationIsPreserved(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	service := operationService(t, func(r *http.Request) (*http.Response, error) {
		calls++
		cancel()
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	report, err := native.InspectDDL(ctx, service, operationDatabase, operationID, operationStatements)
	if report.State != native.Unknown || !errors.Is(err, context.Canceled) || !errors.Is(err, native.ErrOperationUnverified) || calls != 1 {
		t.Fatalf("cancellation report=%+v error=%v GETs=%d", report, err, calls)
	}
}

func TestInspectDDLTransportDeadlineIsPreservedWithoutDiagnostic(t *testing.T) {
	service := operationService(t, func(*http.Request) (*http.Response, error) {
		return nil, errors.Join(context.DeadlineExceeded, errors.New("untrusted-dsn-with-private-credential"))
	})
	report, err := native.InspectDDL(t.Context(), service, operationDatabase, operationID, operationStatements)
	if t.Context().Err() != nil || report.State != native.Unknown || !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, native.ErrOperationUnverified) || strings.Contains(err.Error(), "untrusted-dsn") || strings.Contains(err.Error(), "private-credential") {
		t.Fatalf("transport deadline lost or diagnostic leaked: report=%+v error=%v", report, err)
	}
}

func TestInspectDDLInvalidArgumentsNeverRead(t *testing.T) {
	service := operationService(t, func(*http.Request) (*http.Response, error) {
		t.Fatal("invalid inspection reached transport")
		return nil, errors.New("unexpected transport call")
	})
	for _, tc := range []struct {
		name, database, id string
		statements         []string
	}{
		{"missing database", "", operationID, operationStatements},
		{"foreign operation path", operationDatabase, "../other", operationStatements},
		{"full operation instead of ID", operationDatabase, operationDatabase + "/operations/" + operationID, operationStatements},
		{"missing statements", operationDatabase, operationID, nil},
		{"empty statement", operationDatabase, operationID, []string{" "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report, err := native.InspectDDL(t.Context(), service, tc.database, tc.id, tc.statements)
			if report.State != native.Unknown || !errors.Is(err, migrate.ErrInvalidArgument) {
				t.Fatalf("invalid args report=%+v error=%v", report, err)
			}
		})
	}
	for _, service := range []*api.Service{nil, {}} {
		if _, err := native.InspectDDL(t.Context(), service, operationDatabase, operationID, operationStatements); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatal("invalid generated service accepted")
		}
	}
	if _, err := native.InspectDDL(nil, service, operationDatabase, operationID, operationStatements); !errors.Is(err, migrate.ErrInvalidArgument) { //nolint:staticcheck // Exercise the documented nil-context rejection.
		t.Fatal("nil context accepted")
	}
}

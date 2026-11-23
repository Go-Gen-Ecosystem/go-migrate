// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
	api "google.golang.org/api/spanner/v1"
)

const spannerTestResource = "projects/fixture-project/instances/fixture-instance/databases/fixture_db"
const spannerTestDSN = "spanner://" + spannerTestResource

type spannerTestTransport func(*http.Request) (*http.Response, error)

func (f spannerTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSpannerCanonicalConfiguration(t *testing.T) {
	for _, driver := range []string{"", SpannerDriver, "SPANNER"} {
		database, endpoint, err := spannerConnection(Database{Driver: driver, DSN: spannerTestDSN})
		if err != nil || database != spannerTestResource || endpoint != spannerManagedEndpoint {
			t.Fatalf("canonical resource resolution failed: %v", err)
		}
	}
	for _, dsn := range []string{
		spannerTestResource, "SPANNER://" + spannerTestResource,
		"spanner://private-user:private-password@" + spannerTestResource,
		spannerTestDSN + "?endpoint=http://169.254.169.254", spannerTestDSN + "?", spannerTestDSN + "#private-fragment",
		spannerTestDSN + "/", strings.Replace(spannerTestDSN, "/instances/", "%2Finstances/", 1),
		"spanner://projects/fixture-project/instances/fixture-instance/databases/../other",
		"spanner://projects:443/fixture-project/instances/fixture-instance/databases/fixture_db",
	} {
		if _, _, err := spannerConnection(Database{Driver: SpannerDriver, DSN: dsn}); !errors.Is(err, ErrSpannerConfig) || strings.Contains(err.Error(), "private-") {
			t.Fatalf("invalid URI accepted or exposed: %v", err)
		}
	}
	for _, db := range []Database{
		{Driver: "postgres"}, {Host: "private-host"}, {Port: 1234}, {Name: "other"}, {User: "private-user"}, {Password: "private-password"},
		{SSLMode: "disable"}, {Params: map[string]string{"endpoint": "private"}}, {MaxOpenConns: 1}, {MaxOpenConns: -1}, {ConnectTimeout: -1}, {Cluster: "other"},
	} {
		db.DSN = spannerTestDSN
		if _, _, err := spannerConnection(db); !errors.Is(err, ErrSpannerConfig) || strings.Contains(err.Error(), "private-") {
			t.Fatal("SQL pool, credential, selector or mismatched-driver settings accepted")
		}
	}
	if inferDriver(spannerTestDSN) != SpannerDriver || inferDriver("SPANNER://"+spannerTestResource) != SpannerDriver {
		t.Fatal("native scheme inference failed")
	}
	if _, _, err := Resolve(Database{Driver: SpannerDriver, DSN: spannerTestDSN}); !errors.Is(err, ErrSpannerConfig) {
		t.Fatal("Spanner escaped into database/sql")
	}
}

func TestSpannerEmulatorEndpointNeverFallsBack(t *testing.T) {
	for _, endpoint := range []string{"", "localhost:19020", "http://localhost:19020", "http://192.0.2.1:19020", "https://127.0.0.1:19020", "http://127.0.0.1", "http://127.0.0.1:0", "http://127.0.0.1:019020", "http://127.0.0.1:19020/v1", "http://127.0.0.1:19020?key=private", "http://private:secret@127.0.0.1:19020"} {
		db := Database{Driver: SpannerDriver, DSN: spannerTestDSN, spannerEndpoint: endpoint, spannerEndpointSet: true}
		if service, _, closeTransport, err := OpenSpanner(t.Context(), db); !errors.Is(err, ErrSpannerConfig) || service != nil || closeTransport != nil {
			t.Fatal("invalid emulator configuration fell back or opened a client")
		}
	}
	for _, endpoint := range []string{"http://127.0.0.1:19020", "http://[::1]:19020/"} {
		if _, err := spannerEmulatorEndpoint(endpoint); err != nil {
			t.Fatal("numeric loopback REST endpoint rejected")
		}
	}
	db := Database{Driver: SpannerDriver, DSN: spannerTestDSN}
	if err := db.resolve(Overrides{}, true, func(key string) (string, bool) {
		if key == "SPANNER_EMULATOR_HOST" {
			return "127.0.0.1:19010", true
		}
		return "", false
	}, ForConnection); !errors.Is(err, ErrSpannerConfig) {
		t.Fatal("gRPC emulator variable silently selected managed ADC")
	}
	db = Database{Driver: SpannerDriver, DSN: spannerTestDSN}
	if err := db.resolve(Overrides{}, true, func(key string) (string, bool) {
		switch key {
		case "SPANNER_EMULATOR_HOST":
			return "127.0.0.1:19010", true
		case EnvSpannerEmulatorRESTEndpoint:
			return "http://127.0.0.1:19020", true
		default:
			return "", false
		}
	}, ForConnection); err != nil || !db.spannerEndpointSet || db.spannerEndpoint != "http://127.0.0.1:19020" {
		t.Fatal("explicit pinned REST endpoint did not override unrelated gRPC tooling environment")
	}
}

func TestSpannerResolutionCapturesOnlyRequiredEnvironment(t *testing.T) {
	for _, use := range []Use{ForLint, ForCreate} {
		db := Database{DSN: "spanner://projects/${UNUSED_PROJECT}/instances/${UNUSED_INSTANCE}/databases/${UNUSED_DATABASE}", Password: "${UNUSED_PASSWORD}"}
		err := db.resolve(Overrides{}, true, func(key string) (string, bool) {
			if strings.HasPrefix(key, "UNUSED_") || key == EnvSpannerEmulatorRESTEndpoint || key == "SPANNER_EMULATOR_HOST" {
				t.Fatalf("offline lookup of connection setting %s", key)
			}
			return "", false
		}, use)
		if err != nil || !reflect.DeepEqual(db, Database{Driver: SpannerDriver}) {
			t.Fatalf("offline config changed or expanded credentials: %v", err)
		}
	}
	db := Database{DSN: spannerTestDSN}
	err := db.resolve(Overrides{}, true, func(key string) (string, bool) {
		if key == EnvSpannerEmulatorRESTEndpoint {
			return "http://127.0.0.1:19020", true
		}
		return "", false
	}, ForDatabase)
	if err != nil || !db.spannerEndpointSet || db.spannerEndpoint != "http://127.0.0.1:19020" || db.Driver != SpannerDriver {
		t.Fatal("connection did not retain injected emulator selection")
	}
	for _, driver := range []string{"postgres", "scylladb"} {
		db := Database{Driver: driver, DSN: spannerTestDSN}
		if err := db.resolve(Overrides{}, true, func(string) (string, bool) { return "", false }, ForConnection); !errors.Is(err, ErrSpannerConfig) {
			t.Fatal("explicit driver mismatch accepted")
		}
	}
}

func TestOpenSpannerEmulatorUsesNoADCProxyOrSharedTransport(t *testing.T) {
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(t.TempDir(), "must-not-read-private-adc.json"))
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	closed := make(chan struct{}, 1)
	var calls atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/v1/"+spannerTestResource || r.Header.Get("Authorization") != "" || r.Header.Get("Proxy-Authorization") != "" || r.URL.Query().Has("key") {
			t.Error("emulator request escaped read-only no-auth profile")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"name":"`+spannerTestResource+`","state":"READY","databaseDialect":"GOOGLE_STANDARD_SQL"}`)
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			select {
			case closed <- struct{}{}:
			default:
			}
		}
	}
	server.Start()
	t.Cleanup(server.Close)
	db := Database{DSN: spannerTestDSN}
	if err := db.resolve(Overrides{}, true, func(key string) (string, bool) {
		if key == EnvSpannerEmulatorRESTEndpoint {
			return server.URL, true
		}
		return "", false
	}, ForConnection); err != nil {
		t.Fatal(err)
	}
	service, database, closeTransport, err := OpenSpanner(t.Context(), db)
	if err != nil || database != spannerTestResource {
		t.Fatalf("open local REST service: %v", err)
	}
	t.Cleanup(closeTransport)
	if _, err := service.Projects.Instances.Databases.Get(database).Context(t.Context()).Do(); err != nil || calls.Load() != 1 {
		t.Fatalf("local generated REST request failed: %v", err)
	}
	closeTransport()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("caller close did not retire its private idle connection")
	}
}

func TestSpannerTransportRefusesRedirectAndRealmMutation(t *testing.T) {
	var escaped atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { escaped.Add(1) }))
	t.Cleanup(other.Close)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/private", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(server.Close)
	service, _, closeTransport, err := OpenSpanner(t.Context(), Database{DSN: spannerTestDSN, spannerEndpoint: server.URL, spannerEndpointSet: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeTransport)
	if _, err := service.Projects.Instances.Databases.Get(spannerTestResource).Context(t.Context()).Do(); err == nil || escaped.Load() != 0 {
		t.Fatal("emulator followed redirect")
	}
	service.BasePath = other.URL + "/"
	if _, err := service.Projects.Instances.Databases.Get(spannerTestResource).Context(t.Context()).Do(); !errors.Is(err, ErrSpannerConnect) || escaped.Load() != 0 {
		t.Fatal("client realm mutation reached another endpoint")
	}
	service.BasePath = server.URL + "/"
	call := service.Projects.Instances.Databases.Get(spannerTestResource)
	call.Header().Set("Authorization", "Bearer private-credential")
	if _, err := call.Context(t.Context()).Do(); !errors.Is(err, ErrSpannerConnect) || strings.Contains(err.Error(), "private-credential") {
		t.Fatal("emulator accepted credentials or leaked them")
	}
}

func TestSpannerManagedADCWirePreservesScopesAndQuotaProject(t *testing.T) {
	var tokenCalls, dataCalls atomic.Int32
	token := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenCalls.Add(1)
		if err := r.ParseForm(); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		parts := strings.Split(r.Form.Get("assertion"), ".")
		if len(parts) != 3 {
			t.Error("ADC did not sign JWT")
			w.WriteHeader(400)
			return
		}
		raw, err := base64.RawURLEncoding.DecodeString(parts[1])
		var claims struct {
			Scope string `json:"scope"`
		}
		if err != nil || json.Unmarshal(raw, &claims) != nil {
			t.Error("invalid signed ADC claims")
			w.WriteHeader(400)
			return
		}
		scopes := strings.Fields(claims.Scope)
		slices.Sort(scopes)
		want := []string{api.SpannerAdminScope, api.SpannerDataScope}
		slices.Sort(want)
		if !slices.Equal(scopes, want) {
			t.Errorf("ADC scopes differ: %v", scopes)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"fixture-managed-token","token_type":"Bearer","expires_in":3600}`)
	}))
	t.Cleanup(token.Close)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	fixture := map[string]any{"type": "service_account", "project_id": "fixture-project", "client_email": "fixture@fixture.invalid", "private_key_id": "fixture-key", "private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encoded})), "token_uri": token.URL, "quota_project_id": "fixture-quota"}
	raw, err := json.Marshal(fixture)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "dummy-adc.json")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", path)
	t.Setenv("GOOGLE_CLOUD_QUOTA_PROJECT", "")
	t.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "false")
	t.Setenv("GOOGLE_API_USE_MTLS_ENDPOINT", "never")
	base := spannerTestTransport(func(r *http.Request) (*http.Response, error) {
		dataCalls.Add(1)
		if r.URL.Scheme != "https" || r.URL.Host != "spanner.googleapis.com" || r.URL.Path != "/v1/"+spannerTestResource || r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer fixture-managed-token" || r.Header.Get("X-Goog-User-Project") != "fixture-quota" {
			t.Error("managed ADC request lost official realm, bearer or quota project")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"name":"` + spannerTestResource + `"}`)), Request: r}, nil
	})
	ctx := context.WithValue(t.Context(), oauth2.HTTPClient, token.Client())
	service, err := newSpannerService(ctx, spannerManagedEndpoint, false, base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Projects.Instances.Databases.Get(spannerTestResource).Context(t.Context()).Do(); err != nil {
		t.Fatal("read-only fake ADC wire request failed")
	}
	if tokenCalls.Load() != 1 || dataCalls.Load() != 1 {
		t.Fatalf("unexpected credential/API calls token=%d data=%d", tokenCalls.Load(), dataCalls.Load())
	}
	public, database, closeTransport, err := OpenSpanner(t.Context(), Database{DSN: spannerTestDSN})
	if err != nil || database != spannerTestResource || public.BasePath != spannerManagedEndpoint {
		t.Fatalf("public managed factory failed: %v", err)
	}
	closeTransport()
	if tokenCalls.Load() != 1 || dataCalls.Load() != 1 {
		t.Fatal("opening managed service contacted cloud or eagerly fetched token")
	}
}

func TestSpannerCredentialAndContextErrorsAreSanitized(t *testing.T) {
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(t.TempDir(), "private-credential-file-does-not-exist"))
	if service, _, closeTransport, err := OpenSpanner(t.Context(), Database{DSN: spannerTestDSN}); service != nil || closeTransport != nil || !errors.Is(err, ErrSpannerConnect) || strings.Contains(err.Error(), "private-credential") {
		t.Fatal("ADC failure exposed settings or returned a live client")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, _, err := OpenSpanner(ctx, Database{DSN: spannerTestDSN}); !errors.Is(err, ErrSpannerConnect) || !errors.Is(err, context.Canceled) {
		t.Fatal("caller cancellation lost")
	}
	if _, _, _, err := OpenSpanner(nil, Database{DSN: spannerTestDSN}); !errors.Is(err, ErrSpannerConfig) { //nolint:staticcheck // Exercise explicit nil-context rejection.
		t.Fatal("nil context accepted")
	}
}

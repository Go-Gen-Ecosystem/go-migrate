// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

type gcsADCRoundTrip func(*http.Request) (*http.Response, error)

func (f gcsADCRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Exercise the default ADC composition, not an injected authenticated GCS
// client. The fixture's disposable private key has no provider-side identity.
// Every token and storage request traverses local TLS; the context transport
// rejects any other host before DNS resolution or dialing can occur.
func TestGCSSourceDefaultADCWireAndExecution(t *testing.T) {
	const tokenURL = "https://token.fixture.invalid/token"
	const issuer = "fixture-only@invalid.example"
	const accessToken = "fixture-gcs-access-token"
	const rawError = "fixture-private-provider-diagnostic"
	const sqlText = "-- +migrate Up\nCREATE TABLE gcs_adc_items (id INTEGER PRIMARY KEY);\n-- +migrate Down\nDROP TABLE gcs_adc_items;\n"
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	privateKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	manifest, err := json.Marshal([]map[string]any{{
		"path": "1_items.sql", "size": len(sqlText), "sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(sqlText))), "generation": "91",
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"valid", "storage failure", "token failure", "cancel token exchange"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			t.Cleanup(cancel)
			var mu sync.Mutex
			var requests []string
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				requests = append(requests, r.Method+" "+r.Host+r.URL.RequestURI())
				mu.Unlock()
				if r.Host == "token.fixture.invalid" && r.URL.Path == "/token" {
					if r.Method != http.MethodPost || r.URL.RawQuery != "" || r.Header.Get("Authorization") != "" {
						t.Error("unexpected ADC token request method, query or authorization")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if err := r.ParseForm(); err != nil {
						t.Error("cannot parse ADC token form")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if r.Form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" {
						t.Error("ADC did not use the service-account JWT grant")
					}
					gcsADCCheckAssertion(t, r.Form.Get("assertion"), &key.PublicKey, issuer, tokenURL)
					if mode == "cancel token exchange" {
						cancel()
						// Bound the fixture independently of the client: older JWT
						// transports can lose the caller's context during PostForm.
						// A regression must fail, not hang server.Close at cleanup.
						timer := time.NewTimer(3 * time.Second)
						defer timer.Stop()
						select {
						case <-r.Context().Done():
						case <-timer.C:
							t.Error("ADC token request did not close after caller cancellation")
							w.WriteHeader(http.StatusRequestTimeout)
						}
						return
					}
					w.Header().Set("Content-Type", "application/json")
					if mode == "token failure" {
						w.WriteHeader(http.StatusBadRequest)
						_, _ = fmt.Fprintf(w, `{"error":"invalid_grant","error_description":%q}`, rawError+" "+issuer+" "+accessToken)
						return
					}
					_, _ = fmt.Fprintf(w, `{"access_token":%q,"token_type":"Bearer","expires_in":3600}`, accessToken)
					return
				}
				if r.Host != "storage.googleapis.com" || r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer "+accessToken {
					t.Error("storage request did not use the expected endpoint, GET and ADC bearer")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if r.Header.Get("Accept-Encoding") != "gzip" {
					t.Error("storage request must preserve stored bytes by explicitly accepting gzip")
				}
				var body []byte
				var generation string
				switch r.URL.EscapedPath() {
				case "/storage/v1/b/fixture-bucket/o/release%2Fmanifest.json":
					body, generation = manifest, "71"
				case "/storage/v1/b/fixture-bucket/o/release%2F1_items.sql":
					body, generation = []byte(sqlText), "91"
				default:
					t.Error("unexpected GCS request: only the manifest and its SQL object may be read")
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if r.URL.RawQuery != "alt=media&generation="+generation {
					t.Errorf("object request did not select exact media generation: %s", r.URL.RawQuery)
				}
				if mode == "storage failure" {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusForbidden)
					_, _ = fmt.Fprintf(w, `{"error":{"message":%q}}`, rawError+" "+issuer+" "+accessToken)
					return
				}
				w.Header().Set("X-Goog-Generation", generation)
				_, _ = w.Write(body)
			}))
			t.Cleanup(server.Close)
			localURL, err := url.Parse(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			transport := server.Client().Transport.(*http.Transport).Clone()
			transport.Proxy = nil
			transport.TLSClientConfig = transport.TLSClientConfig.Clone()
			// Trust the fixture certificate and verify its loopback identity even
			// while HTTP Host and request URLs retain the production API host.
			transport.TLSClientConfig.ServerName = localURL.Hostname()
			transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, localURL.Host)
			}
			t.Cleanup(transport.CloseIdleConnections)
			client := &http.Client{Transport: gcsADCRoundTrip(func(r *http.Request) (*http.Response, error) {
				if r.URL.Scheme != "https" || r.URL.User != nil || (r.URL.Host != "storage.googleapis.com" && r.URL.Host != "token.fixture.invalid") {
					t.Error("ADC attempted a request outside the local fixture's allowed hosts")
					return nil, errors.New("fixture refused unexpected network destination")
				}
				return transport.RoundTrip(r)
			}), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			ctx = context.WithValue(ctx, oauth2.HTTPClient, client)
			credentials, err := json.Marshal(map[string]string{
				"type": "service_account", "project_id": "fixture-only", "private_key_id": "fixture-key",
				"private_key": string(privateKey), "client_email": issuer, "token_uri": tokenURL,
			})
			if err != nil {
				t.Fatal(err)
			}
			adcPath := filepath.Join(t.TempDir(), "fixture-adc.json")
			if err := os.WriteFile(adcPath, credentials, 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", adcPath)
			db := openDB(t)
			m, err := New(db, "sqlite", WithGCSSource(ctx, GCSSource{
				Bucket: "fixture-bucket", ManifestKey: "release/manifest.json", ManifestGeneration: 71,
				ManifestSHA256: fmt.Sprintf("%x", sha256.Sum256(manifest)),
			}))
			if mode == "valid" {
				if err != nil {
					t.Fatalf("default ADC source construction: %v", err)
				}
				if _, err := m.Up(ctx); err != nil {
					t.Fatalf("apply ADC-loaded catalog: %v", err)
				}
			} else {
				if err == nil {
					t.Fatal("source accepted a failed/canceled provider request")
				}
				if mode == "cancel token exchange" && !errors.Is(err, context.Canceled) {
					t.Errorf("cancellation identity lost: %v", err)
				}
				for _, sensitive := range []string{accessToken, issuer, rawError, tokenURL, adcPath, "PRIVATE KEY", "invalid_grant"} {
					if strings.Contains(err.Error(), sensitive) {
						t.Errorf("provider diagnostics exposed %q", sensitive)
					}
				}
			}
			wantRequests := []string{"POST token.fixture.invalid/token"}
			if mode == "valid" || mode == "storage failure" {
				wantRequests = append(wantRequests, "GET storage.googleapis.com/storage/v1/b/fixture-bucket/o/release%2Fmanifest.json?alt=media&generation=71")
			}
			if mode == "valid" {
				wantRequests = append(wantRequests, "GET storage.googleapis.com/storage/v1/b/fixture-bucket/o/release%2F1_items.sql?alt=media&generation=91")
			}
			mu.Lock()
			gotRequests := append([]string(nil), requests...)
			mu.Unlock()
			if !reflect.DeepEqual(gotRequests, wantRequests) {
				t.Errorf("ADC/GCS requests = %v, want %v", gotRequests, wantRequests)
			}
			var count int
			if err := db.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='table' AND name='gcs_adc_items'").Scan(&count); err != nil {
				t.Fatal(err)
			}
			wantCount := 0
			if mode == "valid" {
				wantCount = 1
			}
			if count != wantCount {
				t.Errorf("ADC migration table count = %d, want %d", count, wantCount)
			}
		})
	}
}

func gcsADCCheckAssertion(t *testing.T, assertion string, publicKey *rsa.PublicKey, issuer, audience string) {
	t.Helper()
	parts := strings.Split(assertion, ".")
	if len(parts) != 3 {
		t.Error("ADC token request needs a signed JWT assertion")
		return
	}
	claimsJSON, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Error("JWT claims are not base64url")
		return
	}
	var claims struct {
		Issuer   string `json:"iss"`
		Audience string `json:"aud"`
		Scope    string `json:"scope"`
	}
	if err := json.Unmarshal(claimsJSON, &claims); err != nil {
		t.Error("JWT claims are not JSON")
		return
	}
	if claims.Issuer != issuer || claims.Audience != audience || claims.Scope != "https://www.googleapis.com/auth/devstorage.read_only" {
		t.Error("ADC JWT must identify only the fixture account, token endpoint and storage read-only scope")
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Error("JWT signature is not base64url")
		return
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(publicKey, crypto.SHA256, digest[:], signature); err != nil {
		t.Error("ADC JWT signature did not use the disposable fixture key")
	}
}

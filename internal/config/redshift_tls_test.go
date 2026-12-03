// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
)

func TestOpenRedshiftUsesVerifiedTLSBeforeAuthentication(t *testing.T) {
	for _, tc := range []struct {
		name           string
		trusted, match bool
	}{
		{"verified authenticated pool", true, true},
		{"untrusted server rejected", false, true},
		{"wrong hostname rejected", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			noCockroachService(t)
			t.Setenv("PGCHANNELBINDING", "prefer")
			t.Setenv("PGPASSWORD", "ambient-secret")
			t.Logf("project=go-migrate owner=%s resources=exclusive temporary public CA file and loopback PGwire TLS listener; termination=close pool/listener, join bounded handler, testing temporary cleanup", t.Name())
			key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			cert := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
			if tc.match {
				cert.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
			} else {
				cert.DNSNames = []string{"other.example"}
			}
			der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
			if err != nil {
				t.Fatal(err)
			}
			caFile := filepath.Join(t.TempDir(), "ca.pem")
			if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
				t.Fatal(err)
			}
			listener := cockroachListener(t)
			t.Logf("registered listener=%s public CA=%s", listener.Addr(), caFile)
			type observation struct {
				authenticated, startupBound, noPrivateParameters bool
			}
			observed := make(chan observation, 1)
			done := make(chan struct{})
			go func() {
				defer close(done)
				var got observation
				defer func() { observed <- got }()
				raw, err := listener.Accept()
				if err != nil {
					return
				}
				defer func() { _ = raw.Close() }()
				_ = raw.SetDeadline(time.Now().Add(3 * time.Second))
				plain := pgproto3.NewBackend(raw, raw)
				msg, err := plain.ReceiveStartupMessage()
				if _, ok := msg.(*pgproto3.SSLRequest); err != nil || !ok {
					return
				}
				if _, err := raw.Write([]byte{'S'}); err != nil {
					return
				}
				secure := tls.Server(raw, &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}})
				if err := secure.Handshake(); err != nil {
					return
				}
				backend := pgproto3.NewBackend(secure, secure)
				msg, err = backend.ReceiveStartupMessage()
				startup, ok := msg.(*pgproto3.StartupMessage)
				if err != nil || !ok {
					return
				}
				got.startupBound = startup.Parameters["user"] == "operator" && startup.Parameters["database"] == "analytics" && startup.Parameters["application_name"] == "gomigrate"
				got.noPrivateParameters = true
				for _, field := range []string{"gomigrate_schema", "gomigrate_namespace", "gomigrate_generation"} {
					if _, found := startup.Parameters[field]; found {
						got.noPrivateParameters = false
					}
				}
				backend.Send(&pgproto3.AuthenticationCleartextPassword{})
				if err := backend.Flush(); err != nil {
					return
				}
				msg, err = backend.Receive()
				password, ok := msg.(*pgproto3.PasswordMessage)
				if err != nil || !ok || password.Password != "explicit-secret" {
					return
				}
				got.authenticated = true
				backend.Send(&pgproto3.AuthenticationOk{})
				backend.Send(&pgproto3.ParameterStatus{Name: "server_version", Value: "8.0.2"})
				backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
				if err := backend.Flush(); err != nil {
					return
				}
				for {
					message, err := backend.Receive()
					if err != nil {
						return
					}
					switch message.(type) {
					case *pgproto3.Terminate:
						return
					case *pgproto3.Query:
						backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")})
						backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
						if err := backend.Flush(); err != nil {
							return
						}
					default:
						return
					}
				}
			}()
			t.Cleanup(func() {
				_ = listener.Close()
				select {
				case <-done:
				case <-time.After(4 * time.Second):
					t.Error("owned Redshift TLS handler did not terminate")
				}
			})
			u, err := url.Parse(redshiftConfigURI())
			if err != nil {
				t.Fatal(err)
			}
			u.Host = listener.Addr().String()
			if tc.trusted {
				q := u.Query()
				q.Set("sslrootcert", caFile)
				u.RawQuery = q.Encode()
			}
			pool, target, err := OpenRedshift(t.Context(), Database{DSN: u.String(), ConnectTimeout: time.Second})
			wantSuccess := tc.trusted && tc.match
			if (err == nil) != wantSuccess || (pool != nil) != wantSuccess {
				if pool != nil {
					_ = pool.Close()
				}
				t.Fatalf("verified authenticated transport result mismatch: %v", err)
			}
			if pool != nil {
				if err := pool.Close(); err != nil {
					t.Fatal(err)
				}
				if target.Database != "analytics" || target.Schema != "app" {
					t.Fatal("authenticated pool returned a different expected target")
				}
			}
			select {
			case got := <-observed:
				if got.authenticated != wantSuccess || wantSuccess && (!got.startupBound || !got.noPrivateParameters) {
					t.Fatal("TLS failure leaked authentication or target selectors reached startup")
				}
			case <-time.After(4 * time.Second):
				t.Fatal("owned Redshift TLS observation timed out")
			}
		})
	}
}

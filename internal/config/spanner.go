// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-gen-ecosystem/go-migrate/internal/spannername"
	"golang.org/x/oauth2"
	"google.golang.org/api/option"
	api "google.golang.org/api/spanner/v1"
	apihttp "google.golang.org/api/transport/http"
)

// SpannerDriver selects native Spanner GoogleSQL migrations.
const SpannerDriver = "spanner"

// EnvSpannerEmulatorRESTEndpoint explicitly selects an unauthenticated numeric
// HTTP loopback REST emulator. The SDK's gRPC emulator variable is not accepted.
const EnvSpannerEmulatorRESTEndpoint = "GOMIGRATE_SPANNER_EMULATOR_REST_ENDPOINT"

// ErrSpannerConfig identifies invalid settings without repeating their values.
var ErrSpannerConfig = errors.New("invalid Spanner configuration; use a canonical spanner resource URI and the explicit REST emulator setting for local emulation")

// ErrSpannerConnect identifies sanitized credential or transport failures.
var ErrSpannerConnect = errors.New("cannot connect to Spanner")

const spannerManagedEndpoint = "https://spanner.googleapis.com/"

func spannerSelected(driver, dsn string) bool {
	return strings.EqualFold(strings.TrimSpace(driver), SpannerDriver) || inferDriver(dsn) == SpannerDriver
}

func spannerConnection(db Database) (string, string, error) {
	if db.Driver != "" && !strings.EqualFold(strings.TrimSpace(db.Driver), SpannerDriver) || db.Host != "" || db.Port != 0 || db.Name != "" || db.User != "" || db.Password != "" || db.SSLMode != "" || db.Cluster != "" || len(db.Params) != 0 || db.MaxOpenConns != 0 || db.ConnectTimeout < 0 || db.spannerLegacyEmulator && !db.spannerEndpointSet {
		return "", "", ErrSpannerConfig
	}
	u, err := url.Parse(db.DSN)
	if err != nil || !strings.HasPrefix(db.DSN, "spanner://") || u.Scheme != SpannerDriver || u.Host != "projects" || u.User != nil || u.Opaque != "" || u.RawPath != "" || strings.ContainsAny(db.DSN, "%?#") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", "", ErrSpannerConfig
	}
	database := "projects" + u.Path
	if !spannername.ValidDatabase(database) {
		return "", "", ErrSpannerConfig
	}
	if !db.spannerEndpointSet {
		return database, spannerManagedEndpoint, nil
	}
	endpoint, err := spannerEmulatorEndpoint(db.spannerEndpoint)
	if err != nil {
		return "", "", err
	}
	return database, endpoint, nil
}

func spannerEmulatorEndpoint(value string) (string, error) {
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" || u.Path != "" && u.Path != "/" {
		return "", ErrSpannerConfig
	}
	ip := net.ParseIP(u.Hostname())
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	if err != nil || port == 0 || ip == nil || !ip.IsLoopback() || u.Host != net.JoinHostPort(ip.String(), strconv.FormatUint(port, 10)) {
		return "", ErrSpannerConfig
	}
	u.Path = "/"
	return u.String(), nil
}

type spannerRealmTransport struct {
	base     http.RoundTripper
	origin   string
	emulator bool
}

func (t spannerRealmTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL == nil || r.URL.User != nil || r.URL.Scheme+"://"+r.URL.Host+"/" != t.origin || t.emulator && (r.Header.Get("Authorization") != "" || r.Header.Get("Proxy-Authorization") != "" || r.URL.Query().Has("key")) {
		return nil, ErrSpannerConnect
	}
	response, err := t.base.RoundTrip(r)
	if err != nil {
		return nil, spannerConnectError(r.Context(), err)
	}
	return response, nil
}

func spannerConnectError(ctx context.Context, err error) error {
	if ctx != nil && ctx.Err() != nil {
		return errors.Join(ErrSpannerConnect, ctx.Err())
	}
	if errors.Is(err, context.Canceled) {
		return errors.Join(ErrSpannerConnect, context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.Join(ErrSpannerConnect, context.DeadlineExceeded)
	}
	return ErrSpannerConnect
}

// OpenSpanner creates a caller-owned Google API service. It never submits DDL or
// pings a database. Managed mode uses the official API endpoint and standard ADC
// for admin/data scopes. Emulator selection is captured by Load's injected env
// lookup; invalid or ambiguous emulator settings never fall back to ADC.
// The caller must invoke closeTransport after all service requests finish.
func OpenSpanner(ctx context.Context, db Database) (*api.Service, string, func(), error) {
	if ctx == nil {
		return nil, "", nil, ErrSpannerConfig
	}
	database, endpoint, err := spannerConnection(db)
	if err != nil {
		return nil, "", nil, err
	}
	if ctx.Err() != nil {
		return nil, "", nil, spannerConnectError(ctx, ctx.Err())
	}
	timeout := db.ConnectTimeout
	if timeout == 0 {
		timeout = defaultConnectTimeout
	}
	transport := &http.Transport{DialContext: (&net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}).DialContext, TLSHandshakeTimeout: timeout}
	emulator := db.spannerEndpointSet
	if emulator {
		address, _ := url.Parse(endpoint)
		transport.DialContext = func(ctx context.Context, network, target string) (net.Conn, error) {
			if target != address.Host {
				return nil, ErrSpannerConnect
			}
			return (&net.Dialer{Timeout: timeout}).DialContext(ctx, network, target)
		}
	} else {
		transport.Proxy = http.ProxyFromEnvironment
	}
	// The official transport owns ADC selection, quota-project propagation and
	// current authentication behavior. A private bounded client also supplies
	// token HTTP requests for credential flows using the oauth2 context hook.
	tokenClient := &http.Client{Transport: transport, Timeout: timeout, CheckRedirect: spannerNoRedirect}
	service, err := newSpannerService(context.WithValue(ctx, oauth2.HTTPClient, tokenClient), endpoint, emulator, transport)
	if err != nil {
		transport.CloseIdleConnections()
		return nil, "", nil, spannerConnectError(ctx, err)
	}
	return service, database, transport.CloseIdleConnections, nil
}

func newSpannerService(ctx context.Context, endpoint string, emulator bool, base http.RoundTripper) (*api.Service, error) {
	if !emulator {
		if endpoint != spannerManagedEndpoint {
			return nil, ErrSpannerConfig
		}
		var err error
		base, err = apihttp.NewTransport(ctx, base, option.WithScopes(api.SpannerAdminScope, api.SpannerDataScope), option.WithEndpoint(spannerManagedEndpoint), option.WithUniverseDomain("googleapis.com"))
		if err != nil {
			return nil, spannerConnectError(ctx, err)
		}
	}
	client := &http.Client{Transport: spannerRealmTransport{base: base, origin: endpoint, emulator: emulator}, CheckRedirect: spannerNoRedirect}
	return api.NewService(ctx, option.WithHTTPClient(client), option.WithEndpoint(endpoint), option.WithoutAuthentication())
}

func spannerNoRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

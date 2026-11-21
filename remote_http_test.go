// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRemoteSourceRejectsRedirects(t *testing.T) {
	const secret = "private-location-token"
	var followed atomic.Int32
	s := remoteFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/1_init.sql" {
			http.Redirect(w, r, "/elsewhere?token="+secret, http.StatusFound)
			return
		}
		followed.Add(1)
	})
	// A caller can share this client with unrelated requests that allow redirects.
	var policyCalls atomic.Int32
	client := s.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		policyCalls.Add(1)
		return nil
	}
	src := RemoteSource{BaseURL: s.URL, Client: client, Files: []RemoteFile{remoteTestEntry("1_init.sql", "SELECT 1;")}}
	_, err := Lint("sqlite", WithRemoteSource(context.Background(), src))
	if err == nil || !strings.Contains(err.Error(), "302") || strings.Contains(err.Error(), secret) {
		t.Fatalf("expected a credential-free HTTP 302 error, got %v", err)
	}
	if followed.Load() != 0 || policyCalls.Load() != 0 {
		t.Fatal("the remote source followed the redirect or delegated it to the caller's policy")
	}
	if err := client.CheckRedirect(nil, nil); err != nil || policyCalls.Load() != 1 {
		t.Fatal("loading a remote source changed the caller's HTTP client")
	}
}

type failingRemoteTransport struct{ err error }

func (rt failingRemoteTransport) RoundTrip(*http.Request) (*http.Response, error) { return nil, rt.err }

func TestRemoteSourceSanitizesTransportErrors(t *testing.T) {
	const secret = "private-transport-token"
	ctx := context.Background()
	src := RemoteSource{
		BaseURL: "https://example.invalid/",
		Client:  &http.Client{Transport: failingRemoteTransport{errors.New(secret)}},
		Files:   []RemoteFile{remoteTestEntry("1_init.sql", "SELECT 1;")},
	}
	_, err := Lint("sqlite", WithRemoteSource(ctx, src))
	if err == nil || strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "1_init.sql") {
		t.Fatalf("expected a sanitized error identifying the file, got %v", err)
	}
	src.BaseURL = "https://user:" + secret + "@example.invalid/"
	_, err = Lint("sqlite", WithRemoteSource(ctx, src))
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("expected a credential-free URL validation error, got %v", err)
	}
}

func TestRemoteSourceLargeDeclaredBodyEndsEarly(t *testing.T) {
	s := remoteFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.(http.Flusher).Flush() // No Content-Length. The manifest alone declares the size.
	})
	file := remoteTestEntry("1_init.sql", "")
	file.Size = math.MaxInt64
	src := RemoteSource{BaseURL: s.URL, Client: s.Client(), Files: []RemoteFile{file}, MaxBytes: math.MaxInt64}
	if _, err := Lint("sqlite", WithRemoteSource(t.Context(), src)); err == nil {
		t.Fatal("accepted a short body for a large declared size")
	}
}

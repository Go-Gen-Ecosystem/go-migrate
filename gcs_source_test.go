// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

type gcsTestFile struct {
	Path       string `json:"path"`
	Size       int64  `json:"size"`
	SHA256     string `json:"sha256"`
	Generation string `json:"generation"`
}

func gcsTestEntry(name, body string, generation int64) gcsTestFile {
	entry := remoteTestEntry(name, body)
	return gcsTestFile{Path: entry.Path, Size: entry.Size, SHA256: entry.SHA256, Generation: strconv.FormatInt(generation, 10)}
}

func gcsTestManifest(t *testing.T, files ...gcsTestFile) string {
	t.Helper()
	data, err := json.Marshal(files)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// All requests use injected transports; these fixtures create no services,
// credentials, files, or external network traffic.
func gcsTestSource(t *testing.T, manifest string, files map[string]gcsTestFile, bodies map[string]string) GCSSource {
	t.Helper()
	return GCSSource{Bucket: "migration-bucket", ManifestKey: "release/manifest.json", ManifestGeneration: 71, ManifestSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(manifest))),
		Client: &http.Client{Transport: githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodGet || r.URL.Scheme != "https" || r.URL.Host != "storage.googleapis.com" || r.URL.User != nil || r.Header.Get("Accept-Encoding") != "gzip" {
				t.Error("unsafe GCS object request or stored-byte encoding")
			}
			key, ok := strings.CutPrefix(r.URL.Path, "/storage/v1/b/migration-bucket/o/")
			if !ok || r.URL.EscapedPath() != "/storage/v1/b/migration-bucket/o/"+url.PathEscape(key) {
				return nil, errors.New("object key was not encoded as one path segment")
			}
			q := r.URL.Query()
			if len(q) != 2 || q.Get("alt") != "media" || len(q["generation"]) != 1 {
				t.Error("GCS request is not an explicit generation media GET")
			}
			if key == "release/manifest.json" {
				if q.Get("generation") != "71" {
					t.Error("manifest generation changed")
				}
				resp := githubTestResponse(r, manifest)
				resp.Header.Set("X-Goog-Generation", "71")
				return resp, nil
			}
			file, exists := files[key]
			body, hasBody := bodies[key]
			if !exists || !hasBody {
				return nil, errors.New("unexpected SQL generation object")
			}
			if q.Get("generation") != file.Generation {
				t.Error("SQL object generation changed")
			}
			resp := githubTestResponse(r, body)
			resp.Header.Set("X-Goog-Generation", file.Generation)
			return resp, nil
		})}}
}

func TestGCSSourceMatchesLocalCatalogAndExecution(t *testing.T) {
	ctx := context.Background()
	localFS := fstest.MapFS{
		"2_first.sql":             {Data: []byte("-- +migrate Up\nCREATE TABLE gcs_items (id INTEGER);\n-- +migrate Down\nDROP TABLE gcs_items;")},
		"nested/10_next.up.sql":   {Data: []byte("INSERT INTO gcs_items VALUES (10);")},
		"nested/10_next.down.sql": {Data: []byte("DELETE FROM gcs_items WHERE id = 10;")},
		"afterMigrate.sql":        {Data: []byte("INSERT INTO gcs_items VALUES (20);")},
	}
	entries := make([]gcsTestFile, 0, len(localFS))
	files := make(map[string]gcsTestFile)
	bodies := make(map[string]string)
	for name, file := range localFS {
		entry := gcsTestEntry(name, string(file.Data), int64(100+len(entries)))
		entries = append(entries, entry)
		files["release/"+name] = entry
		bodies["release/"+name] = string(file.Data)
	}
	src := gcsTestSource(t, gcsTestManifest(t, entries...), files, bodies)
	base := src.Client.Transport
	var requests atomic.Int32
	src.Client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) { requests.Add(1); return base.RoundTrip(r) })
	db := openDB(t)
	local := newM(t, db, localFS)
	remote, err := New(db, "sqlite", WithGCSSource(ctx, src))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(remote.Migrations(), local.Migrations()) {
		t.Fatalf("catalog differs: %v / %v", remote.Migrations(), local.Migrations())
	}
	rp, rid, err := remote.PlanWithID(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	lp, lid, err := local.PlanWithID(ctx, "")
	if err != nil || !reflect.DeepEqual(rp, lp) || rid != lid {
		t.Fatalf("plans differ: %v / %v, %s / %s: %v", rp, lp, rid, lid, err)
	}
	if _, err := remote.Up(ctx); err != nil {
		t.Fatal(err)
	}
	var sum int
	if err := db.QueryRow("SELECT SUM(id) FROM gcs_items").Scan(&sum); err != nil || sum != 30 {
		t.Fatalf("migration/callback execution = %d, %v", sum, err)
	}
	if requests.Load() != int32(1+len(entries)) {
		t.Fatalf("requests=%d, want one pinned fetch per manifest/SQL object", requests.Load())
	}
	a, err := Lint("sqlite", WithGCSSource(ctx, src))
	if err != nil {
		t.Fatal(err)
	}
	b, err := Lint("sqlite", WithFS(localFS))
	if err != nil || !reflect.DeepEqual(a, b) {
		t.Fatalf("lint differs: %v / %v: %v", a, b, err)
	}
}

func TestGCSSourceValidatesBeforeNetwork(t *testing.T) {
	manifest := gcsTestManifest(t, gcsTestEntry("1_ok.sql", "SELECT 1;", 91))
	base := gcsTestSource(t, manifest, nil, nil)
	for name, mutate := range map[string]func(*GCSSource){
		"bucket URL":          func(s *GCSSource) { s.Bucket = "gs://migration-bucket" },
		"empty bucket":        func(s *GCSSource) { s.Bucket = "" },
		"IP bucket":           func(s *GCSSource) { s.Bucket = "192.168.1.1" },
		"oversized bucket":    func(s *GCSSource) { s.Bucket = strings.Repeat("a", 64) },
		"key traversal":       func(s *GCSSource) { s.ManifestKey = "release/../manifest.json" },
		"key absolute":        func(s *GCSSource) { s.ManifestKey = "/manifest.json" },
		"key escape":          func(s *GCSSource) { s.ManifestKey = "manifest%2fsecret.json" },
		"hidden key":          func(s *GCSSource) { s.ManifestKey = ".hidden/manifest.json" },
		"oversized key":       func(s *GCSSource) { s.ManifestKey = strings.Repeat("a", 1025) },
		"missing digest":      func(s *GCSSource) { s.ManifestSHA256 = "" },
		"invalid digest":      func(s *GCSSource) { s.ManifestSHA256 = strings.Repeat("z", 64) },
		"latest generation":   func(s *GCSSource) { s.ManifestGeneration = 0 },
		"negative generation": func(s *GCSSource) { s.ManifestGeneration = -1 },
	} {
		t.Run(name, func(t *testing.T) {
			src := base
			mutate(&src)
			src.Client = &http.Client{Transport: githubRoundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Error("invalid source made request")
				return nil, errors.New("unexpected")
			})}
			if _, err := Lint("sqlite", WithGCSSource(context.Background(), src)); err == nil {
				t.Fatal("invalid source accepted")
			}
		})
	}
	if _, err := Lint("sqlite", WithGCSSource(nil, base)); err == nil { //nolint:staticcheck // Exercise nil rejection.
		t.Fatal("nil context accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Lint("sqlite", WithGCSSource(ctx, base)); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled context = %v", err)
	}
}

func TestGCSSourceRejectsIncompleteManifestBeforeSQL(t *testing.T) {
	valid := gcsTestEntry("1_ok.sql", "SELECT 1;", 91)
	for name, manifest := range map[string]string{
		"empty": `[]`, "null": `null`, "object": `{}`, "truncated": `[{`, "trailing": `[] []`,
		"missing generation":   `[{"path":"1_ok.sql","size":9,"sha256":"` + valid.SHA256 + `"}]`,
		"numeric generation":   `[{"path":"1_ok.sql","size":9,"sha256":"` + valid.SHA256 + `","generation":91}]`,
		"null generation":      `[{"path":"1_ok.sql","size":9,"sha256":"` + valid.SHA256 + `","generation":null}]`,
		"missing size":         `[{"path":"1_ok.sql","sha256":"` + valid.SHA256 + `","generation":"91"}]`,
		"duplicate generation": `[{"path":"1_ok.sql","size":9,"sha256":"` + valid.SHA256 + `","generation":"91","Generation":"92"}]`,
		"unknown field":        `[{"path":"1_ok.sql","size":9,"sha256":"` + valid.SHA256 + `","generation":"91","extra":true}]`,
		"duplicate path":       gcsTestManifest(t, valid, valid),
		"traversal":            gcsTestManifest(t, gcsTestEntry("../1_bad.sql", "SELECT 1;", 91)),
		"hidden":               gcsTestManifest(t, gcsTestEntry(".hidden/1_bad.sql", "SELECT 1;", 91)),
		"non SQL":              gcsTestManifest(t, gcsTestEntry("1_bad.txt", "SELECT 1;", 91)),
		"overlong object":      gcsTestManifest(t, gcsTestEntry(strings.Repeat("a", 1024)+".sql", "SELECT 1;", 91)),
		"negative size":        gcsTestManifest(t, gcsTestFile{Path: valid.Path, Size: -1, SHA256: valid.SHA256, Generation: "91"}),
		"byte cap":             gcsTestManifest(t, gcsTestFile{Path: valid.Path, Size: remoteDefaultMaxBytes + 1, SHA256: valid.SHA256, Generation: "91"}),
		"overflow":             gcsTestManifest(t, gcsTestFile{Path: valid.Path, Size: math.MaxInt64, SHA256: valid.SHA256, Generation: "91"}),
	} {
		t.Run(name, func(t *testing.T) {
			src := gcsTestSource(t, manifest, nil, nil)
			base := src.Client.Transport
			var requests atomic.Int32
			src.Client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) { requests.Add(1); return base.RoundTrip(r) })
			if _, err := Lint("sqlite", WithGCSSource(context.Background(), src)); err == nil {
				t.Fatal("unsafe or incomplete manifest accepted")
			}
			if requests.Load() != 1 {
				t.Fatalf("manifest preflight made %d requests, want1", requests.Load())
			}
		})
	}
	for _, generation := range []string{"", "0", "-1", "+91", "091", "91 ", "9223372036854775808"} {
		entry := valid
		entry.Generation = generation
		if _, err := Lint("sqlite", WithGCSSource(context.Background(), gcsTestSource(t, gcsTestManifest(t, entry), nil, nil))); err == nil {
			t.Fatalf("invalid generation %q accepted", generation)
		}
	}
	entries := make([]gcsTestFile, remoteMaxFiles+1)
	for i := range entries {
		entries[i] = gcsTestEntry(fmt.Sprintf("%d_ok.sql", i), "", 91)
	}
	if _, err := Lint("sqlite", WithGCSSource(context.Background(), gcsTestSource(t, gcsTestManifest(t, entries...), nil, nil))); err == nil {
		t.Fatal("file cap not enforced")
	}
}

func TestGCSSourceVerifiesManifestAndSQLBytes(t *testing.T) {
	const body = "SELECT 1;"
	entry := gcsTestEntry("1_ok.sql", body, 91)
	manifest := gcsTestManifest(t, entry)
	for _, unknownLength := range []bool{false, true} {
		for _, object := range []string{"manifest", "SQL"} {
			for name, served := range map[string]string{"changed": "SELECT 2;", "short": "SELECT", "long": body + " extra"} {
				t.Run(fmt.Sprintf("%s/%s/unknown=%v", object, name, unknownLength), func(t *testing.T) {
					src := gcsTestSource(t, manifest, map[string]gcsTestFile{"release/1_ok.sql": entry}, map[string]string{"release/1_ok.sql": body})
					base := src.Client.Transport
					src.Client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
						if object == "manifest" && r.URL.Query().Get("generation") == "71" || object == "SQL" && r.URL.Query().Get("generation") == "91" {
							data := served
							if object == "manifest" {
								switch name {
								case "changed":
									data = manifest + " "
								case "short":
									data = manifest[:len(manifest)-1]
								case "long":
									data = strings.Repeat(" ", objectMaxManifestBytes+1)
								}
							}
							resp := githubTestResponse(r, data)
							if unknownLength {
								resp.ContentLength = -1
							}
							return resp, nil
						}
						return base.RoundTrip(r)
					})
					if _, err := Lint("sqlite", WithGCSSource(context.Background(), src)); err == nil {
						t.Fatal("unverified object bytes accepted")
					}
				})
			}
		}
	}
}

func TestGCSSourceResponseGenerationAndRedirectSafety(t *testing.T) {
	entry := gcsTestEntry("1_ok.sql", "SELECT 1;", 91)
	manifest := gcsTestManifest(t, entry)
	for _, target := range []string{"manifest", "SQL"} {
		t.Run("wrong generation/"+target, func(t *testing.T) {
			src := gcsTestSource(t, manifest, map[string]gcsTestFile{"release/1_ok.sql": entry}, map[string]string{"release/1_ok.sql": "SELECT 1;"})
			base := src.Client.Transport
			src.Client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				resp, err := base.RoundTrip(r)
				if resp != nil && (target == "manifest" && r.URL.Query().Get("generation") == "71" || target == "SQL" && r.URL.Query().Get("generation") == "91") {
					resp.Header.Set("X-Goog-Generation", "999")
				}
				return resp, err
			})
			if _, err := Lint("sqlite", WithGCSSource(context.Background(), src)); err == nil || !strings.Contains(err.Error(), "generation") {
				t.Fatalf("wrong response generation accepted: %v", err)
			}
		})
	}
	const secret = "credential-should-never-appear"
	for _, failure := range []string{"redirect", "transport"} {
		t.Run(failure, func(t *testing.T) {
			src := gcsTestSource(t, manifest, nil, nil)
			var calls, redirects int
			src.Client.CheckRedirect = func(*http.Request, []*http.Request) error { redirects++; return nil }
			src.Client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if failure == "transport" {
					return nil, errors.New(secret)
				}
				resp := githubTestResponse(r, secret)
				resp.StatusCode = http.StatusFound
				resp.Header.Set("Location", "https://elsewhere.invalid/?token="+secret)
				return resp, nil
			})
			if _, err := Lint("sqlite", WithGCSSource(context.Background(), src)); err == nil || strings.Contains(err.Error(), secret) {
				t.Fatalf("error missing or leaked credentials: %v", err)
			}
			if calls != 1 || redirects != 0 {
				t.Fatalf("redirect followed: requests=%d policy=%d", calls, redirects)
			}
			_ = src.Client.CheckRedirect(nil, nil)
			if redirects != 1 {
				t.Fatal("caller redirect policy modified")
			}
		})
	}
}

func TestGCSSourceConcurrentDownloadsAreSortedBoundedAndJoined(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	entries := make([]gcsTestFile, 0, 8)
	files := make(map[string]gcsTestFile)
	bodies := make(map[string]string)
	for i := 8; i >= 1; i-- {
		name := fmt.Sprintf("%d_ok.sql", i)
		body := fmt.Sprintf("SELECT %d;", i)
		entry := gcsTestEntry(name, body, int64(100+i))
		entries = append(entries, entry)
		files["release/"+name] = entry
		bodies["release/"+name] = body
	}
	src := gcsTestSource(t, gcsTestManifest(t, entries...), files, bodies)
	base := src.Client.Transport
	started := make(chan struct{}, 4)
	releaseFirst := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(releaseFirst) }) }
	defer unblock()
	var active, maxActive, attempts, canceled atomic.Int32
	src.Client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Query().Get("generation") == "71" {
			return base.RoundTrip(r)
		}
		n := active.Add(1)
		attempts.Add(1)
		defer active.Add(-1)
		for old := maxActive.Load(); n > old && !maxActive.CompareAndSwap(old, n); old = maxActive.Load() {
		}
		started <- struct{}{}
		if r.URL.Query().Get("generation") == "101" {
			select {
			case <-releaseFirst:
				return githubTestResponse(r, "SELECT 9;"), nil
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		<-r.Context().Done()
		canceled.Add(1)
		return nil, r.Context().Err()
	})
	done := make(chan error, 1)
	go func() { _, err := Lint("sqlite", WithGCSSource(ctx, src)); done <- err }()
	for range 4 {
		select {
		case <-started:
		case <-ctx.Done():
			unblock()
			t.Fatalf("four downloads did not overlap: %v", <-done)
		}
	}
	unblock()
	if err := <-done; err == nil || !strings.Contains(err.Error(), "1_ok.sql") || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("wrong ordered failure: %v", err)
	}
	if active.Load() != 0 || maxActive.Load() != 4 || canceled.Load() != attempts.Load()-1 {
		t.Fatalf("join/bound/cancellation: active=%d max=%d attempts=%d canceled=%d", active.Load(), maxActive.Load(), attempts.Load(), canceled.Load())
	}
}

func TestGCSSourceLastSourceWinsAndRootKeyWorks(t *testing.T) {
	const body = "SELECT 1;"
	entry := gcsTestEntry("1_ok.sql", body, 91)
	manifest := gcsTestManifest(t, entry)
	src := gcsTestSource(t, manifest, nil, nil)
	src.ManifestKey = "manifest.json"
	src.Client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/storage/v1/b/migration-bucket/o/manifest.json":
			return githubTestResponse(r, manifest), nil
		case "/storage/v1/b/migration-bucket/o/1_ok.sql":
			return githubTestResponse(r, body), nil
		default:
			return nil, errors.New("unexpected root object path")
		}
	})
	badFS := fstest.MapFS{"bad.sql": {Data: []byte("invalid")}}
	if _, err := Lint("sqlite", WithFS(badFS), WithGCSSource(context.Background(), src)); err != nil {
		t.Fatal(err)
	}
	if _, err := Lint("sqlite", WithGCSSource(context.Background(), src), WithFS(badFS)); err == nil {
		t.Fatal("WithFS did not replace GCS source")
	}
	// S3's original schema must continue rejecting GCS generation fields.
	s3Source := s3TestSource(t, manifest, nil)
	if _, err := Lint("sqlite", WithS3Source(context.Background(), s3Source)); err == nil {
		t.Fatal("shared decoder changed S3's three-field schema")
	}
}

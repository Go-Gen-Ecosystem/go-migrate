// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type s3GetObjectFunc func(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error)

func (f s3GetObjectFunc) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	return f(ctx, in, opts...)
}

func s3TestOutput(body string) *s3.GetObjectOutput {
	return &s3.GetObjectOutput{Body: io.NopCloser(strings.NewReader(body)), ContentLength: aws.Int64(int64(len(body)))}
}

// Fixtures create no local services or files and make no external requests.
func s3TestSource(t *testing.T, manifest string, bodies map[string]string) S3Source {
	t.Helper()
	return S3Source{Bucket: "migration-bucket", ManifestKey: "release/migrations.json", ManifestSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(manifest))),
		Client: s3GetObjectFunc(func(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
			if aws.ToString(in.Bucket) != "migration-bucket" {
				t.Error("unexpected bucket")
			}
			if aws.ToString(in.Key) == "release/migrations.json" {
				return s3TestOutput(manifest), nil
			}
			body, ok := bodies[aws.ToString(in.Key)]
			if !ok {
				return nil, errors.New("unexpected object")
			}
			return s3TestOutput(body), nil
		})}
}

func s3TestManifest(t *testing.T, entries ...RemoteFile) string {
	t.Helper()
	data, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestS3SourceMatchesLocalCatalogAndExecution(t *testing.T) {
	ctx := context.Background()
	localFS := fstest.MapFS{
		"2_first.sql":             {Data: []byte("-- +migrate Up\nCREATE TABLE s3_items (id INTEGER);\n-- +migrate Down\nDROP TABLE s3_items;")},
		"nested/10_next.up.sql":   {Data: []byte("INSERT INTO s3_items VALUES (10);")},
		"nested/10_next.down.sql": {Data: []byte("DELETE FROM s3_items WHERE id = 10;")},
		"afterMigrate.sql":        {Data: []byte("INSERT INTO s3_items VALUES (20);")},
	}
	entries := make([]RemoteFile, 0, len(localFS))
	bodies := make(map[string]string)
	for name, file := range localFS {
		entries = append(entries, remoteTestEntry(name, string(file.Data)))
		bodies["release/"+name] = string(file.Data)
	}
	src := s3TestSource(t, s3TestManifest(t, entries...), bodies)
	base := src.Client
	var requests atomic.Int32
	src.Client = s3GetObjectFunc(func(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
		requests.Add(1)
		return base.GetObject(ctx, in, opts...)
	})
	db := openDB(t)
	local := newM(t, db, localFS)
	remote, err := New(db, "sqlite", WithS3Source(ctx, src))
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
		t.Fatalf("plan differs: %v / %v, %s / %s: %v", rp, lp, rid, lid, err)
	}
	if _, err := remote.Up(ctx); err != nil {
		t.Fatal(err)
	}
	var sum int
	if err := db.QueryRow("SELECT SUM(id) FROM s3_items").Scan(&sum); err != nil || sum != 30 {
		t.Fatalf("migration/callback execution = %d, %v", sum, err)
	}
	if requests.Load() != int32(1+len(entries)) {
		t.Fatalf("requests=%d, want one manifest and one per SQL", requests.Load())
	}
	a, err := Lint("sqlite", WithS3Source(ctx, src))
	if err != nil {
		t.Fatal(err)
	}
	b, err := Lint("sqlite", WithFS(localFS))
	if err != nil || !reflect.DeepEqual(a, b) {
		t.Fatalf("lint differs: %v / %v: %v", a, b, err)
	}
}

func TestS3SourceAcceptsActualSDKClientAndIdentityBytes(t *testing.T) {
	const body = "SELECT 1;"
	manifest := s3TestManifest(t, remoteTestEntry("1_ok.sql", body))
	src := s3TestSource(t, manifest, nil)
	var requests atomic.Int32
	src.Client = s3.New(s3.Options{Region: "us-east-1", Credentials: aws.AnonymousCredentials{}, HTTPClient: &http.Client{
		Transport: githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			requests.Add(1)
			if r.Method != http.MethodGet || r.URL.Scheme != "https" || r.URL.Host != "migration-bucket.s3.us-east-1.amazonaws.com" || r.Header.Get("Accept-Encoding") != "identity" {
				t.Errorf("SDK request did not retain safe stored bytes: method=%s host=%s encoding=%s", r.Method, r.URL.Host, r.Header.Get("Accept-Encoding"))
			}
			var data string
			switch r.URL.Path {
			case "/release/migrations.json":
				data = manifest
			case "/release/1_ok.sql":
				data = body
			default:
				return nil, errors.New("unexpected request path")
			}
			resp := githubTestResponse(r, data)
			resp.Header.Set("Content-Length", fmt.Sprint(len(data)))
			return resp, nil
		}),
	}})
	if _, err := Lint("sqlite", WithS3Source(context.Background(), src)); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 2 {
		t.Fatalf("SDK requests=%d", requests.Load())
	}
}

func TestS3SourceValidatesBeforeRequests(t *testing.T) {
	manifest := s3TestManifest(t, remoteTestEntry("1_ok.sql", "SELECT 1;"))
	base := s3TestSource(t, manifest, nil)
	for name, mutate := range map[string]func(*S3Source){
		"bucket URL":     func(s *S3Source) { s.Bucket = "s3://migration-bucket" },
		"empty bucket":   func(s *S3Source) { s.Bucket = "" },
		"key traversal":  func(s *S3Source) { s.ManifestKey = "release/../manifest.json" },
		"key absolute":   func(s *S3Source) { s.ManifestKey = "/manifest.json" },
		"key escape":     func(s *S3Source) { s.ManifestKey = "manifest%2fsecret.json" },
		"key hidden":     func(s *S3Source) { s.ManifestKey = ".hidden/manifest.json" },
		"key overlong":   func(s *S3Source) { s.ManifestKey = strings.Repeat("a", 1025) },
		"missing digest": func(s *S3Source) { s.ManifestSHA256 = "" },
		"invalid digest": func(s *S3Source) { s.ManifestSHA256 = strings.Repeat("z", 64) },
	} {
		t.Run(name, func(t *testing.T) {
			src := base
			mutate(&src)
			src.Client = s3GetObjectFunc(func(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
				t.Error("invalid source requested an object")
				return nil, errors.New("unexpected")
			})
			if _, err := Lint("sqlite", WithS3Source(context.Background(), src)); err == nil {
				t.Fatal("invalid source accepted")
			}
		})
	}
	if _, err := Lint("sqlite", WithS3Source(nil, base)); err == nil { //nolint:staticcheck // Exercise nil rejection.
		t.Fatal("nil context accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Lint("sqlite", WithS3Source(ctx, base)); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled context = %v", err)
	}
}

func TestS3SourceRejectsIncompleteManifestBeforeSQLRequests(t *testing.T) {
	valid := remoteTestEntry("1_ok.sql", "SELECT 1;")
	for name, manifest := range map[string]string{
		"empty": `[]`, "null": `null`, "object": `{}`, "truncated": `[{`, "trailing": `[] []`,
		"missing size":    `[{"path":"1_ok.sql","sha256":"` + valid.SHA256 + `"}]`,
		"null size":       `[{"path":"1_ok.sql","size":null,"sha256":"` + valid.SHA256 + `"}]`,
		"duplicate field": `[{"path":"1_ok.sql","path":"2_ok.sql","size":9,"sha256":"` + valid.SHA256 + `"}]`,
		"case duplicate":  `[{"path":"1_ok.sql","Path":"2_ok.sql","size":9,"sha256":"` + valid.SHA256 + `"}]`,
		"unknown field":   `[{"path":"1_ok.sql","size":9,"sha256":"` + valid.SHA256 + `","extra":true}]`,
		"traversal":       s3TestManifest(t, remoteTestEntry("../1_bad.sql", "SELECT 1;")),
		"hidden":          s3TestManifest(t, remoteTestEntry(".hidden/1_bad.sql", "SELECT 1;")),
		"non SQL":         s3TestManifest(t, remoteTestEntry("1_bad.txt", "SELECT 1;")),
		"duplicate path":  s3TestManifest(t, valid, valid),
		"negative":        s3TestManifest(t, RemoteFile{Path: valid.Path, Size: -1, SHA256: valid.SHA256}),
		"byte cap":        s3TestManifest(t, RemoteFile{Path: valid.Path, Size: remoteDefaultMaxBytes + 1, SHA256: valid.SHA256}),
		"overflow":        s3TestManifest(t, RemoteFile{Path: valid.Path, Size: math.MaxInt64, SHA256: valid.SHA256}),
		"bad hash":        s3TestManifest(t, RemoteFile{Path: valid.Path, Size: valid.Size, SHA256: "bad"}),
		"key overlong":    s3TestManifest(t, remoteTestEntry(strings.Repeat("a", 1024)+".sql", "SELECT 1;")),
	} {
		t.Run(name, func(t *testing.T) {
			src := s3TestSource(t, manifest, nil)
			base := src.Client
			var requests atomic.Int32
			src.Client = s3GetObjectFunc(func(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
				requests.Add(1)
				return base.GetObject(ctx, in, opts...)
			})
			if _, err := Lint("sqlite", WithS3Source(context.Background(), src)); err == nil {
				t.Fatal("incomplete or unsafe manifest accepted")
			}
			if requests.Load() != 1 {
				t.Fatalf("manifest preflight made %d requests, want 1", requests.Load())
			}
		})
	}
	entries := make([]RemoteFile, remoteMaxFiles+1)
	for i := range entries {
		entries[i] = remoteTestEntry(fmt.Sprintf("%d_ok.sql", i), "")
	}
	if _, err := Lint("sqlite", WithS3Source(context.Background(), s3TestSource(t, s3TestManifest(t, entries...), nil))); err == nil {
		t.Fatal("file cap not enforced")
	}
}

func TestS3SourceVerifiesManifestBeforeDecode(t *testing.T) {
	manifest := s3TestManifest(t, remoteTestEntry("1_ok.sql", "SELECT 1;"))
	for _, unknownLength := range []bool{false, true} {
		for name, output := range map[string]*s3.GetObjectOutput{
			"changed":   s3TestOutput(manifest + " "),
			"truncated": s3TestOutput(manifest[:len(manifest)-1]),
			"oversized": s3TestOutput(strings.Repeat(" ", s3MaxManifestBytes+1)),
		} {
			t.Run(fmt.Sprintf("%s/unknown=%v", name, unknownLength), func(t *testing.T) {
				src := s3TestSource(t, manifest, nil)
				if unknownLength {
					output.ContentLength = nil
				}
				src.Client = s3GetObjectFunc(func(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
					return output, nil
				})
				if _, err := Lint("sqlite", WithS3Source(context.Background(), src)); err == nil {
					t.Fatal("unapproved manifest bytes accepted")
				}
			})
		}
	}
}

func TestS3SourceVerifiesSQLExactBytesAndSanitizesErrors(t *testing.T) {
	const body = "SELECT 1;"
	manifest := s3TestManifest(t, remoteTestEntry("1_ok.sql", body))
	for _, unknownLength := range []bool{false, true} {
		for name, served := range map[string]string{"changed": "SELECT 2;", "short": "SELECT", "long": body + " extra"} {
			t.Run(fmt.Sprintf("%s/unknown=%v", name, unknownLength), func(t *testing.T) {
				src := s3TestSource(t, manifest, map[string]string{"release/1_ok.sql": served})
				base := src.Client
				src.Client = s3GetObjectFunc(func(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
					out, err := base.GetObject(ctx, in, opts...)
					if unknownLength && out != nil {
						out.ContentLength = nil
					}
					return out, err
				})
				if _, err := Lint("sqlite", WithS3Source(context.Background(), src)); err == nil || !strings.Contains(err.Error(), "1_ok.sql") {
					t.Fatalf("unverified SQL accepted: %v", err)
				}
			})
		}
	}
	const secret = "secret-should-not-appear"
	src := s3TestSource(t, manifest, nil)
	src.Client = s3GetObjectFunc(func(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
		return nil, errors.New(secret)
	})
	if _, err := Lint("sqlite", WithS3Source(context.Background(), src)); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("SDK error not sanitized: %v", err)
	}
}

func TestS3SourceConcurrentDownloadsAreSortedBoundedAndJoined(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var entries []RemoteFile
	bodies := make(map[string]string)
	for i := 8; i >= 1; i-- {
		name := fmt.Sprintf("%d_ok.sql", i)
		body := fmt.Sprintf("SELECT %d;", i)
		entries = append(entries, remoteTestEntry(name, body))
		bodies["release/"+name] = body
	}
	src := s3TestSource(t, s3TestManifest(t, entries...), bodies)
	base := src.Client
	started := make(chan struct{}, 4)
	releaseFirst := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(releaseFirst) }) }
	defer unblock()
	var active, maxActive, attempts, canceled atomic.Int32
	src.Client = s3GetObjectFunc(func(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
		if aws.ToString(in.Key) == src.ManifestKey {
			return base.GetObject(ctx, in, opts...)
		}
		n := active.Add(1)
		attempts.Add(1)
		defer active.Add(-1)
		for old := maxActive.Load(); n > old && !maxActive.CompareAndSwap(old, n); old = maxActive.Load() {
		}
		started <- struct{}{}
		if aws.ToString(in.Key) == "release/1_ok.sql" {
			select {
			case <-releaseFirst:
				return s3TestOutput("SELECT 9;"), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		<-ctx.Done()
		canceled.Add(1)
		return nil, ctx.Err()
	})
	done := make(chan error, 1)
	go func() { _, err := Lint("sqlite", WithS3Source(ctx, src)); done <- err }()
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
		t.Fatalf("first ordered error missing: %v", err)
	}
	// The freed slot may start one more download before the parser rejects
	// the first result. Every started request except that first one must cancel.
	if active.Load() != 0 || maxActive.Load() != 4 || canceled.Load() != attempts.Load()-1 {
		t.Fatalf("join/bound/cancellation: active=%d max=%d attempts=%d canceled=%d", active.Load(), maxActive.Load(), attempts.Load(), canceled.Load())
	}
}

func TestS3SourceLastSourceWinsAndRootKeyWorks(t *testing.T) {
	const body = "SELECT 1;"
	src := s3TestSource(t, s3TestManifest(t, remoteTestEntry("1_ok.sql", body)), nil)
	// Canonical lowercase JSON and json.Marshal([]RemoteFile) both work.
	manifest := `[{"path":"1_ok.sql","size":9,"sha256":"` + remoteTestEntry("1_ok.sql", body).SHA256 + `"}]`
	src.ManifestSHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte(manifest)))
	src.ManifestKey = "migrations.json"
	src.Client = s3GetObjectFunc(func(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
		switch aws.ToString(in.Key) {
		case "migrations.json":
			return s3TestOutput(manifest), nil
		case "1_ok.sql":
			return s3TestOutput(body), nil
		default:
			t.Error("root manifest used a parent prefix")
			return nil, errors.New("unexpected")
		}
	})
	badFS := fstest.MapFS{"bad.sql": {Data: []byte("invalid")}}
	if _, err := Lint("sqlite", WithFS(badFS), WithS3Source(context.Background(), src)); err != nil {
		t.Fatal(err)
	}
	if _, err := Lint("sqlite", WithS3Source(context.Background(), src), WithFS(badFS)); err == nil {
		t.Fatal("WithFS did not replace S3 source")
	}
	zeroManifest := s3TestManifest(t, remoteTestEntry("1_empty.sql", ""))
	if _, err := Lint("sqlite", WithS3Source(context.Background(), s3TestSource(t, zeroManifest, map[string]string{"release/1_empty.sql": ""}))); !errors.Is(err, ErrEmptyUp) {
		t.Fatalf("verified zero-byte SQL did not reach the normal SQL parser: %v", err)
	}
}

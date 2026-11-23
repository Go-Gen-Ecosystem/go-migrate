// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

import (
	"context"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

const (
	githubTestCommit = "1111111111111111111111111111111111111111"
	githubTestTree   = "2222222222222222222222222222222222222222"
)

type githubRoundTripFunc func(*http.Request) (*http.Response, error)

func (f githubRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func githubTestResponse(r *http.Request, body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Header: make(http.Header), Request: r}
}

func githubTestBlob(name, body string) githubTreeEntry {
	size := int64(len(body))
	return githubTreeEntry{Path: name, Mode: "100644", Type: "blob", Size: &size, SHA: fmt.Sprintf("%x", sha1.Sum([]byte(fmt.Sprintf("blob %d\x00%s", len(body), body))))}
}

func githubTestDir(name string) githubTreeEntry {
	return githubTreeEntry{Path: name, Mode: "040000", Type: "tree", SHA: githubTestTree}
}

// No local servers, files or external network are used by these fixtures.
func githubTestSource(t *testing.T, dir, token string, entries []githubTreeEntry, bodies map[string]string) GitHubSource {
	t.Helper()
	tree, err := json.Marshal(map[string]any{"sha": githubTestTree, "truncated": false, "tree": entries})
	if err != nil {
		t.Fatal(err)
	}
	return GitHubSource{Owner: "owner", Repository: "repo", Commit: githubTestCommit, Dir: dir, Token: token,
		Client: &http.Client{Transport: githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Scheme != "https" || r.URL.Host != "api.github.com" || r.URL.User != nil || r.Method != http.MethodGet {
				t.Errorf("unsafe request target: %s", r.URL)
			}
			wantAuth := ""
			if token != "" {
				wantAuth = "Bearer " + token
			}
			if r.Header.Get("Authorization") != wantAuth || r.Header.Get("Accept-Encoding") != "identity" || r.Header.Get("X-GitHub-Api-Version") != "2022-11-28" {
				t.Error("missing or unexpected request headers")
			}
			base := "/repos/owner/repo/git/"
			switch r.URL.Path {
			case base + "commits/" + githubTestCommit:
				if r.Header.Get("Accept") != "application/vnd.github+json" || r.URL.RawQuery != "" {
					t.Error("unexpected commit request")
				}
				return githubTestResponse(r, `{"sha":"`+githubTestCommit+`","tree":{"sha":"`+githubTestTree+`"}}`), nil
			case base + "trees/" + githubTestTree:
				if r.Header.Get("Accept") != "application/vnd.github+json" || r.URL.RawQuery != "recursive=1" {
					t.Error("unexpected tree request")
				}
				return githubTestResponse(r, string(tree)), nil
			default:
				sha, ok := strings.CutPrefix(r.URL.Path, base+"blobs/")
				body, exists := bodies[sha]
				if !ok || !exists || r.Header.Get("Accept") != "application/vnd.github.raw+json" || r.URL.RawQuery != "" {
					return nil, errors.New("unexpected blob request")
				}
				return githubTestResponse(r, body), nil
			}
		})}}
}

func TestGitHubSourceMatchesLocalCatalogAndExecution(t *testing.T) {
	ctx := context.Background()
	localFS := fstest.MapFS{
		"2_first.sql":             {Data: []byte("-- +migrate Up\nCREATE TABLE github_items (id INTEGER);\n-- +migrate Down\nDROP TABLE github_items;")},
		"nested/10_next.up.sql":   {Data: []byte("INSERT INTO github_items VALUES (10);")},
		"nested/10_next.down.sql": {Data: []byte("DELETE FROM github_items WHERE id = 10;")},
		"afterMigrate.sql":        {Data: []byte("INSERT INTO github_items VALUES (20);")},
	}
	for _, token := range []string{"", "explicit-private-token"} {
		t.Run(fmt.Sprintf("private=%t", token != ""), func(t *testing.T) {
			entries := make([]githubTreeEntry, 0, 6+len(localFS))
			entries = append(entries, githubTestDir("migrations"), githubTestDir("migrations/nested"),
				githubTestDir("migrations/.hidden"), githubTestBlob("README.md", "outside"),
				githubTestBlob("migrations/.hidden/bad.sql", "invalid"), githubTreeEntry{Path: "unrelated/question?.txt"})
			bodies := make(map[string]string)
			for name, file := range localFS {
				entry := githubTestBlob("migrations/"+name, string(file.Data))
				entries = append(entries, entry)
				bodies[entry.SHA] = string(file.Data)
			}
			src := githubTestSource(t, "migrations", token, entries, bodies)
			db := openDB(t)
			local := newM(t, db, localFS)
			remote, err := New(db, "sqlite", WithGitHubSource(ctx, src))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(remote.Migrations(), local.Migrations()) {
				t.Fatalf("catalog differs: remote=%+v local=%+v", remote.Migrations(), local.Migrations())
			}
			rp, rid, err := remote.PlanWithID(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			lp, lid, err := local.PlanWithID(ctx, "")
			if err != nil || !reflect.DeepEqual(rp, lp) || rid != lid {
				t.Fatalf("plan differs: %v %v %s %s %v", rp, lp, rid, lid, err)
			}
			// Freeze the network after construction: execution uses the catalog.
			src.Client.Transport = githubRoundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Error("network used during execution")
				return nil, errors.New("offline")
			})
			if _, err := remote.Up(ctx); err != nil {
				t.Fatal(err)
			}
			var sum int
			if err := db.QueryRow("SELECT SUM(id) FROM github_items").Scan(&sum); err != nil || sum != 30 {
				t.Fatalf("migration/callback execution: sum=%d err=%v", sum, err)
			}
			src = githubTestSource(t, "migrations", token, entries, bodies)
			a, err := Lint("sqlite", WithGitHubSource(ctx, src))
			if err != nil {
				t.Fatal(err)
			}
			b, err := Lint("sqlite", WithFS(localFS))
			if err != nil || !reflect.DeepEqual(a, b) {
				t.Fatalf("lint differs: %v %v %v", a, b, err)
			}
		})
	}
}

func TestGitHubSourceValidatesBeforeNetwork(t *testing.T) {
	base := GitHubSource{Owner: "owner", Repository: "repo", Commit: githubTestCommit}
	for name, mutate := range map[string]func(*GitHubSource){
		"owner URL":            func(s *GitHubSource) { s.Owner = "https://elsewhere" },
		"owner escape":         func(s *GitHubSource) { s.Owner = "owner%2fother" },
		"repository traversal": func(s *GitHubSource) { s.Repository = ".." },
		"repository query":     func(s *GitHubSource) { s.Repository = "repo?token=secret" },
		"branch":               func(s *GitHubSource) { s.Commit = "main" },
		"short SHA":            func(s *GitHubSource) { s.Commit = githubTestCommit[:39] },
		"nonhex SHA":           func(s *GitHubSource) { s.Commit = strings.Repeat("z", 40) },
		"absolute dir":         func(s *GitHubSource) { s.Dir = "/migrations" },
		"traversal dir":        func(s *GitHubSource) { s.Dir = "migrations/../other" },
		"hidden dir":           func(s *GitHubSource) { s.Dir = ".migrations" },
		"encoded dir":          func(s *GitHubSource) { s.Dir = "migrations%2fother" },
		"token newline":        func(s *GitHubSource) { s.Token = "secret\nheader" },
	} {
		t.Run(name, func(t *testing.T) {
			src := base
			mutate(&src)
			src.Client = &http.Client{Transport: githubRoundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Error("validation made a request")
				return nil, errors.New("unexpected")
			})}
			if _, err := Lint("sqlite", WithGitHubSource(context.Background(), src)); err == nil {
				t.Fatal("invalid source accepted")
			}
		})
	}
	if _, err := Lint("sqlite", WithGitHubSource(nil, base)); err == nil { //nolint:staticcheck // Exercise the documented nil-context rejection.
		t.Fatal("nil context accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Lint("sqlite", WithGitHubSource(ctx, base)); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled context: %v", err)
	}
}

func TestGitHubSourceRejectsUnpinnedOrIncompleteMetadata(t *testing.T) {
	goodCommit := `{"sha":"` + githubTestCommit + `","tree":{"sha":"` + githubTestTree + `"}}`
	goodTree := `{"sha":"` + githubTestTree + `","truncated":false,"tree":[]}`
	for name, response := range map[string]struct{ commit, tree string }{
		"wrong commit":      {`{"sha":"` + githubTestTree + `","tree":{"sha":"` + githubTestTree + `"}}`, goodTree},
		"missing commit":    {`{"tree":{"sha":"` + githubTestTree + `"}}`, goodTree},
		"invalid tree SHA":  {`{"sha":"` + githubTestCommit + `","tree":{"sha":"main"}}`, goodTree},
		"wrong tree":        {goodCommit, `{"sha":"` + githubTestCommit + `","truncated":false,"tree":[]}`},
		"truncated tree":    {goodCommit, `{"sha":"` + githubTestTree + `","truncated":true,"tree":[]}`},
		"missing truncated": {goodCommit, `{"sha":"` + githubTestTree + `","tree":[]}`},
		"missing entries":   {goodCommit, `{"sha":"` + githubTestTree + `","truncated":false}`},
		"malformed JSON":    {goodCommit, `{"sha": secret`},
	} {
		t.Run(name, func(t *testing.T) {
			src := GitHubSource{Owner: "owner", Repository: "repo", Commit: githubTestCommit, Client: &http.Client{Transport: githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if strings.Contains(r.URL.Path, "/commits/") {
					return githubTestResponse(r, response.commit), nil
				}
				return githubTestResponse(r, response.tree), nil
			})}}
			if _, err := Lint("sqlite", WithGitHubSource(context.Background(), src)); err == nil || strings.Contains(err.Error(), "secret") {
				t.Fatalf("metadata accepted or leaked response text: %v", err)
			}
		})
	}
}

func TestGitHubSourceRejectsUnsafeTreeAndLimits(t *testing.T) {
	valid := githubTestBlob("1_ok.sql", "SELECT 1;")
	for name, tree := range map[string][]githubTreeEntry{
		"unsafe path":    {githubTestBlob("../1_bad.sql", "SELECT 1;")},
		"encoded path":   {githubTestBlob("1%2fbad.sql", "SELECT 1;")},
		"duplicate":      {valid, valid},
		"missing parent": {githubTestBlob("nested/1_ok.sql", "SELECT 1;")},
		"symlink":        {{Path: "1_link.sql", Type: "blob", Mode: "120000", SHA: valid.SHA, Size: valid.Size}},
		"gitlink":        {{Path: "nested", Type: "commit", Mode: "160000", SHA: githubTestCommit}},
		"unknown mode":   {{Path: "1_ok.sql", Type: "blob", Mode: "100664", SHA: valid.SHA, Size: valid.Size}},
		"missing size":   {{Path: "1_ok.sql", Type: "blob", Mode: "100644", SHA: valid.SHA}},
		"invalid SHA":    {{Path: "1_ok.sql", Type: "blob", Mode: "100644", SHA: "main", Size: valid.Size}},
	} {
		t.Run(name, func(t *testing.T) {
			src := githubTestSource(t, "", "", tree, nil)
			if _, err := Lint("sqlite", WithGitHubSource(context.Background(), src)); err == nil {
				t.Fatal("unsafe tree accepted")
			}
		})
	}
	for _, size := range []int64{-1, remoteDefaultMaxBytes + 1} {
		e := valid
		e.Size = &size
		if _, err := (GitHubSource{}).selectEntries([]githubTreeEntry{e}); err == nil {
			t.Fatalf("invalid size accepted: %d", size)
		}
	}
	if _, err := (GitHubSource{}).selectEntries(make([]githubTreeEntry, maxGitTreeEntries+1)); err == nil {
		t.Fatal("tree entry count limit not enforced")
	}
	var oversized githubTreeResponse
	if err := json.Unmarshal([]byte(`{"tree":[`+strings.Repeat(`{},`, maxGitTreeEntries)+`{}]}`), &oversized); err == nil || len(oversized.Tree) > maxGitTreeEntries {
		t.Fatal("tree JSON decoder did not enforce record cap before allocation")
	}
	entries := make([]githubTreeEntry, remoteMaxFiles+1)
	zero := int64(0)
	for i := range entries {
		entries[i] = githubTestBlob(fmt.Sprintf("%d_ok.sql", i), "")
		entries[i].Size = &zero
	}
	if _, err := (GitHubSource{}).selectEntries(entries); err == nil {
		t.Fatal("SQL file count limit not enforced")
	}
	src := githubTestSource(t, "missing", "", []githubTreeEntry{valid}, nil)
	if _, err := Lint("sqlite", WithGitHubSource(context.Background(), src)); err == nil {
		t.Fatal("missing directory accepted")
	}
}

func TestGitHubSourceVerifiesBlobBytes(t *testing.T) {
	entry := githubTestBlob("1_ok.sql", "SELECT 1;")
	for name, body := range map[string]string{"wrong SHA": "SELECT 2;", "short": "SELECT", "long": "SELECT 1; extra"} {
		t.Run(name, func(t *testing.T) {
			src := githubTestSource(t, "", "", []githubTreeEntry{entry}, map[string]string{entry.SHA: body})
			if _, err := Lint("sqlite", WithGitHubSource(context.Background(), src)); err == nil {
				t.Fatal("unverified blob accepted")
			}
			// Exercise chunked bodies as well as Content-Length mismatches.
			base := src.Client.Transport
			src.Client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				resp, err := base.RoundTrip(r)
				if resp != nil {
					resp.ContentLength = -1
				}
				return resp, err
			})
			if _, err := Lint("sqlite", WithGitHubSource(context.Background(), src)); err == nil {
				t.Fatal("unverified chunked blob accepted")
			}
		})
	}
}

func TestGitHubSourceRefusesRedirectAndSanitizesErrors(t *testing.T) {
	const secret = "private-token-should-never-appear"
	var calls atomic.Int32
	client := &http.Client{Transport: githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		resp := githubTestResponse(r, secret)
		resp.StatusCode = http.StatusFound
		resp.Header.Set("Location", "https://elsewhere.invalid/?token="+secret)
		return resp, nil
	})}
	var redirectCalls int
	client.CheckRedirect = func(*http.Request, []*http.Request) error { redirectCalls++; return nil }
	src := GitHubSource{Owner: "owner", Repository: "repo", Commit: githubTestCommit, Token: secret, Client: client}
	_, err := Lint("sqlite", WithGitHubSource(context.Background(), src))
	if err == nil || !strings.Contains(err.Error(), "302") || strings.Contains(err.Error(), secret) || calls.Load() != 1 || redirectCalls != 0 {
		t.Fatalf("redirect safety failed: %v calls=%d policy=%d", err, calls.Load(), redirectCalls)
	}
	_ = client.CheckRedirect(nil, nil)
	if redirectCalls != 1 {
		t.Fatal("caller's client was modified")
	}
	for name, transport := range map[string]http.RoundTripper{
		"transport": githubRoundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New(secret) }),
		"JSON":      githubRoundTripFunc(func(r *http.Request) (*http.Response, error) { return githubTestResponse(r, secret), nil }),
		"oversized metadata": githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			resp := githubTestResponse(r, secret)
			resp.ContentLength = maxGitTreeBytes + 1
			return resp, nil
		}),
	} {
		t.Run(name, func(t *testing.T) {
			src.Client = &http.Client{Transport: transport}
			_, err := Lint("sqlite", WithGitHubSource(context.Background(), src))
			if err == nil || strings.Contains(err.Error(), secret) {
				t.Fatalf("error leaked secret or missing: %v", err)
			}
		})
	}
}

func TestGitHubSourceConcurrentDownloadsAreSortedBoundedAndJoined(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var entries []githubTreeEntry
	bodies := map[string]string{}
	for i := 8; i >= 1; i-- {
		body := fmt.Sprintf("SELECT %d;", i)
		entry := githubTestBlob(fmt.Sprintf("%d_ok.sql", i), body)
		entries = append(entries, entry)
		bodies[entry.SHA] = body
	}
	src := githubTestSource(t, "", "", entries, bodies)
	base := src.Client.Transport
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	var active, maxActive atomic.Int32
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	src.Client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "/blobs/") {
			n := active.Add(1)
			defer active.Add(-1)
			for old := maxActive.Load(); n > old && !maxActive.CompareAndSwap(old, n); old = maxActive.Load() {
			}
			started <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		return base.RoundTrip(r)
	})
	var visited []string
	stop := errors.New("stop visitor")
	done := make(chan error, 1)
	go func() {
		done <- src.walk(ctx, func(name string, data []byte, err error) error {
			visited = append(visited, name)
			if err != nil || string(data) != "SELECT 1;" {
				return fmt.Errorf("unexpected first result: %s %v", data, err)
			}
			return stop
		})
	}()
	for i := 0; i < 4; i++ {
		select {
		case <-started:
		case <-ctx.Done():
			unblock()
			t.Fatalf("four downloads did not overlap: %v", <-done)
		}
	}
	unblock()
	if err := <-done; !errors.Is(err, stop) {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(visited, []string{"1_ok.sql"}) || maxActive.Load() != 4 || active.Load() != 0 {
		t.Fatalf("ordering/bound/join: visited=%v max=%d active=%d", visited, maxActive.Load(), active.Load())
	}
}

func TestGitHubSourceVerificationFailureCancelsAndJoinsRequests(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var entries []githubTreeEntry
	bodies := make(map[string]string)
	for i := 1; i <= 4; i++ {
		body := fmt.Sprintf("SELECT %d;", i)
		entry := githubTestBlob(fmt.Sprintf("%d_ok.sql", i), body)
		entries = append(entries, entry)
		bodies[entry.SHA] = body
	}
	src := githubTestSource(t, "", "", entries, bodies)
	base := src.Client.Transport
	started := make(chan struct{}, 4)
	releaseFirst := make(chan struct{})
	var active, canceled atomic.Int32
	src.Client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if !strings.Contains(r.URL.Path, "/blobs/") {
			return base.RoundTrip(r)
		}
		active.Add(1)
		defer active.Add(-1)
		started <- struct{}{}
		if strings.HasSuffix(r.URL.Path, entries[0].SHA) {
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
	go func() { _, err := Lint("sqlite", WithGitHubSource(ctx, src)); done <- err }()
	for i := 0; i < 4; i++ {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatalf("downloads did not start: %v", <-done)
		}
	}
	close(releaseFirst)
	if err := <-done; err == nil || !strings.Contains(err.Error(), "Git blob SHA") {
		t.Fatalf("expected blob verification error: %v", err)
	}
	if active.Load() != 0 || canceled.Load() != 3 {
		t.Fatalf("started requests not canceled and joined: active=%d canceled=%d", active.Load(), canceled.Load())
	}
}

func TestGitHubSourceLastSourceWinsAndRootWorks(t *testing.T) {
	entry := githubTestBlob("1_ok.sql", "SELECT 1;")
	src := githubTestSource(t, "", "", []githubTreeEntry{entry}, map[string]string{entry.SHA: "SELECT 1;"})
	badFS := fstest.MapFS{"bad.sql": {Data: []byte("invalid")}}
	if _, err := Lint("sqlite", WithFS(badFS), WithGitHubSource(context.Background(), src)); err != nil {
		t.Fatal(err)
	}
	if _, err := Lint("sqlite", WithGitHubSource(context.Background(), src), WithFS(badFS)); err == nil {
		t.Fatal("WithFS did not replace GitHub source")
	}
	// Root commits may contain no SQL, including an empty Git tree.
	src = githubTestSource(t, "", "", []githubTreeEntry{}, nil)
	if _, err := Lint("sqlite", WithGitHubSource(context.Background(), src)); err != nil {
		t.Fatal(err)
	}
}

func TestGitHubEnterpriseSourceUsesConfiguredHTTPSOriginAndPrefix(t *testing.T) {
	for _, tc := range []struct{ instance, host, apiPath string }{
		{"https://ghes.example.test", "ghes.example.test", "/api/v3"},
		{"https://ghes.example.test:8443/install/", "ghes.example.test:8443", "/install/api/v3"},
	} {
		t.Run(tc.instance, func(t *testing.T) {
			const body = "CREATE TABLE enterprise_items (id INTEGER);"
			const token = "explicit-enterprise-token"
			entry := githubTestBlob("migrations/1_enterprise.sql", body)
			tree, err := json.Marshal(map[string]any{"sha": githubTestTree, "truncated": false, "tree": []githubTreeEntry{githubTestDir("migrations"), entry}})
			if err != nil {
				t.Fatal(err)
			}
			var requests atomic.Int32
			src := GitHubSource{Owner: "owner", Repository: "repo", Commit: githubTestCommit, Dir: "migrations", Token: token, EnterpriseURL: tc.instance,
				Client: &http.Client{Transport: githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					requests.Add(1)
					if r.URL.Scheme != "https" || r.URL.Host != tc.host || r.URL.User != nil || r.Method != http.MethodGet {
						t.Error("request left the configured HTTPS instance")
					}
					if r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("Accept-Encoding") != "identity" || r.Header.Get("X-GitHub-Api-Version") != "2022-11-28" {
						t.Error("enterprise request lost authentication or stored-byte API headers")
					}
					base := tc.apiPath + "/repos/owner/repo/git/"
					switch r.URL.Path {
					case base + "commits/" + githubTestCommit:
						if r.URL.RawQuery != "" || r.Header.Get("Accept") != "application/vnd.github+json" {
							t.Error("unexpected enterprise commit request")
						}
						// API-returned URLs must never change the selected origin.
						return githubTestResponse(r, `{"sha":"`+githubTestCommit+`","tree":{"sha":"`+githubTestTree+`","url":"https://elsewhere.invalid/tree"}}`), nil
					case base + "trees/" + githubTestTree:
						if r.URL.RawQuery != "recursive=1" || r.Header.Get("Accept") != "application/vnd.github+json" {
							t.Error("unexpected enterprise tree request")
						}
						return githubTestResponse(r, string(tree)), nil
					case base + "blobs/" + entry.SHA:
						if r.URL.RawQuery != "" || r.Header.Get("Accept") != "application/vnd.github.raw+json" {
							t.Error("unexpected enterprise raw blob request")
						}
						return githubTestResponse(r, body), nil
					default:
						t.Error("enterprise API installation prefix or immutable object path changed")
						return nil, errors.New("unexpected endpoint")
					}
				})}}
			db := openDB(t)
			m, err := New(db, "sqlite", WithGitHubSource(context.Background(), src))
			if err != nil {
				t.Fatal(err)
			}
			if got := m.Migrations(); len(got) != 1 || got[0].Version != "1" {
				t.Fatalf("enterprise catalog = %v", got)
			}
			if _, err := m.Up(context.Background()); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("INSERT INTO enterprise_items VALUES (1)"); err != nil {
				t.Fatalf("enterprise migration did not execute: %v", err)
			}
			if requests.Load() != 3 {
				t.Fatalf("requests=%d, want immutable commit/tree/blob fetches only", requests.Load())
			}
			if _, err := Lint("sqlite", WithGitHubSource(context.Background(), src)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestGitHubEnterpriseSourceRejectsUnsafeInstanceBeforeNetwork(t *testing.T) {
	for _, instance := range []string{
		"http://ghes.example.test", "ghes.example.test", "https:///missing-host",
		"https://user:secret@ghes.example.test", "https://ghes.example.test?token=secret", "https://ghes.example.test?",
		"https://ghes.example.test#secret", "https://ghes.example.test/#", "https://ghes.example.test/install%2fnested",
		"https://ghes.example.test/install%5cnested", "https://ghes.example.test/install/../other", "https://ghes.example.test/.hidden",
		"https://ghes.example.test//install", "https://ghes.example.test/install/api/v3", "https://ghes.example.test/api/v3/",
	} {
		t.Run(instance, func(t *testing.T) {
			src := GitHubSource{Owner: "owner", Repository: "repo", Commit: githubTestCommit, EnterpriseURL: instance,
				Client: &http.Client{Transport: githubRoundTripFunc(func(*http.Request) (*http.Response, error) {
					t.Error("unsafe enterprise configuration performed a request")
					return nil, errors.New("unexpected request")
				})}}
			if _, err := Lint("sqlite", WithGitHubSource(context.Background(), src)); err == nil || strings.Contains(err.Error(), "secret") {
				t.Fatalf("unsafe instance accepted or input leaked: %v", err)
			}
		})
	}
}

func TestGitHubEnterpriseSourceRefusesCrossOriginRedirect(t *testing.T) {
	const token = "enterprise-token-should-never-appear"
	var requests, redirectCalls int
	client := &http.Client{Transport: githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		if r.URL.Scheme != "https" || r.URL.Host != "ghes.example.test" || r.URL.Path != "/install/api/v3/repos/owner/repo/git/commits/"+githubTestCommit || r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("enterprise token was sent outside its selected origin and installation prefix")
		}
		resp := githubTestResponse(r, token)
		resp.StatusCode = http.StatusFound
		resp.Header.Set("Location", "https://elsewhere.invalid/?token="+token)
		return resp, nil
	})}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { redirectCalls++; return nil }
	src := GitHubSource{Owner: "owner", Repository: "repo", Commit: githubTestCommit, EnterpriseURL: "https://ghes.example.test/install", Token: token, Client: client}
	_, err := Lint("sqlite", WithGitHubSource(context.Background(), src))
	if err == nil || !strings.Contains(err.Error(), "302") || strings.Contains(err.Error(), token) || requests != 1 || redirectCalls != 0 {
		t.Fatalf("enterprise redirect refusal failed: %v, requests=%d policy=%d", err, requests, redirectCalls)
	}
	_ = client.CheckRedirect(nil, nil)
	if redirectCalls != 1 {
		t.Fatal("caller's redirect policy was modified")
	}
}

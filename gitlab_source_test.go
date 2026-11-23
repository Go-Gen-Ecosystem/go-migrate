// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"path"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

func gitlabTestBlob(name, body string) gitlabTreeEntry {
	entry := githubTestBlob(name, body)
	return gitlabTreeEntry{ID: entry.SHA, Path: name, Type: "blob", Mode: "100644"}
}

func gitlabTestDir(name string) gitlabTreeEntry {
	return gitlabTreeEntry{ID: githubTestTree, Path: name, Type: "tree", Mode: "040000"}
}

func gitlabTestJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// No local services, files or external requests are used by these fixtures.
func gitlabTestSource(t *testing.T, dir, token string, tree []gitlabTreeEntry, bodies map[string]string) GitLabSource {
	t.Helper()
	src := GitLabSource{Project: "group/nested/project", Commit: githubTestCommit, Dir: dir, BaseURL: "https://gitlab.example.test/install", Token: token}
	src.Client = &http.Client{Transport: githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != "https" || r.URL.Host != "gitlab.example.test" || r.URL.User != nil || !strings.HasPrefix(r.URL.EscapedPath(), "/install/api/v4/projects/group%2Fnested%2Fproject/repository/") {
			t.Errorf("request escaped configured GitLab instance/project: %s", r.URL)
		}
		if r.Header.Get("PRIVATE-TOKEN") != token || r.Header.Get("Accept-Encoding") != "identity" {
			t.Error("missing or unexpected source headers")
		}
		prefix := "/install/api/v4/projects/group/nested/project/repository/"
		switch {
		case r.URL.Path == prefix+"commits/"+githubTestCommit:
			if r.Method != http.MethodGet || r.URL.RawQuery != "" {
				t.Error("unexpected commit request")
			}
			return githubTestResponse(r, `{"id":"`+githubTestCommit+`"}`), nil
		case r.URL.Path == prefix+"tree":
			q := r.URL.Query()
			if r.Method != http.MethodGet || q.Get("ref") != githubTestCommit || q.Get("per_page") != "100" || q.Get("pagination") != "keyset" {
				t.Error("tree query lost its pinned configuration")
			}
			selected := make([]gitlabTreeEntry, 0)
			for _, entry := range tree {
				if q.Get("recursive") == "true" {
					if q.Get("path") == "" || strings.HasPrefix(entry.Path, q.Get("path")+"/") {
						selected = append(selected, entry)
					}
				} else if path.Dir(entry.Path) == pathOrDot(q.Get("path")) {
					selected = append(selected, entry)
				}
			}
			return githubTestResponse(r, gitlabTestJSON(t, selected)), nil
		case strings.HasPrefix(r.URL.Path, prefix+"files/"):
			if r.Method != http.MethodHead || r.URL.Query().Get("ref") != githubTestCommit {
				t.Error("file metadata request is not pinned HEAD")
			}
			name := strings.TrimPrefix(r.URL.Path, prefix+"files/")
			body, ok := bodies[name]
			if !ok {
				return nil, errors.New("unexpected file metadata request")
			}
			resp := githubTestResponse(r, "")
			resp.Header.Set("X-Gitlab-Size", strconv.Itoa(len(body)))
			resp.Header.Set("X-Gitlab-Blob-Id", gitlabTestBlob(name, body).ID)
			return resp, nil
		case strings.HasPrefix(r.URL.Path, prefix+"blobs/") && strings.HasSuffix(r.URL.Path, "/raw"):
			if r.Method != http.MethodGet || r.URL.RawQuery != "" || r.Header.Get("Accept") != "application/octet-stream" {
				t.Error("unexpected raw blob request")
			}
			sha := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, prefix+"blobs/"), "/raw")
			for name, body := range bodies {
				if gitlabTestBlob(name, body).ID == sha {
					return githubTestResponse(r, body), nil
				}
			}
			return nil, errors.New("unexpected raw blob identity")
		default:
			return nil, errors.New("unexpected GitLab request")
		}
	})}
	return src
}

func TestGitLabSourceMatchesLocalCatalogAndExecution(t *testing.T) {
	ctx := context.Background()
	localFS := fstest.MapFS{
		"2_first.sql":             {Data: []byte("-- +migrate Up\nCREATE TABLE gitlab_items (id INTEGER);\n-- +migrate Down\nDROP TABLE gitlab_items;")},
		"nested/10_next.up.sql":   {Data: []byte("INSERT INTO gitlab_items VALUES (10);")},
		"nested/10_next.down.sql": {Data: []byte("DELETE FROM gitlab_items WHERE id = 10;")},
		"afterMigrate.sql":        {Data: []byte("INSERT INTO gitlab_items VALUES (20);")},
	}
	for _, token := range []string{"", "explicit-private-token"} {
		t.Run(fmt.Sprintf("private=%v", token != ""), func(t *testing.T) {
			tree := make([]gitlabTreeEntry, 0, 5+len(localFS))
			tree = append(tree, gitlabTestDir("migrations"), gitlabTestDir("migrations/nested"), gitlabTestDir("migrations/.hidden"), gitlabTestBlob("migrations/.hidden/ignored.sql", "invalid"), gitlabTestBlob("migrations/README.md", "ignored"))
			bodies := make(map[string]string)
			for name, file := range localFS {
				tree = append(tree, gitlabTestBlob("migrations/"+name, string(file.Data)))
				bodies["migrations/"+name] = string(file.Data)
			}
			src := gitlabTestSource(t, "migrations", token, tree, bodies)
			db := openDB(t)
			local := newM(t, db, localFS)
			remote, err := New(db, "sqlite", WithGitLabSource(ctx, src))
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
			src.Client.Transport = githubRoundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Error("execution fetched from network")
				return nil, errors.New("offline")
			})
			if _, err := remote.Up(ctx); err != nil {
				t.Fatal(err)
			}
			var sum int
			if err := db.QueryRow("SELECT SUM(id) FROM gitlab_items").Scan(&sum); err != nil || sum != 30 {
				t.Fatalf("migration/callback execution = %d, %v", sum, err)
			}
			src = gitlabTestSource(t, "migrations", token, tree, bodies)
			a, err := Lint("sqlite", WithGitLabSource(ctx, src))
			if err != nil {
				t.Fatal(err)
			}
			b, err := Lint("sqlite", WithFS(localFS))
			if err != nil || !reflect.DeepEqual(a, b) {
				t.Fatalf("lint differs: %v / %v: %v", a, b, err)
			}
		})
	}
}

func TestGitLabSourceValidatesBeforeNetwork(t *testing.T) {
	base := GitLabSource{Project: "group/project", Commit: githubTestCommit}
	for name, mutate := range map[string]func(*GitLabSource){
		"empty project":     func(s *GitLabSource) { s.Project = "" },
		"bare project name": func(s *GitLabSource) { s.Project = "team" },
		"zero project ID":   func(s *GitLabSource) { s.Project = "0" },
		"project URL":       func(s *GitLabSource) { s.Project = "https://other.test/repo" },
		"project escape":    func(s *GitLabSource) { s.Project = "group%2frepo" },
		"project traversal": func(s *GitLabSource) { s.Project = "group/../repo" },
		"branch":            func(s *GitLabSource) { s.Commit = "main" },
		"invalid SHA":       func(s *GitLabSource) { s.Commit = strings.Repeat("z", 40) },
		"hidden dir":        func(s *GitLabSource) { s.Dir = ".hidden" },
		"absolute dir":      func(s *GitLabSource) { s.Dir = "/sql" },
		"escaped dir":       func(s *GitLabSource) { s.Dir = "sql%2fnested" },
		"HTTP instance":     func(s *GitLabSource) { s.BaseURL = "http://gitlab.test" },
		"credentials":       func(s *GitLabSource) { s.BaseURL = "https://user:secret@gitlab.test" },
		"query":             func(s *GitLabSource) { s.BaseURL = "https://gitlab.test?token=secret" },
		"fragment":          func(s *GitLabSource) { s.BaseURL = "https://gitlab.test/#secret" },
		"escaped prefix":    func(s *GitLabSource) { s.BaseURL = "https://gitlab.test/prefix%2fnested" },
		"traversal prefix":  func(s *GitLabSource) { s.BaseURL = "https://gitlab.test/prefix/../nested" },
		"API suffix":        func(s *GitLabSource) { s.BaseURL = "https://gitlab.test/api/v4" },
		"token newline":     func(s *GitLabSource) { s.Token = "secret\nheader" },
	} {
		t.Run(name, func(t *testing.T) {
			src := base
			mutate(&src)
			src.Client = &http.Client{Transport: githubRoundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Error("invalid source made request")
				return nil, errors.New("unexpected")
			})}
			if _, err := Lint("sqlite", WithGitLabSource(context.Background(), src)); err == nil || strings.Contains(err.Error(), "secret") {
				t.Fatalf("invalid source accepted or leaked input: %v", err)
			}
		})
	}
	if _, err := Lint("sqlite", WithGitLabSource(nil, base)); err == nil { //nolint:staticcheck // Verify nil rejection.
		t.Fatal("nil context accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Lint("sqlite", WithGitLabSource(ctx, base)); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation = %v", err)
	}
}

func gitlabTestNext(r *http.Request, token string) string {
	u := *r.URL
	q := u.Query()
	q.Set("page_token", token)
	u.RawQuery = q.Encode()
	return "<" + u.String() + ">; rel=\"next\""
}

func TestGitLabSourceFollowsShortKeysetPagesAndValidatesParent(t *testing.T) {
	const body = "SELECT 1;"
	entry := gitlabTestBlob("migrations/nested/1_ok.sql", body)
	tree := []gitlabTreeEntry{gitlabTestDir("migrations"), gitlabTestDir("migrations/nested"), entry}
	src := gitlabTestSource(t, "migrations", "private-token", tree, map[string]string{entry.Path: body})
	base := src.Client.Transport
	var pages atomic.Int32
	src.Client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/tree") {
			pages.Add(1)
			q := r.URL.Query()
			if q.Get("recursive") == "false" {
				if q.Get("page_token") == "" {
					resp := githubTestResponse(r, gitlabTestJSON(t, []gitlabTreeEntry{gitlabTestDir("unrelated")}))
					// Root path and false recursion may be omitted as API defaults.
					u := *r.URL
					nextQuery := u.Query()
					nextQuery.Set("page_token", "parent-next")
					nextQuery.Del("path")
					nextQuery.Del("recursive")
					u.RawQuery = nextQuery.Encode()
					resp.Header.Set("Link", "<"+u.String()+">; rel=\"next\"")
					return resp, nil
				}
				if q.Get("page_token") != "parent-next" {
					t.Error("parent continuation lost")
				}
				return githubTestResponse(r, gitlabTestJSON(t, tree[:1])), nil
			}
			if q.Get("page_token") == "" {
				resp := githubTestResponse(r, gitlabTestJSON(t, tree[1:2]))
				resp.Header.Set("Link", gitlabTestNext(r, "recursive-next"))
				return resp, nil
			}
			if q.Get("page_token") != "recursive-next" {
				t.Error("recursive continuation lost")
			}
			return githubTestResponse(r, gitlabTestJSON(t, tree[2:])), nil
		}
		return base.RoundTrip(r)
	})
	if _, err := Lint("sqlite", WithGitLabSource(context.Background(), src)); err != nil {
		t.Fatal(err)
	}
	if pages.Load() != 4 {
		t.Fatalf("tree pages=%d, want both parent and recursive continuation", pages.Load())
	}
}

func TestGitLabSourceRejectsBrokenOrUnsafePagination(t *testing.T) {
	entry := gitlabTestBlob("1_ok.sql", "SELECT 1;")
	for name, mutate := range map[string]func(*url.URL){
		"other host":        func(u *url.URL) { u.Host = "elsewhere.invalid" },
		"HTTP":              func(u *url.URL) { u.Scheme = "http" },
		"credentials":       func(u *url.URL) { u.User = url.UserPassword("user", "secret") },
		"other project":     func(u *url.URL) { u.Path = "/install/api/v4/projects/other/repository/tree"; u.RawPath = "" },
		"other ref":         func(u *url.URL) { q := u.Query(); q.Set("ref", "main"); u.RawQuery = q.Encode() },
		"other dir":         func(u *url.URL) { q := u.Query(); q.Set("path", "elsewhere"); u.RawQuery = q.Encode() },
		"missing recursive": func(u *url.URL) { q := u.Query(); q.Del("recursive"); u.RawQuery = q.Encode() },
		"additional query":  func(u *url.URL) { q := u.Query(); q.Set("access_token", "secret"); u.RawQuery = q.Encode() },
		"missing token":     func(u *url.URL) { q := u.Query(); q.Del("page_token"); u.RawQuery = q.Encode() },
		"duplicate token":   func(u *url.URL) { q := u.Query(); q.Add("page_token", "second"); u.RawQuery = q.Encode() },
	} {
		t.Run(name, func(t *testing.T) {
			src := gitlabTestSource(t, "", "private-token", []gitlabTreeEntry{entry}, map[string]string{entry.Path: "SELECT 1;"})
			base := src.Client.Transport
			var treeCalls atomic.Int32
			src.Client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/tree") {
					treeCalls.Add(1)
					u := *r.URL
					q := u.Query()
					q.Set("page_token", "next")
					u.RawQuery = q.Encode()
					mutate(&u)
					resp := githubTestResponse(r, gitlabTestJSON(t, []gitlabTreeEntry{entry}))
					resp.Header.Set("Link", "<"+u.String()+">; rel=\"next\"")
					return resp, nil
				}
				return base.RoundTrip(r)
			})
			if _, err := Lint("sqlite", WithGitLabSource(context.Background(), src)); err == nil || strings.Contains(err.Error(), "secret") {
				t.Fatalf("unsafe continuation accepted or leaked token: %v", err)
			}
			if treeCalls.Load() != 1 {
				t.Fatal("unsafe next link was followed")
			}
		})
	}
	for _, failure := range []string{"late HTTP error", "duplicate page", "cycle", "truncated JSON", "missing Link", "incorrect total", "empty continuation"} {
		t.Run(failure, func(t *testing.T) {
			src := gitlabTestSource(t, "", "", []gitlabTreeEntry{entry}, map[string]string{entry.Path: "SELECT 1;"})
			base := src.Client.Transport
			var rawCalls atomic.Int32
			src.Client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/raw") {
					rawCalls.Add(1)
				}
				if !strings.HasSuffix(r.URL.Path, "/tree") {
					return base.RoundTrip(r)
				}
				resp := githubTestResponse(r, gitlabTestJSON(t, []gitlabTreeEntry{entry}))
				if r.URL.Query().Get("page_token") == "" {
					switch failure {
					case "missing Link":
						resp.Header.Set("X-Next-Cursor", "next")
					case "incorrect total":
						resp.Header.Set("X-Total", "2")
					case "empty continuation":
						resp = githubTestResponse(r, "[]")
						resp.Header.Set("Link", gitlabTestNext(r, "next"))
					default:
						resp.Header.Set("Link", gitlabTestNext(r, "next"))
					}
					return resp, nil
				}
				switch failure {
				case "late HTTP error":
					resp.StatusCode = http.StatusServiceUnavailable
				case "cycle":
					resp.Header.Set("Link", gitlabTestNext(r, "next"))
				case "truncated JSON":
					resp = githubTestResponse(r, "[{secret")
				}
				return resp, nil
			})
			if _, err := Lint("sqlite", WithGitLabSource(context.Background(), src)); err == nil || strings.Contains(err.Error(), "secret") {
				t.Fatalf("broken continuation accepted or leaked body: %v", err)
			}
			if rawCalls.Load() != 0 {
				t.Fatal("incomplete catalog downloaded SQL")
			}
		})
	}
}

func TestGitLabSourceRejectsUnsafeTreeAndMissingDirectory(t *testing.T) {
	valid := gitlabTestBlob("1_ok.sql", "SELECT 1;")
	for name, tree := range map[string][]gitlabTreeEntry{
		"traversal":      {gitlabTestBlob("../1_bad.sql", "SELECT 1;")},
		"escaped path":   {gitlabTestBlob("1%2fbad.sql", "SELECT 1;")},
		"duplicate":      {valid, valid},
		"missing parent": {gitlabTestBlob("missing/1_ok.sql", "SELECT 1;")},
		"symlink":        {{Path: valid.Path, Type: "blob", Mode: "120000", ID: valid.ID}},
		"submodule":      {{Path: "nested", Type: "commit", Mode: "160000", ID: githubTestCommit}},
		"invalid SHA":    {{Path: valid.Path, Type: "blob", Mode: "100644", ID: "main"}},
	} {
		t.Run(name, func(t *testing.T) {
			src := gitlabTestSource(t, "", "", tree, nil)
			if _, err := Lint("sqlite", WithGitLabSource(context.Background(), src)); err == nil {
				t.Fatal("unsafe tree accepted")
			}
		})
	}
	for _, dir := range []string{"missing", "file.sql", "parent/missing"} {
		src := gitlabTestSource(t, dir, "", []gitlabTreeEntry{gitlabTestDir("parent"), gitlabTestBlob("file.sql", "SELECT 1;")}, nil)
		if _, err := Lint("sqlite", WithGitLabSource(context.Background(), src)); err == nil {
			t.Fatalf("missing/non-directory %s accepted", dir)
		}
	}
	for _, wire := range []string{"null", "{}", "[{", `[] []`, `[` + strings.Repeat(`{},`, gitlabPageSize) + `{}]`} {
		if _, err := decodeGitLabTree([]byte(wire)); err == nil {
			t.Fatal("invalid/oversized tree page accepted")
		}
	}
	entries := make([]gitlabTreeEntry, remoteMaxFiles+1)
	for i := range entries {
		entries[i] = gitlabTestBlob(fmt.Sprintf("%d_ok.sql", i), "")
	}
	if _, err := (GitLabSource{}).selectEntries(entries); err == nil {
		t.Fatal("SQL file limit not enforced")
	}
}

func TestGitLabSourcePreflightsSizeAndIdentityBeforeSQLDownloads(t *testing.T) {
	const body = "SELECT 1;"
	entry := gitlabTestBlob("1_ok.sql", body)
	for name, headers := range map[string]map[string]string{
		"missing size":  {"X-Gitlab-Blob-Id": entry.ID},
		"negative size": {"X-Gitlab-Size": "-1", "X-Gitlab-Blob-Id": entry.ID},
		"overflow":      {"X-Gitlab-Size": fmt.Sprint(math.MaxInt64), "X-Gitlab-Blob-Id": entry.ID},
		"byte cap":      {"X-Gitlab-Size": fmt.Sprint(remoteDefaultMaxBytes + 1), "X-Gitlab-Blob-Id": entry.ID},
		"wrong blob":    {"X-Gitlab-Size": "9", "X-Gitlab-Blob-Id": githubTestTree},
	} {
		t.Run(name, func(t *testing.T) {
			src := gitlabTestSource(t, "", "", []gitlabTreeEntry{entry}, map[string]string{entry.Path: body})
			base := src.Client.Transport
			src.Client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/raw") {
					t.Error("invalid metadata downloaded SQL")
				}
				if r.Method == http.MethodHead {
					resp := githubTestResponse(r, "")
					for key, value := range headers {
						resp.Header.Set(key, value)
					}
					return resp, nil
				}
				return base.RoundTrip(r)
			})
			if _, err := Lint("sqlite", WithGitLabSource(context.Background(), src)); err == nil {
				t.Fatal("invalid metadata accepted")
			}
		})
	}
	tree := []gitlabTreeEntry{entry, gitlabTestBlob("2_other.sql", body)}
	src := gitlabTestSource(t, "", "", tree, map[string]string{"1_ok.sql": body, "2_other.sql": body})
	base := src.Client.Transport
	src.Client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/raw") {
			t.Error("aggregate over-budget catalog downloaded SQL")
		}
		resp, err := base.RoundTrip(r)
		if r.Method == http.MethodHead && resp != nil {
			resp.Header.Set("X-Gitlab-Size", fmt.Sprint(remoteDefaultMaxBytes))
		}
		return resp, err
	})
	if _, err := Lint("sqlite", WithGitLabSource(context.Background(), src)); err == nil {
		t.Fatal("aggregate SQL byte cap not enforced")
	}
}

func TestGitLabSourceVerifiesExactRawBytes(t *testing.T) {
	const body = "SELECT 1;"
	entry := gitlabTestBlob("1_ok.sql", body)
	for _, unknownLength := range []bool{false, true} {
		for name, served := range map[string]string{"changed": "SELECT 2;", "short": "SELECT", "long": body + " extra"} {
			t.Run(fmt.Sprintf("%s/unknown=%v", name, unknownLength), func(t *testing.T) {
				src := gitlabTestSource(t, "", "", []gitlabTreeEntry{entry}, map[string]string{entry.Path: body})
				base := src.Client.Transport
				src.Client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					if strings.HasSuffix(r.URL.Path, "/raw") {
						resp := githubTestResponse(r, served)
						if unknownLength {
							resp.ContentLength = -1
						}
						return resp, nil
					}
					return base.RoundTrip(r)
				})
				if _, err := Lint("sqlite", WithGitLabSource(context.Background(), src)); err == nil || !strings.Contains(err.Error(), entry.Path) {
					t.Fatalf("unverified SQL accepted or no filename: %v", err)
				}
			})
		}
	}
	// A raw Git blob is checked without a UTF-8/base64 transformation.
	const nonUTF8 = "-- \xff\xfe\nSELECT 1;"
	entry = gitlabTestBlob("1_raw.sql", nonUTF8)
	src := gitlabTestSource(t, "", "", []gitlabTreeEntry{entry}, map[string]string{entry.Path: nonUTF8})
	if _, err := Lint("sqlite", WithGitLabSource(context.Background(), src)); err != nil {
		t.Fatalf("exact raw non-UTF8 comment bytes were transformed: %v", err)
	}
}

func TestGitLabSourceRefusesRedirectAndSanitizesErrors(t *testing.T) {
	const secret = "private-token-should-never-appear"
	entry := gitlabTestBlob("1_ok.sql", "SELECT 1;")
	for _, failure := range []string{"redirect", "transport", "invalid JSON", "wrong commit", "oversized body"} {
		t.Run(failure, func(t *testing.T) {
			src := gitlabTestSource(t, "", "", []gitlabTreeEntry{entry}, map[string]string{entry.Path: "SELECT 1;"})
			src.Token = secret
			var calls, redirects int
			src.Client.CheckRedirect = func(*http.Request, []*http.Request) error { redirects++; return nil }
			src.Client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if failure == "transport" {
					return nil, errors.New(secret)
				}
				resp := githubTestResponse(r, secret)
				switch failure {
				case "redirect":
					resp.StatusCode = http.StatusFound
					resp.Header.Set("Location", "https://elsewhere.invalid/?token="+secret)
				case "wrong commit":
					resp = githubTestResponse(r, `{"id":"`+githubTestTree+`"}`)
				case "oversized body":
					resp.ContentLength = 1<<20 + 1
				}
				return resp, nil
			})
			if _, err := Lint("sqlite", WithGitLabSource(context.Background(), src)); err == nil || strings.Contains(err.Error(), secret) {
				t.Fatalf("error missing or leaked secret: %v", err)
			}
			if calls != 1 || redirects != 0 {
				t.Fatalf("unsafe redirect followed: calls=%d policy=%d", calls, redirects)
			}
			_ = src.Client.CheckRedirect(nil, nil)
			if redirects != 1 {
				t.Fatal("caller redirect policy modified")
			}
		})
	}
}

func TestGitLabSourceVerificationFailureCancelsAndJoinsDownloads(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var tree []gitlabTreeEntry
	bodies := make(map[string]string)
	for i := 1; i <= 8; i++ {
		name := fmt.Sprintf("%d_ok.sql", i)
		body := fmt.Sprintf("SELECT %d;", i)
		tree = append(tree, gitlabTestBlob(name, body))
		bodies[name] = body
	}
	src := gitlabTestSource(t, "", "", tree, bodies)
	base := src.Client.Transport
	started := make(chan struct{}, 4)
	releaseFirst := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(releaseFirst) }) }
	defer unblock()
	var active, maxActive, canceled, attempts atomic.Int32
	src.Client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/raw") {
			return base.RoundTrip(r)
		}
		n := active.Add(1)
		attempts.Add(1)
		defer active.Add(-1)
		for old := maxActive.Load(); n > old && !maxActive.CompareAndSwap(old, n); old = maxActive.Load() {
		}
		started <- struct{}{}
		if strings.Contains(r.URL.Path, tree[0].ID) {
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
	go func() { _, err := Lint("sqlite", WithGitLabSource(ctx, src)); done <- err }()
	for range 4 {
		select {
		case <-started:
		case <-ctx.Done():
			unblock()
			t.Fatalf("four raw downloads did not overlap: %v", <-done)
		}
	}
	unblock()
	if err := <-done; err == nil || !strings.Contains(err.Error(), "1_ok.sql") || !strings.Contains(err.Error(), "Git blob SHA") {
		t.Fatalf("wrong ordered failure: %v", err)
	}
	// A consumed first slot may start another prefetch before cancellation.
	if active.Load() != 0 || maxActive.Load() != 4 || canceled.Load() != attempts.Load()-1 {
		t.Fatalf("join/bound/cancellation: active=%d max=%d attempts=%d canceled=%d", active.Load(), maxActive.Load(), attempts.Load(), canceled.Load())
	}
}

func TestGitLabSourceLastSourceWinsAndEmptyRootWorks(t *testing.T) {
	entry := gitlabTestBlob("1_ok.sql", "SELECT 1;")
	src := gitlabTestSource(t, "", "", []gitlabTreeEntry{entry}, map[string]string{entry.Path: "SELECT 1;"})
	badFS := fstest.MapFS{"bad.sql": {Data: []byte("invalid")}}
	if _, err := Lint("sqlite", WithFS(badFS), WithGitLabSource(context.Background(), src)); err != nil {
		t.Fatal(err)
	}
	if _, err := Lint("sqlite", WithGitLabSource(context.Background(), src), WithFS(badFS)); err == nil {
		t.Fatal("WithFS did not replace GitLab source")
	}
	if _, err := Lint("sqlite", WithGitLabSource(context.Background(), gitlabTestSource(t, "", "", nil, nil))); err != nil {
		t.Fatal(err)
	}
	if _, err := Lint("sqlite", WithGitLabSource(context.Background(), gitlabTestSource(t, "empty", "", []gitlabTreeEntry{gitlabTestDir("empty")}, nil))); err != nil {
		t.Fatalf("existing empty directory rejected: %v", err)
	}
	base, err := (GitLabSource{Project: "42", Commit: githubTestCommit}).validate()
	if err != nil || base != "https://gitlab.com/api/v4/projects/42/repository/" {
		t.Fatalf("default instance/numeric project = %s, %v", base, err)
	}
}

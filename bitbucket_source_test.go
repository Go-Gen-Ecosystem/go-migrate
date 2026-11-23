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

func bitbucketTestDir(name string) bitbucketEntry {
	e := bitbucketEntry{Type: "commit_directory", Path: name}
	e.Commit.Hash = githubTestCommit
	return e
}

func bitbucketTestFile(name, body string) bitbucketEntry {
	size := int64(len(body))
	attributes := make([]string, 0)
	e := bitbucketEntry{Type: "commit_file", Path: name, Size: &size, Attributes: &attributes}
	e.Commit.Hash = githubTestCommit
	return e
}

func bitbucketTestJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// These injected transports create no services, credentials or external I/O.
func bitbucketTestSource(t *testing.T, dir, token string, tree []bitbucketEntry, bodies map[string]string) BitbucketSource {
	t.Helper()
	return BitbucketSource{Workspace: "work", Repository: "repo", Commit: githubTestCommit, Dir: dir, Token: token, Client: &http.Client{Transport: githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != "https" || r.URL.Host != "api.bitbucket.org" || r.URL.User != nil || r.Method != http.MethodGet {
			t.Error("unsafe Bitbucket request target")
		}
		wantAuth := ""
		if token != "" {
			wantAuth = "Bearer " + token
		}
		if r.Header.Get("Authorization") != wantAuth || r.Header.Get("Accept-Encoding") != "identity" {
			t.Error("unexpected source authentication/encoding headers")
		}
		base := "/2.0/repositories/work/repo/"
		if r.URL.Path == base+"commit/"+githubTestCommit {
			return githubTestResponse(r, `{"hash":"`+githubTestCommit+`"}`), nil
		}
		name, ok := strings.CutPrefix(r.URL.Path, base+"src/"+githubTestCommit+"/")
		if !ok {
			return nil, errors.New("unexpected Bitbucket endpoint")
		}
		if strings.HasSuffix(r.URL.Path, "/") {
			dir := strings.TrimSuffix(name, "/")
			if r.URL.Query().Get("format") == "meta" {
				for _, entry := range tree {
					if entry.Path == dir {
						return githubTestResponse(r, bitbucketTestJSON(t, entry)), nil
					}
				}
				resp := githubTestResponse(r, "")
				resp.StatusCode = http.StatusNotFound
				return resp, nil
			}
			if r.URL.Query().Get("pagelen") != "100" {
				t.Error("unexpected directory page limit")
			}
			values := make([]bitbucketEntry, 0)
			for _, entry := range tree {
				if path.Dir(entry.Path) == pathOrDot(dir) {
					values = append(values, entry)
				}
			}
			return githubTestResponse(r, bitbucketTestJSON(t, map[string]any{"values": values})), nil
		}
		body, ok := bodies[name]
		if !ok || r.URL.RawQuery != "" {
			return nil, errors.New("unexpected raw file request")
		}
		resp := githubTestResponse(r, body)
		resp.Header.Set("ETag", `"opaque-content-and-attributes"`)
		return resp, nil
	})}}
}

func TestBitbucketSourceMatchesLocalCatalogAndExecution(t *testing.T) {
	ctx := context.Background()
	localFS := fstest.MapFS{
		"2_first.sql":             {Data: []byte("-- +migrate Up\nCREATE TABLE bitbucket_items (id INTEGER);\n-- +migrate Down\nDROP TABLE bitbucket_items;")},
		"nested/10_next.up.sql":   {Data: []byte("INSERT INTO bitbucket_items VALUES (10);")},
		"nested/10_next.down.sql": {Data: []byte("DELETE FROM bitbucket_items WHERE id = 10;")},
		"afterMigrate.sql":        {Data: []byte("INSERT INTO bitbucket_items VALUES (20);")},
	}
	for _, token := range []string{"", "explicit-repository-read-token"} {
		t.Run(fmt.Sprintf("private=%v", token != ""), func(t *testing.T) {
			tree := make([]bitbucketEntry, 0, 5+len(localFS))
			tree = append(tree, bitbucketTestDir("migrations"), bitbucketTestDir("migrations/nested"), bitbucketTestDir("migrations/.hidden"), bitbucketTestFile("migrations/.hidden/bad.sql", "invalid"), bitbucketTestFile("migrations/README.md", "ignored"))
			bodies := make(map[string]string)
			for name, file := range localFS {
				tree = append(tree, bitbucketTestFile("migrations/"+name, string(file.Data)))
				bodies["migrations/"+name] = string(file.Data)
			}
			src := bitbucketTestSource(t, "migrations", token, tree, bodies)
			var requests atomic.Int32
			base := src.Client.Transport
			src.Client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) { requests.Add(1); return base.RoundTrip(r) })
			db := openDB(t)
			local := newM(t, db, localFS)
			remote, err := New(db, "sqlite", WithBitbucketSource(ctx, src))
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
			before := requests.Load()
			if _, err := remote.Up(ctx); err != nil {
				t.Fatal(err)
			}
			var sum int
			if err := db.QueryRow("SELECT SUM(id) FROM bitbucket_items").Scan(&sum); err != nil || sum != 30 {
				t.Fatalf("migration/callback execution = %d, %v", sum, err)
			}
			if requests.Load() != before {
				t.Fatal("execution used network after construction")
			}
			a, err := Lint("sqlite", WithBitbucketSource(ctx, src))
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

func TestBitbucketSourceValidatesBeforeNetwork(t *testing.T) {
	base := BitbucketSource{Workspace: "work", Repository: "repo", Commit: githubTestCommit}
	for name, mutate := range map[string]func(*BitbucketSource){
		"workspace URL":       func(s *BitbucketSource) { s.Workspace = "https://other.invalid" },
		"workspace traversal": func(s *BitbucketSource) { s.Workspace = ".." },
		"empty repository":    func(s *BitbucketSource) { s.Repository = "" },
		"repository escape":   func(s *BitbucketSource) { s.Repository = "repo%2fother" },
		"branch":              func(s *BitbucketSource) { s.Commit = "main" },
		"nonhex commit":       func(s *BitbucketSource) { s.Commit = strings.Repeat("z", 40) },
		"absolute dir":        func(s *BitbucketSource) { s.Dir = "/sql" },
		"traversal dir":       func(s *BitbucketSource) { s.Dir = "sql/../other" },
		"hidden dir":          func(s *BitbucketSource) { s.Dir = ".sql" },
		"token newline":       func(s *BitbucketSource) { s.Token = "secret\nheader" },
	} {
		t.Run(name, func(t *testing.T) {
			src := base
			mutate(&src)
			src.Client = &http.Client{Transport: githubRoundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Error("invalid source made request")
				return nil, errors.New("unexpected")
			})}
			if _, err := Lint("sqlite", WithBitbucketSource(context.Background(), src)); err == nil || strings.Contains(err.Error(), "secret") {
				t.Fatalf("invalid source accepted or input leaked: %v", err)
			}
		})
	}
	if _, err := Lint("sqlite", WithBitbucketSource(nil, base)); err == nil { //nolint:staticcheck // Exercise nil rejection.
		t.Fatal("nil context accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Lint("sqlite", WithBitbucketSource(ctx, base)); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation = %v", err)
	}
}

func TestBitbucketSourceFollowsOpaqueNestedPagination(t *testing.T) {
	const body = "SELECT 1;"
	file := bitbucketTestFile("sql/nested/1_ok.sql", body)
	src := bitbucketTestSource(t, "sql", "token", []bitbucketEntry{bitbucketTestDir("sql"), bitbucketTestDir("sql/nested"), file}, map[string]string{file.Path: body})
	base := src.Client.Transport
	var pages atomic.Int32
	src.Client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/sql/") && r.URL.Query().Get("format") == "" {
			pages.Add(1)
			if r.URL.Query().Get("page") == "" {
				return githubTestResponse(r, bitbucketTestJSON(t, map[string]any{"values": []bitbucketEntry{bitbucketTestFile("sql/README.md", "ignored")}, "next": "https://api.bitbucket.org" + r.URL.Path + "?page=opaque%2fcursor&pagelen=100"})), nil
			}
			if r.URL.RawQuery != "page=opaque%2fcursor&pagelen=100" {
				t.Errorf("opaque next URL encoding changed: %s", r.URL.RawQuery)
			}
			return githubTestResponse(r, bitbucketTestJSON(t, map[string]any{"values": []bitbucketEntry{bitbucketTestDir("sql/nested")}})), nil
		}
		return base.RoundTrip(r)
	})
	if _, err := Lint("sqlite", WithBitbucketSource(context.Background(), src)); err != nil {
		t.Fatal(err)
	}
	if pages.Load() != 2 {
		t.Fatalf("directory pages=%d", pages.Load())
	}
}

func TestBitbucketSourceRejectsFileInsteadOfSelectedDirectory(t *testing.T) {
	// A SQL file's raw JSON must never masquerade as an empty directory page.
	src := bitbucketTestSource(t, "sql", "", []bitbucketEntry{bitbucketTestFile("sql", `{"values":[]}`)}, map[string]string{"sql": `{"values":[]}`})
	if _, err := Lint("sqlite", WithBitbucketSource(context.Background(), src)); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Fatalf("file accepted as source directory: %v", err)
	}
	for _, failure := range []string{"wrong directory path", "wrong directory commit", "missing directory"} {
		t.Run(failure, func(t *testing.T) {
			src := bitbucketTestSource(t, "sql", "", []bitbucketEntry{bitbucketTestDir("sql")}, nil)
			base := src.Client.Transport
			src.Client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Query().Get("format") == "meta" {
					entry := bitbucketTestDir("sql")
					switch failure {
					case "wrong directory path":
						entry.Path = "other"
					case "wrong directory commit":
						entry.Commit.Hash = githubTestTree
					case "missing directory":
						resp := githubTestResponse(r, "")
						resp.StatusCode = http.StatusNotFound
						return resp, nil
					}
					return githubTestResponse(r, bitbucketTestJSON(t, entry)), nil
				}
				return base.RoundTrip(r)
			})
			if _, err := Lint("sqlite", WithBitbucketSource(context.Background(), src)); err == nil {
				t.Fatal("invalid selected directory accepted")
			}
		})
	}
}

func TestBitbucketSourceRejectsUnsafeOrIncompletePagination(t *testing.T) {
	file := bitbucketTestFile("1_ok.sql", "SELECT 1;")
	for name, mutate := range map[string]func(*url.URL){
		"other host":      func(u *url.URL) { u.Host = "elsewhere.invalid" },
		"HTTP":            func(u *url.URL) { u.Scheme = "http" },
		"credentials":     func(u *url.URL) { u.User = url.UserPassword("user", "secret") },
		"other commit":    func(u *url.URL) { u.Path = strings.Replace(u.Path, githubTestCommit, "main", 1) },
		"other directory": func(u *url.URL) { u.Path += "other/" },
		"filter":          func(u *url.URL) { q := u.Query(); q.Set("q", "size>0"); u.RawQuery = q.Encode() },
		"format":          func(u *url.URL) { q := u.Query(); q.Set("format", "meta"); u.RawQuery = q.Encode() },
		"partial fields":  func(u *url.URL) { q := u.Query(); q.Set("fields", "values.path"); u.RawQuery = q.Encode() },
		"recursive":       func(u *url.URL) { q := u.Query(); q.Set("max_depth", "100"); u.RawQuery = q.Encode() },
	} {
		t.Run(name, func(t *testing.T) {
			src := bitbucketTestSource(t, "", "token", []bitbucketEntry{file}, map[string]string{file.Path: "SELECT 1;"})
			base := src.Client.Transport
			var listings atomic.Int32
			src.Client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/src/"+githubTestCommit+"/") {
					listings.Add(1)
					u := *r.URL
					q := u.Query()
					q.Set("page", "next")
					u.RawQuery = q.Encode()
					mutate(&u)
					return githubTestResponse(r, bitbucketTestJSON(t, map[string]any{"values": []bitbucketEntry{file}, "next": u.String()})), nil
				}
				return base.RoundTrip(r)
			})
			if _, err := Lint("sqlite", WithBitbucketSource(context.Background(), src)); err == nil || strings.Contains(err.Error(), "secret") {
				t.Fatalf("unsafe next URL accepted or credentials leaked: %v", err)
			}
			if listings.Load() != 1 {
				t.Fatal("unsafe continuation followed")
			}
		})
	}
	for _, failure := range []string{"late error", "cycle", "duplicate", "missing values", "wrong total", "truncated"} {
		t.Run(failure, func(t *testing.T) {
			src := bitbucketTestSource(t, "", "", []bitbucketEntry{file}, map[string]string{file.Path: "SELECT 1;"})
			base := src.Client.Transport
			var raw atomic.Int32
			src.Client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if !strings.HasSuffix(r.URL.Path, "/") {
					if strings.Contains(r.URL.Path, "/src/") {
						raw.Add(1)
					}
					return base.RoundTrip(r)
				}
				next := "https://api.bitbucket.org" + r.URL.Path + "?page=next&pagelen=100"
				if r.URL.Query().Get("page") == "" {
					page := map[string]any{"values": []bitbucketEntry{file}, "next": next}
					if failure == "wrong total" {
						delete(page, "next")
						page["size"] = 2
					}
					return githubTestResponse(r, bitbucketTestJSON(t, page)), nil
				}
				switch failure {
				case "late error":
					resp := githubTestResponse(r, "")
					resp.StatusCode = http.StatusBadGateway
					return resp, nil
				case "cycle":
					return githubTestResponse(r, bitbucketTestJSON(t, map[string]any{"values": []bitbucketEntry{bitbucketTestFile("2_ok.sql", "SELECT 2;")}, "next": next})), nil
				case "missing values":
					return githubTestResponse(r, `{"next":""}`), nil
				case "truncated":
					return githubTestResponse(r, `{"values":[secret`), nil
				default:
					return githubTestResponse(r, bitbucketTestJSON(t, map[string]any{"values": []bitbucketEntry{file}})), nil
				}
			})
			if _, err := Lint("sqlite", WithBitbucketSource(context.Background(), src)); err == nil || strings.Contains(err.Error(), "secret") {
				t.Fatalf("broken pagination accepted or body leaked: %v", err)
			}
			if raw.Load() != 0 {
				t.Fatal("partial catalog downloaded SQL")
			}
		})
	}
}

func TestBitbucketSourceRejectsUnsafeEntriesAndLimits(t *testing.T) {
	valid := bitbucketTestFile("1_ok.sql", "SELECT 1;")
	for _, failure := range []string{"traversal", "nested instead of child", "wrong commit", "missing size", "negative size", "oversize", "missing attributes", "link", "subrepository", "unknown attribute", "unknown type"} {
		t.Run(failure, func(t *testing.T) {
			entry := valid
			switch failure {
			case "traversal":
				entry.Path = "../1_ok.sql"
			case "nested instead of child":
				entry.Path = "nested/1_ok.sql"
			case "wrong commit":
				entry.Commit.Hash = githubTestTree
			case "missing size":
				entry.Size = nil
			case "negative size":
				n := int64(-1)
				entry.Size = &n
			case "oversize":
				n := int64(math.MaxInt64)
				entry.Size = &n
			case "missing attributes":
				entry.Attributes = nil
			case "link", "subrepository", "unknown attribute":
				attributes := []string{failure}
				entry.Attributes = &attributes
			case "unknown type":
				entry.Type = "other"
			}
			src := bitbucketTestSource(t, "", "", []bitbucketEntry{entry}, nil)
			base := src.Client.Transport
			// Bypass fixture direct-child selection so malformed API paths reach
			// production's listing validator instead of being omitted by the fixture.
			src.Client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/src/"+githubTestCommit+"/") {
					return githubTestResponse(r, bitbucketTestJSON(t, map[string]any{"values": []bitbucketEntry{entry}})), nil
				}
				return base.RoundTrip(r)
			})
			if _, err := Lint("sqlite", WithBitbucketSource(context.Background(), src)); err == nil {
				t.Fatal("unsafe entry accepted")
			}
		})
	}
	for _, wire := range []string{`null`, `{}`, `{"values":null}`, `{"values":[],"values":[]}`, `{"values":[` + strings.Repeat(`{},`, bitbucketPageSize) + `{}]}`} {
		var page bitbucketPage
		if json.Unmarshal([]byte(wire), &page) == nil {
			t.Fatal("invalid/unbounded directory JSON accepted")
		}
	}
}

func TestBitbucketSourceRejectsShortLongRawAndLFSRedirect(t *testing.T) {
	const body = "SELECT 1;"
	file := bitbucketTestFile("1_ok.sql", body)
	for _, unknownLength := range []bool{false, true} {
		for name, served := range map[string]string{"short": "SELECT", "long": body + " extra"} {
			t.Run(fmt.Sprintf("%s/unknown=%v", name, unknownLength), func(t *testing.T) {
				src := bitbucketTestSource(t, "", "", []bitbucketEntry{file}, map[string]string{file.Path: body})
				base := src.Client.Transport
				src.Client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
					if strings.HasSuffix(r.URL.Path, "/1_ok.sql") {
						resp := githubTestResponse(r, served)
						if unknownLength {
							resp.ContentLength = -1
						}
						return resp, nil
					}
					return base.RoundTrip(r)
				})
				if _, err := Lint("sqlite", WithBitbucketSource(context.Background(), src)); err == nil || !strings.Contains(err.Error(), file.Path) {
					t.Fatalf("unbounded raw bytes accepted: %v", err)
				}
			})
		}
	}
	const secret = "token-should-never-appear"
	for _, target := range []string{"commit redirect", "LFS redirect", "transport error"} {
		t.Run(target, func(t *testing.T) {
			src := bitbucketTestSource(t, "", secret, []bitbucketEntry{file}, map[string]string{file.Path: body})
			base := src.Client.Transport
			var redirects int
			src.Client.CheckRedirect = func(*http.Request, []*http.Request) error { redirects++; return nil }
			src.Client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if target == "transport error" {
					return nil, errors.New(secret)
				}
				if target == "commit redirect" || strings.HasSuffix(r.URL.Path, "/1_ok.sql") {
					resp := githubTestResponse(r, secret)
					resp.StatusCode = http.StatusMovedPermanently
					resp.Header.Set("Location", "https://media.invalid/?token="+secret)
					return resp, nil
				}
				return base.RoundTrip(r)
			})
			if _, err := Lint("sqlite", WithBitbucketSource(context.Background(), src)); err == nil || strings.Contains(err.Error(), secret) {
				t.Fatalf("redirect/error accepted or leaked token: %v", err)
			}
			if redirects != 0 {
				t.Fatal("credential redirect followed")
			}
			_ = src.Client.CheckRedirect(nil, nil)
			if redirects != 1 {
				t.Fatal("caller policy mutated")
			}
		})
	}
}

func TestBitbucketSourceRejectsCommitAndDiscoveryLimits(t *testing.T) {
	file := bitbucketTestFile("1_ok.sql", "SELECT 1;")
	for _, failure := range []string{"wrong commit", "invalid commit JSON", "oversized commit", "oversized listing", "aggregate SQL bytes"} {
		t.Run(failure, func(t *testing.T) {
			src := bitbucketTestSource(t, "", "", []bitbucketEntry{file}, nil)
			base := src.Client.Transport
			src.Client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if strings.Contains(r.URL.Path, "/commit/") {
					switch failure {
					case "wrong commit":
						return githubTestResponse(r, `{"hash":"`+githubTestTree+`"}`), nil
					case "invalid commit JSON":
						return githubTestResponse(r, "secret response"), nil
					case "oversized commit":
						resp := githubTestResponse(r, "")
						resp.ContentLength = 1<<20 + 1
						return resp, nil
					}
				}
				if strings.HasSuffix(r.URL.Path, "/src/"+githubTestCommit+"/") {
					if failure == "oversized listing" {
						resp := githubTestResponse(r, "")
						resp.ContentLength = maxGitTreeBytes + 1
						return resp, nil
					}
					if failure == "aggregate SQL bytes" {
						other := bitbucketTestFile("2_other.sql", "")
						size := int64(remoteDefaultMaxBytes)
						file.Size, other.Size = &size, &size
						return githubTestResponse(r, bitbucketTestJSON(t, map[string]any{"values": []bitbucketEntry{file, other}})), nil
					}
				}
				return base.RoundTrip(r)
			})
			if _, err := Lint("sqlite", WithBitbucketSource(context.Background(), src)); err == nil || strings.Contains(err.Error(), "secret") {
				t.Fatalf("invalid commit/limits accepted or response leaked: %v", err)
			}
		})
	}
	// The full production source must reject a paginated, zero-byte file flood
	// before any SQL requests, independently of the aggregate byte budget.
	src := BitbucketSource{Workspace: "work", Repository: "repo", Commit: githubTestCommit,
		Client: &http.Client{Transport: githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.Contains(r.URL.Path, "/commit/") {
				return githubTestResponse(r, `{"hash":"`+githubTestCommit+`"}`), nil
			}
			if !strings.HasSuffix(r.URL.Path, "/src/"+githubTestCommit+"/") {
				t.Error("over-limit catalog downloaded SQL")
				return nil, errors.New("unexpected raw request")
			}
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			start := page * bitbucketPageSize
			values := make([]bitbucketEntry, 0, bitbucketPageSize)
			for i := start; i < min(start+bitbucketPageSize, remoteMaxFiles+1); i++ {
				values = append(values, bitbucketTestFile(fmt.Sprintf("%d_ok.sql", i), ""))
			}
			response := map[string]any{"values": values}
			if start+len(values) < remoteMaxFiles+1 {
				response["next"] = "https://api.bitbucket.org" + r.URL.Path + "?pagelen=100&page=" + strconv.Itoa(page+1)
			}
			return githubTestResponse(r, bitbucketTestJSON(t, response)), nil
		})}}
	if _, err := Lint("sqlite", WithBitbucketSource(context.Background(), src)); err == nil || !strings.Contains(err.Error(), "limits") {
		t.Fatalf("SQL file cap not enforced: %v", err)
	}
	base, err := src.validate()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.listDirectory(context.Background(), sourceHTTPClient(src.Client), base, "", &bitbucketBudget{entries: maxGitTreeEntries}); err == nil {
		t.Fatal("tree entry cap not enforced")
	}
}

func TestBitbucketSourceConcurrentDownloadsAreSortedBoundedAndJoined(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tree := make([]bitbucketEntry, 0, 8)
	bodies := make(map[string]string)
	for i := 8; i >= 1; i-- {
		name := fmt.Sprintf("%d_ok.sql", i)
		body := fmt.Sprintf("SELECT %d;", i)
		tree = append(tree, bitbucketTestFile(name, body))
		bodies[name] = body
	}
	src := bitbucketTestSource(t, "", "", tree, bodies)
	base := src.Client.Transport
	started := make(chan struct{}, 4)
	releaseFirst := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(releaseFirst) }) }
	defer unblock()
	var active, maxActive, attempts, canceled atomic.Int32
	src.Client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, ".sql") {
			return base.RoundTrip(r)
		}
		n := active.Add(1)
		attempts.Add(1)
		defer active.Add(-1)
		for old := maxActive.Load(); n > old && !maxActive.CompareAndSwap(old, n); old = maxActive.Load() {
		}
		started <- struct{}{}
		if strings.HasSuffix(r.URL.Path, "/1_ok.sql") {
			select {
			case <-releaseFirst:
				return githubTestResponse(r, "short"), nil
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		<-r.Context().Done()
		canceled.Add(1)
		return nil, r.Context().Err()
	})
	done := make(chan error, 1)
	go func() { _, err := Lint("sqlite", WithBitbucketSource(ctx, src)); done <- err }()
	for range 4 {
		select {
		case <-started:
		case <-ctx.Done():
			unblock()
			t.Fatalf("four downloads did not overlap: %v", <-done)
		}
	}
	unblock()
	if err := <-done; err == nil || !strings.Contains(err.Error(), "1_ok.sql") {
		t.Fatalf("wrong ordered error: %v", err)
	}
	if active.Load() != 0 || maxActive.Load() != 4 || canceled.Load() != attempts.Load()-1 {
		t.Fatalf("join/bound/cancellation: active=%d max=%d attempts=%d canceled=%d", active.Load(), maxActive.Load(), attempts.Load(), canceled.Load())
	}
}

func TestBitbucketSourceLastSourceWinsAndEmptyRootWorks(t *testing.T) {
	file := bitbucketTestFile("1_ok.sql", "SELECT 1;")
	src := bitbucketTestSource(t, "", "", []bitbucketEntry{file}, map[string]string{file.Path: "SELECT 1;"})
	badFS := fstest.MapFS{"bad.sql": {Data: []byte("invalid")}}
	if _, err := Lint("sqlite", WithFS(badFS), WithBitbucketSource(context.Background(), src)); err != nil {
		t.Fatal(err)
	}
	if _, err := Lint("sqlite", WithBitbucketSource(context.Background(), src), WithFS(badFS)); err == nil {
		t.Fatal("WithFS did not replace Bitbucket source")
	}
	if _, err := Lint("sqlite", WithBitbucketSource(context.Background(), bitbucketTestSource(t, "", "", nil, nil))); err != nil {
		t.Fatal(err)
	}
}

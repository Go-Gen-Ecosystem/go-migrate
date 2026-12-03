// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

import (
	"archive/tar"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"path"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"testing/fstest"
)

// These tar/HTTPS fixtures use only memory and injected transports. The
// execution test also owns one file-backed SQLite pool in its test directory.
func bitbucketDCTestArchive(t *testing.T, dir string, files map[string]string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	w := tar.NewWriter(&buffer)
	write := func(header *tar.Header, data string) {
		t.Helper()
		if err := w.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, data); err != nil {
			t.Fatal(err)
		}
	}
	write(&tar.Header{Name: "pax_global_header", Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": githubTestCommit}}, "")
	directories := map[string]bool{bitbucketDCPrefix: true}
	for name := range files {
		for parent := path.Dir(path.Join(bitbucketDCPrefix, dir, name)); parent != "."; parent = path.Dir(parent) {
			directories[parent+"/"] = true
		}
	}
	ordered := make([]string, 0, len(directories))
	for name := range directories {
		ordered = append(ordered, name)
	}
	sort.Strings(ordered)
	for _, name := range ordered {
		write(&tar.Header{Name: name, Mode: 0755, Typeflag: tar.TypeDir}, "")
	}
	ordered = ordered[:0]
	for name := range files {
		ordered = append(ordered, name)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(ordered)))
	for _, name := range ordered {
		data := files[name]
		write(&tar.Header{Name: path.Join(bitbucketDCPrefix, dir, name), Mode: 0644, Typeflag: tar.TypeReg, Size: int64(len(data))}, data)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func bitbucketDCTestSource() BitbucketDataCenterSource {
	return BitbucketDataCenterSource{BaseURL: "https://bitbucket.example.test/install", Project: "~operator.name", Repository: "repo", Commit: githubTestCommit, Dir: "sql"}
}

func TestBitbucketDataCenterSourceRealCatalogComposition(t *testing.T) {
	localFS := fstest.MapFS{
		"2_first.sql":             {Data: []byte("-- +migrate Up\nCREATE TABLE dc_items (id INTEGER);\n-- +migrate Down\nDROP TABLE dc_items;")},
		"nested/10_next.up.sql":   {Data: []byte("INSERT INTO dc_items VALUES (10);")},
		"nested/10_next.down.sql": {Data: []byte("DELETE FROM dc_items WHERE id = 10;")},
		"afterMigrate.sql":        {Data: []byte("INSERT INTO dc_items VALUES (20);")},
	}
	files := map[string]string{".hidden/ignored.sql": "not a migration", "README.md": "ignored"}
	for name, file := range localFS {
		files[name] = string(file.Data)
	}
	archive := bitbucketDCTestArchive(t, "sql", files)
	for _, token := range []string{"", "explicit-repository-read-token"} {
		t.Run("authenticated="+strings.TrimSpace(token), func(t *testing.T) {
			t.Setenv("GOMIGRATE_BITBUCKET_TOKEN", "unused-environment-secret")
			src := bitbucketDCTestSource()
			src.Commit, src.Token = strings.ToUpper(src.Commit), token
			requests := 0
			src.Client = &http.Client{Transport: githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				requests++
				q := r.URL.Query()
				if r.Method != http.MethodGet || r.URL.Scheme != "https" || r.URL.Host != "bitbucket.example.test" || r.URL.Path != "/install/rest/api/1.0/projects/~operator.name/repos/repo/archive" ||
					q.Get("at") != githubTestCommit || q.Get("format") != "tar" || q.Get("prefix") != bitbucketDCPrefix || q.Get("path") != "sql" || len(q) != 4 {
					t.Fatal("source lost its exact installation/project/commit/path archive binding")
				}
				auth := ""
				if token != "" {
					auth = "Bearer " + token
				}
				if r.Header.Get("Authorization") != auth || r.Header.Get("Accept-Encoding") != "identity" || !strings.Contains(r.Header.Get("Accept"), "application/x-tar") {
					t.Fatal("archive request inherited credentials or lost headers")
				}
				return githubTestResponse(r, string(archive)), nil
			})}
			database := filepath.Join(t.TempDir(), "catalog.db")
			t.Logf("project=go-migrate owner=%s resource=%s; lifetime=test; cleanup=pool Close then test directory removal", t.Name(), database)
			db, err := sql.Open("sqlite", database+"?_pragma=busy_timeout(10000)&_txlock=immediate")
			if err != nil {
				t.Fatal(err)
			}
			db.SetMaxOpenConns(1)
			t.Cleanup(func() { _ = db.Close() })
			local := newM(t, db, localFS)
			remote, err := New(db, "sqlite", WithBitbucketDataCenterSource(t.Context(), src))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(remote.Migrations(), local.Migrations()) {
				t.Fatal("archive catalog differs from the local filesystem catalog")
			}
			rp, rid, err := remote.PlanWithID(t.Context(), "")
			if err != nil {
				t.Fatal(err)
			}
			lp, lid, err := local.PlanWithID(t.Context(), "")
			if err != nil || rid != lid || !reflect.DeepEqual(rp, lp) {
				t.Fatalf("archive changed approval identity: %v", err)
			}
			if _, err := remote.Up(t.Context()); err != nil {
				t.Fatal(err)
			}
			var sum int
			if err := db.QueryRow("SELECT SUM(id) FROM dc_items").Scan(&sum); err != nil || sum != 30 || requests != 1 {
				t.Fatalf("compiled execution changed data or used network: sum=%d requests=%d err=%v", sum, requests, err)
			}
			a, err := Lint("sqlite", WithBitbucketDataCenterSource(t.Context(), src))
			if err != nil {
				t.Fatal(err)
			}
			b, err := Lint("sqlite", WithFS(localFS))
			if err != nil || !reflect.DeepEqual(a, b) || requests != 2 {
				t.Fatal("archive lint differs from local lint")
			}
		})
	}
}

func TestBitbucketDataCenterSourceValidationPrecedesNetwork(t *testing.T) {
	for name, mutate := range map[string]func(*BitbucketDataCenterSource){
		"missing instance": func(s *BitbucketDataCenterSource) { s.BaseURL = "" },
		"HTTP":             func(s *BitbucketDataCenterSource) { s.BaseURL = "http://bitbucket.example.test" },
		"credentials":      func(s *BitbucketDataCenterSource) { s.BaseURL = "https://user:secret@bitbucket.example.test" },
		"query":            func(s *BitbucketDataCenterSource) { s.BaseURL += "?token=secret" },
		"escaped prefix":   func(s *BitbucketDataCenterSource) { s.BaseURL += "/escape%2froute" },
		"API root":         func(s *BitbucketDataCenterSource) { s.BaseURL += "/rest/api/1.0" },
		"project path":     func(s *BitbucketDataCenterSource) { s.Project = "OTHER/path" },
		"project prefix":   func(s *BitbucketDataCenterSource) { s.Project = "~" },
		"repository dot":   func(s *BitbucketDataCenterSource) { s.Repository = ".." },
		"repository URL":   func(s *BitbucketDataCenterSource) { s.Repository = "repo%2fother" },
		"branch":           func(s *BitbucketDataCenterSource) { s.Commit = "main" },
		"bad SHA":          func(s *BitbucketDataCenterSource) { s.Commit = strings.Repeat("z", 40) },
		"traversal":        func(s *BitbucketDataCenterSource) { s.Dir = "sql/../other" },
		"hidden":           func(s *BitbucketDataCenterSource) { s.Dir = "sql/.private" },
		"wildcard":         func(s *BitbucketDataCenterSource) { s.Dir = "sql/*" },
		"pathspec":         func(s *BitbucketDataCenterSource) { s.Dir = ":(exclude)sql" },
		"token":            func(s *BitbucketDataCenterSource) { s.Token = "secret\nheader" },
	} {
		t.Run(name, func(t *testing.T) {
			src := bitbucketDCTestSource()
			mutate(&src)
			src.Client = &http.Client{Transport: githubRoundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("invalid source made a request")
				return nil, errors.New("unexpected request")
			})}
			if _, err := Lint("sqlite", WithBitbucketDataCenterSource(t.Context(), src)); err == nil || strings.Contains(err.Error(), "secret") {
				t.Fatalf("invalid source accepted or leaked input: %v", err)
			}
		})
	}
	if _, err := Lint("sqlite", WithBitbucketDataCenterSource(nil, bitbucketDCTestSource())); err == nil { //nolint:staticcheck // Exercise nil rejection.
		t.Fatal("nil context accepted")
	}
	if _, err := Lint("sqlite", WithBitbucketDataCenterSource(t.Context(), BitbucketDataCenterSource{}), WithFS(fstest.MapFS{"1_ok.sql": {Data: []byte("SELECT 1;")}})); err != nil {
		t.Fatalf("last source option did not replace the invalid archive source: %v", err)
	}
}

func TestBitbucketDataCenterSourceRootAndVisitorError(t *testing.T) {
	src := bitbucketDCTestSource()
	src.BaseURL, src.Project, src.Dir = "https://bitbucket.example.test/", "PROJECT", ""
	archive := bitbucketDCTestArchive(t, "", map[string]string{"1_ok.sql": "SELECT 1;"})
	body := &bitbucketDCTrackedBody{Reader: bytes.NewReader(archive)}
	src.Client = &http.Client{Transport: githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/rest/api/1.0/projects/PROJECT/repos/repo/archive" || len(r.URL.Query()) != 3 || r.URL.Query().Has("path") {
			t.Fatal("root selection added a path filter or lost the instance root")
		}
		response := githubTestResponse(r, "")
		response.Body, response.ContentLength = body, -1
		return response, nil
	})}
	stop := errors.New("scanner stopped")
	if err := src.walk(t.Context(), func(name string, _ []byte, err error) error {
		if name != "1_ok.sql" || err != nil {
			t.Fatal("archive visitor lost the root-relative filename")
		}
		return stop
	}); !errors.Is(err, stop) || !body.closed {
		t.Fatalf("visitor error or body cleanup changed: %v", err)
	}
}

type bitbucketDCTrackedBody struct {
	io.Reader
	closed bool
}

func (b *bitbucketDCTrackedBody) Close() error { b.closed = true; return nil }

func TestBitbucketDataCenterSourceEnforcesHTTPLengthBeforeVisiting(t *testing.T) {
	archive := bitbucketDCTestArchive(t, "sql", map[string]string{"1_ok.sql": "SELECT 1;"})
	for _, length := range []int64{-2, 0, int64(len(archive) - 1), int64(len(archive) + 1), bitbucketDCMaxArchiveBytes + 1, -1, int64(len(archive))} {
		src := bitbucketDCTestSource()
		body := &bitbucketDCTrackedBody{Reader: bytes.NewReader(archive)}
		src.Client = &http.Client{Transport: githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			response := githubTestResponse(r, "")
			response.Body, response.ContentLength = body, length
			return response, nil
		})}
		visits := 0
		err := src.walk(t.Context(), func(string, []byte, error) error { visits++; return nil })
		valid := length == -1 || length == int64(len(archive))
		if (err == nil) != valid || visits != map[bool]int{true: 1, false: 0}[valid] || !body.closed {
			t.Fatalf("length=%d visits=%d closed=%t error=%v", length, visits, body.closed, err)
		}
	}
}

func TestBitbucketDataCenterSourceRejectsRedirectAndCompression(t *testing.T) {
	for _, mode := range []string{"redirect", "gzip", "uncompressed"} {
		src := bitbucketDCTestSource()
		src.Token = "private-token"
		requests, configuredRedirects := 0, 0
		body := &bitbucketDCTrackedBody{Reader: strings.NewReader("secret-server-message")}
		configuredRedirect := func(*http.Request, []*http.Request) error { configuredRedirects++; return nil }
		src.Client = &http.Client{CheckRedirect: configuredRedirect, Transport: githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			requests++
			response := githubTestResponse(r, "")
			response.Body = body
			switch mode {
			case "redirect":
				response.StatusCode = http.StatusFound
				response.Header.Set("Location", "https://other.example.test/secret-target")
			case "gzip":
				response.Header.Set("Content-Encoding", "gzip")
			default:
				response.Uncompressed = true
			}
			return response, nil
		})}
		_, err := Lint("sqlite", WithBitbucketDataCenterSource(t.Context(), src))
		if err == nil || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), src.Token) || requests != 1 || configuredRedirects != 0 || !body.closed {
			t.Fatalf("unsafe response mode=%s requests=%d redirects=%d closed=%t error=%v", mode, requests, configuredRedirects, body.closed, err)
		}
		_ = src.Client.CheckRedirect(nil, nil)
		if configuredRedirects != 1 {
			t.Fatal("source mutated the configured client")
		}
	}
}

type bitbucketDCReadFunc func([]byte) (int, error)

func (f bitbucketDCReadFunc) Read(p []byte) (int, error) { return f(p) }

func TestBitbucketDataCenterSourceRedactsTransportAndBodyFailures(t *testing.T) {
	for _, bodyFailure := range []bool{false, true} {
		for _, cause := range []error{errors.New("https://user:secret@example.test/private?token=secret"), context.Canceled, context.DeadlineExceeded} {
			src := bitbucketDCTestSource()
			body := &bitbucketDCTrackedBody{Reader: bitbucketDCReadFunc(func([]byte) (int, error) { return 0, cause })}
			src.Client = &http.Client{Transport: githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if !bodyFailure {
					return nil, cause
				}
				response := githubTestResponse(r, "")
				response.Body, response.ContentLength = body, -1
				return response, nil
			})}
			_, err := Lint("sqlite", WithBitbucketDataCenterSource(t.Context(), src))
			if err == nil || strings.Contains(err.Error(), "secret") || bodyFailure && !body.closed {
				t.Fatalf("transport/body error leaked or lost close: %v", err)
			}
			if (cause == context.Canceled || cause == context.DeadlineExceeded) && !errors.Is(err, cause) {
				t.Fatalf("transport/body error lost context identity: %v", err)
			}
		}
	}
}

type bitbucketDCEndErrorReader struct {
	data []byte
}

func (r *bitbucketDCEndErrorReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	if len(r.data) == 0 {
		return n, errors.New("private final read error: secret-token")
	}
	return n, nil
}

func TestBitbucketDataCenterSourceKeepsFinalReadErrorSticky(t *testing.T) {
	src := bitbucketDCTestSource()
	archive := bitbucketDCTestArchive(t, "sql", map[string]string{"1_ok.sql": "SELECT 1;"})
	body := &bitbucketDCTrackedBody{Reader: &bitbucketDCEndErrorReader{data: archive}}
	src.Client = &http.Client{Transport: githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		response := githubTestResponse(r, "")
		response.Body, response.ContentLength = body, int64(len(archive))
		return response, nil
	})}
	visits := 0
	err := src.walk(t.Context(), func(string, []byte, error) error { visits++; return nil })
	if err == nil || strings.Contains(err.Error(), "secret") || visits != 0 || !body.closed {
		t.Fatalf("last footer read error was discarded: visits=%d closed=%t err=%v", visits, body.closed, err)
	}
}

func TestBitbucketDataCenterSourceHonorsCancellation(t *testing.T) {
	src := bitbucketDCTestSource()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	src.Client = &http.Client{Transport: githubRoundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("canceled source made a request")
		return nil, errors.New("unexpected")
	})}
	if _, err := Lint("sqlite", WithBitbucketDataCenterSource(ctx, src)); !errors.Is(err, context.Canceled) {
		t.Fatalf("initial cancellation lost: %v", err)
	}
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	body := &bitbucketDCTrackedBody{Reader: bitbucketDCReadFunc(func([]byte) (int, error) { cancel(); return 0, ctx.Err() })}
	src.Client.Transport = githubRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		response := githubTestResponse(r, "")
		response.Body, response.ContentLength = body, -1
		return response, nil
	})
	if _, err := Lint("sqlite", WithBitbucketDataCenterSource(ctx, src)); !errors.Is(err, context.Canceled) || !body.closed {
		t.Fatalf("body cancellation lost identity or close: %v", err)
	}
}

func TestGitSourceTokenRulePreservesProviderErrorsAndOrder(t *testing.T) {
	for _, provider := range []struct {
		name     string
		validate func(string, string) error
	}{
		{"github source", func(token, dir string) error {
			_, err := (GitHubSource{Owner: "owner", Repository: "repo", Commit: githubTestCommit, Token: token, Dir: dir}).validate()
			return err
		}},
		{"gitlab source", func(token, dir string) error {
			_, err := (GitLabSource{Project: "1", Commit: githubTestCommit, Token: token, Dir: dir}).validate()
			return err
		}},
		{"bitbucket source", func(token, dir string) error {
			_, err := (BitbucketSource{Workspace: "work", Repository: "repo", Commit: githubTestCommit, Token: token, Dir: dir}).validate()
			return err
		}},
		{bitbucketDCOrigin, func(token, dir string) error {
			source := bitbucketDCTestSource()
			source.Token, source.Dir = token, dir
			_, err := source.validate()
			return err
		}},
	} {
		if err := provider.validate("secret\n", ""); err == nil || err.Error() != provider.name+": Token must contain only visible ASCII characters" {
			t.Fatalf("provider %s changed token error: %v", provider.name, err)
		}
		if err := provider.validate("secret\n", "../unsafe"); err == nil || !strings.Contains(err.Error(), ": Dir ") {
			t.Fatalf("provider %s changed validation precedence: %v", provider.name, err)
		}
	}
}

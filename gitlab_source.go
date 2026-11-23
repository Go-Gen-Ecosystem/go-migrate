// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
)

// GitLabSource discovers SQL in a GitLab repository at a full 40-digit commit
// SHA. Project is a numeric project ID or an unescaped namespace/project path.
// Dir selects a repository directory; empty selects the root. BaseURL defaults
// to https://gitlab.com and may select a self-managed HTTPS instance, including
// an installation prefix. It must not include /api/v4, credentials, or queries.
//
// Token is an optional explicit PRIVATE-TOKEN for private repositories. It is
// never read from the environment. Client is copied with redirects disabled;
// nil uses a 30-second request timeout. Custom transports must honor context.
// All API requests and validated pagination remain on the configured instance.
// GitLab 17.1+ repository-tree keyset pagination is required.
//
// Discovery allows 100,000 entries and 32 MiB of tree JSON across directory
// validation and recursive listing. SQL is bounded to 10,000 files and 64 MiB,
// with four concurrent metadata requests or raw downloads. Hidden files and
// non-SQL files are skipped; visible symlinks and submodules are rejected.
// Sizes and Git blob SHA-1 identities are checked against the pinned tree.
// This trusts the authenticated API's commit-to-tree mapping, rather than a
// separately approved SHA-256 manifest. Execution uses the compiled catalog.
type GitLabSource struct {
	Project, Commit, Dir, BaseURL, Token string
	Client                               *http.Client
}

// WithGitLabSource loads a pinned GitLab SQL catalog during New or Lint.
// The last SQL source option selects the source; ctx controls all retrieval.
func WithGitLabSource(ctx context.Context, src GitLabSource) Option {
	return withCatalogSource(ctx, src)
}

const gitlabPageSize = 100

type gitlabTreeEntry struct {
	ID   string `json:"id"`
	Path string `json:"path"`
	Type string `json:"type"`
	Mode string `json:"mode"`
	size int64
}

func (s GitLabSource) validate() (string, error) {
	if !safeRepositoryPath(s.Project) || hiddenRepositoryPath(s.Project) {
		return "", errors.New("gitlab source: Project must be a numeric ID or unescaped namespace/project path")
	}
	if !strings.Contains(s.Project, "/") {
		id, err := strconv.ParseInt(s.Project, 10, 64)
		if err != nil || id <= 0 {
			return "", errors.New("gitlab source: Project must be a positive numeric ID or namespace/project path")
		}
	}
	for _, c := range s.Project {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '/' || c == '-' || c == '_' || c == '.' {
			continue
		}
		return "", errors.New("gitlab source: invalid Project path")
	}
	if !validGitObjectID(s.Commit) {
		return "", errors.New("gitlab source: Commit must be a full 40-digit hexadecimal commit SHA")
	}
	if s.Dir != "" && (!safeRepositoryPath(s.Dir) || hiddenRepositoryPath(s.Dir) || len(s.Dir) > 1024) {
		return "", errors.New("gitlab source: Dir must be a safe relative directory without hidden components, at most 1024 bytes")
	}
	for _, c := range s.Token {
		if c < '!' || c > '~' {
			return "", errors.New("gitlab source: Token must contain only visible ASCII characters")
		}
	}
	base := s.BaseURL
	if base == "" {
		base = "https://gitlab.com"
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Hostname() == "" || u.User != nil || u.Opaque != "" ||
		u.RawQuery != "" || u.ForceQuery || strings.Contains(base, "#") || u.RawPath != "" || strings.ContainsAny(u.Path, "\\%?#:\x00\r\n") {
		return "", errors.New("gitlab source: BaseURL must be an HTTPS instance URL without credentials, escapes, query, or fragment")
	}
	u.Path = strings.TrimSuffix(u.Path, "/")
	if u.Path != "" && (!safeRepositoryPath(strings.TrimPrefix(u.Path, "/")) || hiddenRepositoryPath(strings.TrimPrefix(u.Path, "/"))) {
		return "", errors.New("gitlab source: BaseURL has an unsafe installation prefix")
	}
	if strings.HasSuffix(u.Path, "/api/v4") {
		return "", errors.New("gitlab source: BaseURL must identify the instance, without /api/v4")
	}
	return u.String() + "/api/v4/projects/" + url.PathEscape(s.Project) + "/repository/", nil
}

func (s GitLabSource) walk(ctx context.Context, visit func(string, []byte, error) error) error {
	if ctx == nil {
		return errors.New("gitlab source: nil context")
	}
	base, err := s.validate()
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	client := sourceHTTPClient(s.Client)
	resp, err := s.request(ctx, client, http.MethodGet, base+"commits/"+strings.ToLower(s.Commit))
	if err != nil {
		return err
	}
	data, err := readGitLabBody(ctx, resp, 1<<20)
	if err != nil {
		return err
	}
	var commit struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(data, &commit) != nil || !strings.EqualFold(commit.ID, s.Commit) {
		return errors.New("gitlab source: commit response does not match pinned commit")
	}
	budget := gitlabTreeBudget{}
	if s.Dir != "" {
		parent := path.Dir(s.Dir)
		if parent == "." {
			parent = ""
		}
		siblings, err := s.listTree(ctx, client, base, parent, false, &budget)
		if err != nil {
			return err
		}
		found := false
		for _, entry := range siblings {
			if entry.Path == s.Dir {
				if found || entry.Type != "tree" || entry.Mode != "040000" || !validGitObjectID(entry.ID) {
					return errors.New("gitlab source: requested directory is duplicated or is not a tree")
				}
				found = true
			}
		}
		if !found {
			return errors.New("gitlab source: requested directory is missing")
		}
	}
	tree, err := s.listTree(ctx, client, base, s.Dir, true, &budget)
	if err != nil {
		return err
	}
	entries, err := s.selectEntries(tree)
	if err != nil {
		return err
	}
	// The tree API omits sizes. Obtain HEAD metadata first, without buffering
	// base64 JSON (which can also transcode non-UTF8 Git bytes). Validate the
	// aggregate before starting any SQL body downloads.
	var total int64
	err = walkRemoteResults(ctx, len(entries), 4, func(ctx context.Context, i int) ([]byte, error) {
		size, err := s.blobSize(ctx, client, base, entries[i])
		entries[i].size = size
		return nil, err
	}, func(i int, _ []byte, err error) error {
		if err != nil {
			return fmt.Errorf("%s: %w", entries[i].Path, err)
		}
		if entries[i].size > remoteDefaultMaxBytes-total {
			return errors.New("gitlab source: SQL catalog exceeds 64 MiB byte limit")
		}
		total += entries[i].size
		return nil
	})
	if err != nil {
		return err
	}
	return walkRemoteResults(ctx, len(entries), 4, func(ctx context.Context, i int) ([]byte, error) {
		entry := entries[i]
		resp, err := s.request(ctx, client, http.MethodGet, base+"blobs/"+strings.ToLower(entry.ID)+"/raw")
		if err != nil {
			return nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		data, err := readExactPayload(ctx, resp, entry.size, "gitlab source", "file metadata")
		if err != nil {
			return nil, err
		}
		if !gitBlobMatches(data, entry.ID) {
			return nil, errors.New("gitlab source: Git blob SHA does not match pinned tree")
		}
		return data, nil
	}, func(i int, data []byte, err error) error {
		name := entries[i].Path
		if s.Dir != "" {
			name = strings.TrimPrefix(name, s.Dir+"/")
		}
		return visit(name, data, err)
	})
}

type gitlabTreeBudget struct {
	bytes   int64
	entries int
}

func (s GitLabSource) listTree(ctx context.Context, client *http.Client, base, dir string, recursive bool, budget *gitlabTreeBudget) ([]gitlabTreeEntry, error) {
	query := url.Values{"ref": {strings.ToLower(s.Commit)}, "path": {dir}, "recursive": {strconv.FormatBool(recursive)}, "per_page": {strconv.Itoa(gitlabPageSize)}, "pagination": {"keyset"}}
	endpoint := base + "tree?" + query.Encode()
	seenPages := make(map[string]bool)
	names := make(map[string]bool)
	var tree []gitlabTreeEntry
	expectedTotal, expectedPages := -1, -1
	for endpoint != "" {
		if seenPages[endpoint] || len(seenPages) >= 2000 {
			return nil, errors.New("gitlab source: cyclic pagination or page limit exceeded")
		}
		seenPages[endpoint] = true
		resp, err := s.request(ctx, client, http.MethodGet, endpoint)
		if err != nil {
			return nil, err
		}
		next, nextErr := gitlabNextPage(resp.Header, endpoint, base+"tree", query)
		for header, expected := range map[string]*int{"X-Total": &expectedTotal, "X-Total-Pages": &expectedPages} {
			if value := resp.Header.Get(header); value != "" {
				n, err := strconv.Atoi(value)
				if err != nil || n < 0 || *expected >= 0 && *expected != n {
					nextErr = errors.New("gitlab source: inconsistent pagination totals")
				} else {
					*expected = n
				}
			}
		}
		data, err := readGitLabBody(ctx, resp, maxGitTreeBytes-budget.bytes)
		if err != nil {
			return nil, err
		}
		if nextErr != nil {
			return nil, nextErr
		}
		budget.bytes += int64(len(data))
		entries, err := decodeGitLabTree(data)
		if err != nil {
			return nil, err
		}
		if next != "" && len(entries) == 0 {
			return nil, errors.New("gitlab source: incomplete tree pagination page")
		}
		budget.entries += len(entries)
		if budget.entries > maxGitTreeEntries {
			return nil, errors.New("gitlab source: discovery exceeds 100000 tree entries")
		}
		for _, entry := range entries {
			if !safeRepositoryPath(entry.Path) || names[entry.Path] || dir != "" && !strings.HasPrefix(entry.Path, dir+"/") || !recursive && path.Dir(entry.Path) != pathOrDot(dir) {
				return nil, errors.New("gitlab source: duplicate, unsafe, or out-of-directory tree path")
			}
			names[entry.Path] = true
		}
		tree = append(tree, entries...)
		endpoint = next
	}
	if expectedTotal >= 0 && expectedTotal != len(tree) || expectedPages >= 0 && expectedPages != len(seenPages) && (expectedPages != 0 || len(tree) != 0) {
		return nil, errors.New("gitlab source: incomplete tree pagination totals")
	}
	return tree, nil
}

func pathOrDot(p string) string {
	if p == "" {
		return "."
	}
	return p
}

// Do not allocate an arbitrary number of records before enforcing per_page.
func decodeGitLabTree(data []byte) ([]gitlabTreeEntry, error) {
	invalid := errors.New("gitlab source: invalid tree JSON response")
	d := json.NewDecoder(bytes.NewReader(data))
	if opening, err := d.Token(); err != nil || opening != json.Delim('[') {
		return nil, invalid
	}
	entries := make([]gitlabTreeEntry, 0)
	for d.More() {
		if len(entries) >= gitlabPageSize {
			return nil, errors.New("gitlab source: tree page exceeds requested page size")
		}
		var entry gitlabTreeEntry
		if d.Decode(&entry) != nil {
			return nil, invalid
		}
		entries = append(entries, entry)
	}
	if closing, err := d.Token(); err != nil || closing != json.Delim(']') {
		return nil, invalid
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, invalid
	}
	return entries, nil
}

func (s GitLabSource) selectEntries(tree []gitlabTreeEntry) ([]gitlabTreeEntry, error) {
	names := make(map[string]gitlabTreeEntry, len(tree))
	for _, entry := range tree {
		if !safeRepositoryPath(entry.Path) || s.Dir != "" && !strings.HasPrefix(entry.Path, s.Dir+"/") {
			return nil, errors.New("gitlab source: unsafe or out-of-directory tree path")
		}
		if _, exists := names[entry.Path]; exists {
			return nil, errors.New("gitlab source: duplicate tree path")
		}
		names[entry.Path] = entry
	}
	var entries []gitlabTreeEntry
	for _, entry := range tree {
		name := entry.Path
		if s.Dir != "" {
			name = strings.TrimPrefix(name, s.Dir+"/")
		}
		if hiddenRepositoryPath(name) {
			continue
		}
		if !validGitObjectID(entry.ID) {
			return nil, errors.New("gitlab source: invalid tree object SHA")
		}
		for parent := path.Dir(entry.Path); parent != pathOrDot(s.Dir); parent = path.Dir(parent) {
			p, exists := names[parent]
			if !exists || p.Type != "tree" || p.Mode != "040000" {
				return nil, errors.New("gitlab source: incomplete tree has a missing or non-directory parent")
			}
		}
		switch {
		case entry.Type == "tree" && entry.Mode == "040000":
			continue
		case entry.Type == "blob" && (entry.Mode == "100644" || entry.Mode == "100755"):
		default:
			return nil, errors.New("gitlab source: symlinks, submodules and unsupported tree modes are not allowed")
		}
		if !strings.EqualFold(path.Ext(name), ".sql") {
			continue
		}
		if len(entries) >= remoteMaxFiles {
			return nil, errors.New("gitlab source: SQL catalog exceeds 10000 files")
		}
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool { return remotePathLess(entries[i].Path, entries[j].Path) })
	return entries, nil
}

func (s GitLabSource) request(ctx context.Context, client *http.Client, method, endpoint string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, nil)
	if err != nil {
		return nil, errors.New("gitlab source: cannot construct HTTPS request")
	}
	req.Header.Set("Accept", "application/json")
	if strings.HasSuffix(req.URL.Path, "/raw") {
		req.Header.Set("Accept", "application/octet-stream")
	}
	req.Header.Set("Accept-Encoding", "identity")
	if s.Token != "" {
		req.Header.Set("PRIVATE-TOKEN", s.Token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, sourceReadError(ctx, err, "gitlab source")
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("gitlab source: HTTP status %d", resp.StatusCode)
	}
	return resp, nil
}

func readGitLabBody(ctx context.Context, resp *http.Response, limit int64) ([]byte, error) {
	defer func() { _ = resp.Body.Close() }()
	if limit < 0 || resp.ContentLength > limit {
		return nil, errors.New("gitlab source: API response exceeds metadata byte limit")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, sourceReadError(ctx, err, "gitlab source")
	}
	if int64(len(data)) > limit {
		return nil, errors.New("gitlab source: API response exceeds metadata byte limit")
	}
	if resp.ContentLength >= 0 && resp.ContentLength != int64(len(data)) {
		return nil, errors.New("gitlab source: incomplete API response body")
	}
	return data, nil
}

func (s GitLabSource) blobSize(ctx context.Context, client *http.Client, base string, entry gitlabTreeEntry) (int64, error) {
	endpoint := base + "files/" + url.PathEscape(entry.Path) + "?ref=" + strings.ToLower(s.Commit)
	resp, err := s.request(ctx, client, http.MethodHead, endpoint)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	size, err := strconv.ParseInt(resp.Header.Get("X-Gitlab-Size"), 10, 64)
	if err != nil || size < 0 || size > remoteDefaultMaxBytes || !strings.EqualFold(resp.Header.Get("X-Gitlab-Blob-Id"), entry.ID) {
		return 0, errors.New("gitlab source: file metadata has an invalid size or blob SHA differs from pinned tree")
	}
	return size, nil
}

// Accept only a keyset cursor on the exact immutable listing. No advertised
// URL can change instance, project, directory, ref or pagination parameters.
func gitlabNextPage(headers http.Header, current, treeEndpoint string, fixed url.Values) (string, error) {
	invalid := errors.New("gitlab source: unsafe or inconsistent pagination link")
	base, _ := url.Parse(treeEndpoint)
	var next string
	for _, line := range headers.Values("Link") {
		for _, part := range strings.Split(line, ",") {
			part = strings.TrimSpace(part)
			target, attrs, found := strings.Cut(part, ">")
			if !found || !strings.HasPrefix(target, "<") {
				return "", invalid
			}
			rel := ""
			for _, attr := range strings.Split(attrs, ";") {
				key, value, found := strings.Cut(strings.TrimSpace(attr), "=")
				if found && key == "rel" {
					if rel != "" {
						return "", invalid
					}
					rel = strings.Trim(value, "\"")
				}
			}
			if rel != "next" {
				continue
			}
			if next != "" {
				return "", invalid
			}
			u, err := url.Parse(strings.TrimPrefix(target, "<"))
			if err != nil || u.Scheme != base.Scheme || u.Host != base.Host || u.User != nil || u.Fragment != "" || u.Opaque != "" || u.EscapedPath() != base.EscapedPath() {
				return "", invalid
			}
			q, err := url.ParseQuery(u.RawQuery)
			if err != nil || len(q["page_token"]) != 1 || q.Get("page_token") == "" || len(q.Get("page_token")) > 4096 {
				return "", invalid
			}
			for key := range q {
				if key != "page_token" && fixed[key] == nil {
					return "", invalid
				}
			}
			for key, values := range fixed {
				// GitLab may omit parameters equal to the documented defaults.
				// Restore them before cycle detection/canonical requests.
				if len(q[key]) == 0 && (key == "path" && values[0] == "" || key == "recursive" && values[0] == "false") {
					q.Set(key, values[0])
				}
				if len(q[key]) != 1 || q.Get(key) != values[0] {
					return "", invalid
				}
			}
			next = treeEndpoint + "?" + q.Encode()
			if next == current {
				return "", invalid
			}
		}
	}
	// Keyset pagination intentionally has no numeric X-Next-Page. Refuse a
	// contradictory offset continuation rather than silently dropping it.
	if headers.Get("X-Next-Page") != "" || headers.Get("X-Next-Cursor") != "" && next == "" {
		return "", invalid
	}
	return next, nil
}

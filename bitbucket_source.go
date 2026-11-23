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

// BitbucketSource discovers SQL in Bitbucket Cloud at an immutable, full
// 40-digit Git commit SHA. Dir selects a repository directory; empty selects
// the root. Hidden paths and non-SQL files are skipped. Symlinks, submodules,
// unsupported file attributes and LFS redirects are rejected.
//
// Token is an optional explicit bearer token with repository read access;
// no credentials are read from the environment. All GETs remain on
// https://api.bitbucket.org. Client is copied with redirects disabled; nil
// uses a 30-second request timeout. Custom transports must honor cancellation.
//
// Discovery is bounded to 100,000 entries and 32 MiB of directory JSON, then
// 10,000 SQL files and 64 MiB of SQL. Four downloads run at most concurrently,
// with all started workers canceled and joined before returning. Sizes and
// each listed entry's commit/path binding are checked before raw downloads.
// Bitbucket does not expose a Git blob digest in this source API: integrity
// relies on its authenticated immutable-commit/path/content mapping, without
// an independent SHA-256 manifest or invented ETag hash semantics. Execution
// uses the compiled catalog and requires no further network access.
type BitbucketSource struct {
	Workspace, Repository, Commit, Dir, Token string
	Client                                    *http.Client
}

// WithBitbucketSource loads a pinned Bitbucket Cloud SQL catalog during New or
// Lint. The last SQL source option selects the source; ctx bounds retrieval.
func WithBitbucketSource(ctx context.Context, src BitbucketSource) Option {
	return withCatalogSource(ctx, src)
}

const bitbucketPageSize = 100

type bitbucketEntry struct {
	Type       string    `json:"type"`
	Path       string    `json:"path"`
	Size       *int64    `json:"size"`
	Attributes *[]string `json:"attributes"`
	Commit     struct {
		Hash string `json:"hash"`
	} `json:"commit"`
}

type bitbucketPage struct {
	Values []bitbucketEntry
	Next   string
	Size   *int64
}

// Bound records before allocation and reject missing/truncated listings rather
// than interpreting an arbitrary successful JSON response as an empty catalog.
func (p *bitbucketPage) UnmarshalJSON(data []byte) error {
	invalid := errors.New("invalid directory page")
	d := json.NewDecoder(bytes.NewReader(data))
	if opening, err := d.Token(); err != nil || opening != json.Delim('{') {
		return invalid
	}
	seen := make(map[string]bool)
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if err != nil || !ok || seen[name] {
			return invalid
		}
		seen[name] = true
		switch name {
		case "values":
			if opening, err := d.Token(); err != nil || opening != json.Delim('[') {
				return invalid
			}
			p.Values = make([]bitbucketEntry, 0)
			for d.More() {
				if len(p.Values) >= bitbucketPageSize {
					return invalid
				}
				var entry bitbucketEntry
				if d.Decode(&entry) != nil {
					return invalid
				}
				p.Values = append(p.Values, entry)
			}
			if closing, err := d.Token(); err != nil || closing != json.Delim(']') {
				return invalid
			}
		case "next":
			err = d.Decode(&p.Next)
		case "size":
			err = d.Decode(&p.Size)
		default:
			var ignored json.RawMessage
			err = d.Decode(&ignored)
		}
		if err != nil {
			return invalid
		}
	}
	if closing, err := d.Token(); err != nil || closing != json.Delim('}') || p.Values == nil {
		return invalid
	}
	if _, err := d.Token(); err != io.EOF {
		return invalid
	}
	return nil
}

func (s BitbucketSource) validate() (string, error) {
	for _, name := range []string{s.Workspace, s.Repository} {
		if name == "" || len(name) > 100 || name == "." || name == ".." {
			return "", errors.New("bitbucket source: invalid workspace or repository name")
		}
		for _, c := range name {
			if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' {
				continue
			}
			return "", errors.New("bitbucket source: invalid workspace or repository name")
		}
	}
	if !validGitObjectID(s.Commit) {
		return "", errors.New("bitbucket source: Commit must be a full 40-digit hexadecimal commit SHA")
	}
	if s.Dir != "" && (!safeRepositoryPath(s.Dir) || hiddenRepositoryPath(s.Dir)) {
		return "", errors.New("bitbucket source: Dir must be a safe relative directory without hidden components")
	}
	for _, c := range s.Token {
		if c < '!' || c > '~' {
			return "", errors.New("bitbucket source: Token must contain only visible ASCII characters")
		}
	}
	return "https://api.bitbucket.org/2.0/repositories/" + s.Workspace + "/" + s.Repository + "/", nil
}

func (s BitbucketSource) walk(ctx context.Context, visit func(string, []byte, error) error) error {
	if ctx == nil {
		return errors.New("bitbucket source: nil context")
	}
	base, err := s.validate()
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	client := sourceHTTPClient(s.Client)
	resp, err := s.request(ctx, client, base+"commit/"+strings.ToLower(s.Commit))
	if err != nil {
		return err
	}
	data, err := readBitbucketMetadata(ctx, resp, 1<<20)
	if err != nil {
		return err
	}
	var commit struct {
		Hash string `json:"hash"`
	}
	if json.Unmarshal(data, &commit) != nil || !strings.EqualFold(commit.Hash, s.Commit) {
		return errors.New("bitbucket source: commit response does not match pinned commit")
	}
	files, err := s.discover(ctx, client, base)
	if err != nil {
		return err
	}
	return walkRemoteResults(ctx, len(files), 4, func(ctx context.Context, i int) ([]byte, error) {
		entry := files[i]
		resp, err := s.request(ctx, client, bitbucketContentURL(base, s.Commit, entry.Path))
		if err != nil {
			return nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		return readExactPayload(ctx, resp, *entry.Size, "bitbucket source", "directory metadata")
	}, func(i int, data []byte, err error) error {
		name := files[i].Path
		if s.Dir != "" {
			name = strings.TrimPrefix(name, s.Dir+"/")
		}
		return visit(name, data, err)
	})
}

func bitbucketContentURL(base, commit, name string) string {
	return base + "src/" + strings.ToLower(commit) + "/" + (&url.URL{Path: name}).EscapedPath()
}

type bitbucketBudget struct {
	bytes          int64
	entries, pages int
}

func (s BitbucketSource) discover(ctx context.Context, client *http.Client, base string) ([]bitbucketEntry, error) {
	budget := bitbucketBudget{}
	if s.Dir != "" {
		resp, err := s.request(ctx, client, bitbucketContentURL(base, s.Commit, s.Dir)+"/?format=meta")
		if err != nil {
			return nil, err
		}
		data, err := readBitbucketMetadata(ctx, resp, maxGitTreeBytes)
		if err != nil {
			return nil, err
		}
		budget.bytes += int64(len(data))
		var selected bitbucketEntry
		if json.Unmarshal(data, &selected) != nil || selected.Type != "commit_directory" || selected.Path != s.Dir || !strings.EqualFold(selected.Commit.Hash, s.Commit) || selected.Attributes != nil && len(*selected.Attributes) != 0 {
			return nil, errors.New("bitbucket source: selected directory metadata is missing, unpinned, or not a directory")
		}
	}
	directories := []string{s.Dir}
	var files []bitbucketEntry
	var total int64
	for i := 0; i < len(directories); i++ {
		dir := directories[i]
		entries, err := s.listDirectory(ctx, client, base, dir, &budget)
		if err != nil {
			return nil, err
		}
		sort.Slice(entries, func(i, j int) bool { return remotePathLess(entries[i].Path, entries[j].Path) })
		for _, entry := range entries {
			if !safeRepositoryPath(entry.Path) || path.Dir(entry.Path) != pathOrDot(dir) || !strings.EqualFold(entry.Commit.Hash, s.Commit) {
				return nil, errors.New("bitbucket source: unsafe, out-of-directory, or unpinned entry")
			}
			if hiddenRepositoryPath(entry.Path) {
				continue
			}
			switch entry.Type {
			case "commit_directory":
				if entry.Attributes != nil && len(*entry.Attributes) != 0 {
					return nil, errors.New("bitbucket source: unsupported directory attributes")
				}
				directories = append(directories, entry.Path)
			case "commit_file":
				if entry.Attributes == nil {
					return nil, errors.New("bitbucket source: file attributes are missing")
				}
				for _, attribute := range *entry.Attributes {
					if attribute != "binary" && attribute != "executable" {
						return nil, errors.New("bitbucket source: symlinks, submodules and unsupported file attributes are not allowed")
					}
				}
				if !strings.EqualFold(path.Ext(entry.Path), ".sql") {
					continue
				}
				if len(files) >= remoteMaxFiles || entry.Size == nil || *entry.Size < 0 || *entry.Size > remoteDefaultMaxBytes-total {
					return nil, errors.New("bitbucket source: SQL catalog exceeds file or byte limits, or has an invalid size")
				}
				total += *entry.Size
				files = append(files, entry)
			default:
				return nil, errors.New("bitbucket source: unsupported directory entry type")
			}
		}
	}
	sort.Slice(files, func(i, j int) bool { return remotePathLess(files[i].Path, files[j].Path) })
	return files, nil
}

func (s BitbucketSource) listDirectory(ctx context.Context, client *http.Client, base, dir string, budget *bitbucketBudget) ([]bitbucketEntry, error) {
	endpoint := bitbucketContentURL(base, s.Commit, dir)
	if !strings.HasSuffix(endpoint, "/") {
		endpoint += "/"
	}
	listingURL := endpoint
	endpoint += "?pagelen=" + strconv.Itoa(bitbucketPageSize)
	seenPages := make(map[string]bool)
	seenNames := make(map[string]bool)
	var entries []bitbucketEntry
	expectedTotal := int64(-1)
	for endpoint != "" {
		// Canonicalize only the cycle identity. Follow the original next URL
		// verbatim so an opaque cursor's wire encoding remains unchanged.
		pageURL, _ := url.Parse(endpoint)
		pageURL.RawQuery = pageURL.Query().Encode()
		pageIdentity := pageURL.String()
		if seenPages[pageIdentity] || budget.pages >= 2*maxGitTreeEntries+1 {
			return nil, errors.New("bitbucket source: cyclic pagination or directory page limit exceeded")
		}
		seenPages[pageIdentity] = true
		budget.pages++
		resp, err := s.request(ctx, client, endpoint)
		if err != nil {
			return nil, err
		}
		data, err := readBitbucketMetadata(ctx, resp, maxGitTreeBytes-budget.bytes)
		if err != nil {
			return nil, err
		}
		budget.bytes += int64(len(data))
		var page bitbucketPage
		if json.Unmarshal(data, &page) != nil {
			return nil, errors.New("bitbucket source: invalid or incomplete directory JSON")
		}
		if page.Size != nil {
			if *page.Size < 0 || expectedTotal >= 0 && expectedTotal != *page.Size {
				return nil, errors.New("bitbucket source: inconsistent directory pagination totals")
			}
			expectedTotal = *page.Size
		}
		if page.Next != "" && len(page.Values) == 0 {
			return nil, errors.New("bitbucket source: empty directory page advertises more entries")
		}
		budget.entries += len(page.Values)
		if budget.entries > maxGitTreeEntries {
			return nil, errors.New("bitbucket source: discovery exceeds 100000 entries")
		}
		for _, entry := range page.Values {
			if seenNames[entry.Path] {
				return nil, errors.New("bitbucket source: duplicate directory entry")
			}
			seenNames[entry.Path] = true
		}
		entries = append(entries, page.Values...)
		endpoint, err = bitbucketNext(page.Next, listingURL)
		if err != nil {
			return nil, err
		}
	}
	if expectedTotal >= 0 && expectedTotal != int64(len(entries)) {
		return nil, errors.New("bitbucket source: incomplete directory pagination totals")
	}
	return entries, nil
}

func bitbucketNext(next, listingURL string) (string, error) {
	if next == "" {
		return "", nil
	}
	invalid := errors.New("bitbucket source: unsafe directory pagination URL")
	if len(next) > 16384 {
		return "", invalid
	}
	u, err := url.Parse(next)
	expected, _ := url.Parse(listingURL)
	if err != nil || u.Scheme != expected.Scheme || u.Host != expected.Host || u.User != nil || u.Opaque != "" || u.Fragment != "" || u.ForceQuery || u.EscapedPath() != expected.EscapedPath() {
		return "", invalid
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(q["page"]) != 1 || q.Get("page") == "" || len(q.Get("page")) > 4096 {
		return "", invalid
	}
	for key, values := range q {
		if len(values) != 1 {
			return "", invalid
		}
		switch key {
		case "page":
		case "pagelen":
			n, err := strconv.Atoi(values[0])
			if err != nil || n <= 0 || n > bitbucketPageSize {
				return "", invalid
			}
		default:
			return "", invalid
		}
	}
	return next, nil
}

func (s BitbucketSource) request(ctx context.Context, client *http.Client, endpoint string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, errors.New("bitbucket source: cannot construct HTTPS request")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Encoding", "identity")
	if s.Token != "" {
		req.Header.Set("Authorization", "Bearer "+s.Token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, sourceReadError(ctx, err, "bitbucket source")
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("bitbucket source: HTTP status %d", resp.StatusCode)
	}
	return resp, nil
}

func readBitbucketMetadata(ctx context.Context, resp *http.Response, limit int64) ([]byte, error) {
	defer func() { _ = resp.Body.Close() }()
	if limit < 0 || resp.ContentLength > limit {
		return nil, errors.New("bitbucket source: API response exceeds metadata byte limit")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, sourceReadError(ctx, err, "bitbucket source")
	}
	if int64(len(data)) > limit {
		return nil, errors.New("bitbucket source: API response exceeds metadata byte limit")
	}
	if resp.ContentLength >= 0 && resp.ContentLength != int64(len(data)) {
		return nil, errors.New("bitbucket source: incomplete API response body")
	}
	return data, nil
}

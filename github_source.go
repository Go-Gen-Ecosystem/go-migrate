// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

import (
	"bytes"
	"context"
	"crypto/sha1" // Git's SHA-1 object identity, not a caller-approved SHA-256 manifest.
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path"
	"sort"
	"strings"

	"github.com/go-gen-ecosystem/go-migrate/internal/script"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
)

// GitHubSource discovers SQL in a GitHub.com repository at an immutable commit.
// Commit must be a full 40-digit hexadecimal Git commit SHA, never a branch or
// tag. Dir is a slash-separated repository subdirectory; empty selects the root.
// Hidden paths and non-SQL files are skipped, as with WithFS. Symlinks and
// submodules in the selected directory are rejected rather than followed.
//
// Token is an optional explicit bearer token for private repositories. No token
// is read from the environment. Client is copied, never modified; redirects are
// disabled and requests go only to https://api.github.com. A custom transport
// must honor request cancellation. Nil uses a 30-second request timeout.
//
// Discovery is limited to 100,000 tree entries, 32 MiB of tree JSON, 10,000 SQL
// files and 64 MiB of SQL. Four downloads run at most concurrently. Truncated
// or incomplete recursive trees fail closed instead of being used. Sizes and
// Git blob SHA-1 identities are verified before parsing. This relies on the
// authenticated GitHub API's commit/tree mapping; it is not a separately trusted
// SHA-256 manifest. The compiled catalog needs no network access to execute.
type GitHubSource struct {
	Owner, Repository, Commit, Dir, Token string
	Client                                *http.Client
}

// WithGitHubSource loads a pinned GitHub SQL catalog during New or Lint.
// ctx controls retrieval. The last WithFS, WithRemoteSource or WithGitHubSource
// option selects the SQL source.
func WithGitHubSource(ctx context.Context, src GitHubSource) Option {
	return func(o *options) {
		o.loadSQL = func(lx script.Lexical) (*source.Set, error) {
			return source.LoadManifest(lx, func(visit func(string, []byte, error) error) error {
				return src.walk(ctx, visit)
			})
		}
	}
}

const (
	githubMaxTreeBytes   = 32 << 20
	githubMaxTreeEntries = 100000
)

type githubTreeEntry struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	Type string `json:"type"`
	SHA  string `json:"sha"`
	Size *int64 `json:"size"`
}

type githubTreeResponse struct {
	SHA       string
	Truncated *bool
	Tree      []githubTreeEntry
}

// Bound the decoded records as well as the wire bytes: millions of tiny JSON
// entries must not allocate millions of structs before the entry cap is checked.
func (tree *githubTreeResponse) UnmarshalJSON(data []byte) error {
	d := json.NewDecoder(bytes.NewReader(data))
	opening, err := d.Token()
	if err != nil || opening != json.Delim('{') {
		return errors.New("invalid tree object")
	}
	seen := make(map[string]bool)
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return err
		}
		name, ok := key.(string)
		if !ok || seen[name] {
			return errors.New("invalid or duplicate tree field")
		}
		seen[name] = true
		switch name {
		case "sha":
			err = d.Decode(&tree.SHA)
		case "truncated":
			err = d.Decode(&tree.Truncated)
		case "tree":
			opening, err = d.Token()
			if err != nil || opening != json.Delim('[') {
				return errors.New("invalid tree entries")
			}
			tree.Tree = make([]githubTreeEntry, 0)
			for d.More() {
				if len(tree.Tree) >= githubMaxTreeEntries {
					return errors.New("tree exceeds entry cap")
				}
				var entry githubTreeEntry
				if err := d.Decode(&entry); err != nil {
					return err
				}
				tree.Tree = append(tree.Tree, entry)
			}
			_, err = d.Token()
		default:
			var ignored json.RawMessage
			err = d.Decode(&ignored)
		}
		if err != nil {
			return err
		}
	}
	_, err = d.Token()
	return err
}

func (s GitHubSource) walk(ctx context.Context, visit func(string, []byte, error) error) error {
	if ctx == nil {
		return errors.New("github source: nil context")
	}
	if err := s.validate(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	client := sourceHTTPClient(s.Client)
	base := "https://api.github.com/repos/" + s.Owner + "/" + s.Repository + "/git/"
	var commit struct {
		SHA  string `json:"sha"`
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if err := s.readJSON(ctx, client, base+"commits/"+strings.ToLower(s.Commit), 1<<20, &commit); err != nil {
		return err
	}
	if !strings.EqualFold(commit.SHA, s.Commit) || !githubSHA(commit.Tree.SHA) {
		return errors.New("github source: commit response does not match pinned commit or has an invalid tree SHA")
	}
	var tree githubTreeResponse
	if err := s.readJSON(ctx, client, base+"trees/"+strings.ToLower(commit.Tree.SHA)+"?recursive=1", githubMaxTreeBytes, &tree); err != nil {
		return err
	}
	if !strings.EqualFold(tree.SHA, commit.Tree.SHA) || tree.Truncated == nil || *tree.Truncated || tree.Tree == nil {
		return errors.New("github source: incomplete tree or tree SHA does not match pinned commit")
	}
	entries, err := s.selectEntries(tree.Tree)
	if err != nil {
		return err
	}
	return s.walkBlobs(ctx, client, base, entries, visit)
}

func (s GitHubSource) validate() error {
	validName := func(name string, owner bool) bool {
		if name == "" || len(name) > 100 || name == "." || name == ".." {
			return false
		}
		for _, c := range name {
			if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || !owner && (c == '_' || c == '.') {
				continue
			}
			return false
		}
		return true
	}
	if !validName(s.Owner, true) || !validName(s.Repository, false) {
		return errors.New("github source: invalid GitHub owner or repository name")
	}
	if !githubSHA(s.Commit) {
		return errors.New("github source: Commit must be a full 40-digit hexadecimal commit SHA")
	}
	if s.Dir != "" && (!githubSafePath(s.Dir) || githubHiddenPath(s.Dir)) {
		return errors.New("github source: Dir must be a safe relative directory without hidden components")
	}
	for _, c := range s.Token {
		if c < '!' || c > '~' {
			return errors.New("github source: Token must contain only visible ASCII characters")
		}
	}
	return nil
}

func githubSHA(s string) bool {
	if len(s) != sha1.Size*2 {
		return false
	}
	var digest [sha1.Size]byte
	_, err := hex.Decode(digest[:], []byte(s))
	return err == nil
}

func githubSafePath(p string) bool {
	return len(p) <= 4096 && fs.ValidPath(p) && p != "." && !strings.ContainsAny(p, "\\%?#:\x00\r\n")
}

func githubHiddenPath(p string) bool {
	for component := range strings.SplitSeq(p, "/") {
		if strings.HasPrefix(component, ".") {
			return true
		}
	}
	return false
}

func (s GitHubSource) selectEntries(tree []githubTreeEntry) ([]githubTreeEntry, error) {
	if len(tree) > githubMaxTreeEntries {
		return nil, errors.New("github source: tree exceeds 100000 entries")
	}
	names := make(map[string]int)
	for i, entry := range tree {
		// The recursive response also includes unrelated repository directories.
		// Their filenames need not meet the migration source's path policy.
		if s.Dir != "" && entry.Path != s.Dir && !strings.HasPrefix(entry.Path, s.Dir+"/") && !strings.HasPrefix(s.Dir, entry.Path+"/") {
			continue
		}
		if _, exists := names[entry.Path]; exists {
			return nil, errors.New("github source: duplicate tree path")
		}
		names[entry.Path] = i
	}
	if s.Dir != "" {
		i, exists := names[s.Dir]
		if !exists || tree[i].Type != "tree" || tree[i].Mode != "040000" || !githubSHA(tree[i].SHA) {
			return nil, errors.New("github source: requested directory is missing or is not a tree")
		}
	}
	var entries []githubTreeEntry
	var total int64
	for _, entry := range tree {
		name := entry.Path
		if s.Dir != "" {
			var found bool
			name, found = strings.CutPrefix(name, s.Dir+"/")
			if !found {
				continue
			}
		}
		if !githubSafePath(entry.Path) {
			return nil, errors.New("github source: unsafe tree path")
		}
		if githubHiddenPath(name) {
			continue
		}
		if !githubSHA(entry.SHA) {
			return nil, errors.New("github source: invalid object SHA")
		}
		for parent := path.Dir(entry.Path); parent != "."; parent = path.Dir(parent) {
			i, exists := names[parent]
			if !exists || tree[i].Type != "tree" || tree[i].Mode != "040000" {
				return nil, errors.New("github source: tree has a missing or non-directory parent")
			}
		}
		switch {
		case entry.Type == "tree" && entry.Mode == "040000":
			continue
		case entry.Type == "blob" && (entry.Mode == "100644" || entry.Mode == "100755"):
		default:
			return nil, errors.New("github source: symlinks, submodules and unsupported tree modes are not allowed")
		}
		if !strings.EqualFold(path.Ext(name), ".sql") {
			continue
		}
		if len(entries) >= remoteMaxFiles || entry.Size == nil || *entry.Size < 0 || *entry.Size > remoteDefaultMaxBytes-total {
			return nil, errors.New("github source: SQL catalog exceeds file or byte limits, or has an invalid size")
		}
		total += *entry.Size
		entry.Path = name
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool { return remotePathLess(entries[i].Path, entries[j].Path) })
	return entries, nil
}

func (s GitHubSource) request(ctx context.Context, client *http.Client, endpoint, accept string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, errors.New("github source: cannot construct HTTPS request")
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if s.Token != "" {
		req.Header.Set("Authorization", "Bearer "+s.Token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, sourceReadError(ctx, err, "github source")
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("github source: HTTP status %d", resp.StatusCode)
	}
	return resp, nil
}

func (s GitHubSource) readJSON(ctx context.Context, client *http.Client, endpoint string, limit int64, target any) error {
	resp, err := s.request(ctx, client, endpoint, "application/vnd.github+json")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.ContentLength > limit {
		return errors.New("github source: API response exceeds metadata byte limit")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return sourceReadError(ctx, err, "github source")
	}
	if int64(len(data)) > limit {
		return errors.New("github source: API response exceeds metadata byte limit")
	}
	if err := json.Unmarshal(data, target); err != nil {
		return errors.New("github source: invalid API JSON response")
	}
	return nil
}

func (s GitHubSource) downloadBlob(ctx context.Context, client *http.Client, base string, entry githubTreeEntry) ([]byte, error) {
	resp, err := s.request(ctx, client, base+"blobs/"+strings.ToLower(entry.SHA), "application/vnd.github.raw+json")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := readExactPayload(ctx, resp, *entry.Size, "github source", "tree")
	if err != nil {
		return nil, err
	}
	h := sha1.New()
	_, _ = fmt.Fprintf(h, "blob %d\x00", len(data))
	_, _ = h.Write(data)
	if !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), entry.SHA) {
		return nil, errors.New("github source: Git blob SHA does not match tree")
	}
	return data, nil
}

func (s GitHubSource) walkBlobs(ctx context.Context, client *http.Client, base string, entries []githubTreeEntry, visit func(string, []byte, error) error) error {
	return walkRemoteResults(ctx, len(entries), 4, func(ctx context.Context, i int) ([]byte, error) {
		return s.downloadBlob(ctx, client, base, entries[i])
	}, func(i int, data []byte, err error) error {
		return visit(entries[i].Path, data, err)
	})
}

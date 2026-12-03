// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// BitbucketDataCenterSource loads a Git tar archive at a full 40-digit commit
// SHA from an explicitly trusted HTTPS Bitbucket Data Center installation.
// BaseURL names the installation root (an installation prefix is supported),
// without /rest/api/1.0, credentials, query or fragment. Project and Repository
// are bounded ASCII selectors; Project also accepts a leading ~ for personal
// repositories. Dir selects a safe relative repository directory, or the root
// when empty. Token is an optional explicit bearer credential, never read from
// the environment. Client is copied with redirects disabled; nil gives a
// 30-second request timeout. A custom transport must honor cancellation.
//
// The source requires Git tar's global PAX commit comment and validates archive
// framing and paths without extracting files. The authenticated installation is
// trusted for the commit-to-archive mapping; the comment is not independent
// cryptographic verification of Git blobs or a complete Git tree. Git archive
// attributes apply: export-ignore can omit files and export-subst or checkout
// conversion can alter bytes. Submodules are not traversed and their directory
// entries cannot be distinguished from ordinary directories. Visible symlinks
// and other unsupported tar types are rejected; hidden and non-SQL files are
// skipped. Select a directory whose archive view is the intended catalog.
//
// Retrieval permits 100,000 entries, 32 MiB of non-SQL archive bytes and 10,000
// SQL files totaling 64 MiB. Only SQL payloads are retained, then visited in
// directory component order after the complete archive is verified. Compiled
// execution requires no further network access. No subprocess or extraction is
// used. Missing commit headers or unsupported server archive layouts fail closed.
type BitbucketDataCenterSource struct {
	BaseURL, Project, Repository, Commit, Dir, Token string
	Client                                           *http.Client
}

// WithBitbucketDataCenterSource loads a pinned Data Center archive during New
// or Lint. The last SQL source option selects the catalog; ctx bounds retrieval.
func WithBitbucketDataCenterSource(ctx context.Context, src BitbucketDataCenterSource) Option {
	return withCatalogSource(ctx, src)
}

const (
	bitbucketDCPrefix          = "gomigrate-source/"
	bitbucketDCMaxArchiveBytes = remoteDefaultMaxBytes + maxGitTreeBytes
	bitbucketDCOrigin          = "bitbucket data center source"
)

func (s BitbucketDataCenterSource) validate() (string, error) {
	for i, selector := range []string{s.Project, s.Repository} {
		if selector == "" || len(selector) > 100 || selector == "." || selector == ".." || selector == "~" {
			return "", errors.New(bitbucketDCOrigin + ": invalid project or repository selector")
		}
		if i == 0 {
			project := strings.TrimPrefix(selector, "~")
			first := project[0]
			startsWithLetterOrDigit := first >= 'a' && first <= 'z' || first >= 'A' && first <= 'Z' || first >= '0' && first <= '9'
			if !startsWithLetterOrDigit {
				return "", errors.New(bitbucketDCOrigin + ": invalid project selector")
			}
		}
		for position, c := range selector {
			if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' ||
				(i == 0 && position == 0 && c == '~') {
				continue
			}
			return "", errors.New(bitbucketDCOrigin + ": invalid project or repository selector")
		}
	}
	if !validGitObjectID(s.Commit) {
		return "", errors.New(bitbucketDCOrigin + ": Commit must be a full 40-digit hexadecimal commit SHA")
	}
	if s.Dir != "" && (!safeRepositoryPath(s.Dir) || hiddenRepositoryPath(s.Dir) || strings.ContainsAny(s.Dir, "*[]")) {
		return "", errors.New(bitbucketDCOrigin + ": Dir must be a safe relative directory without hidden components or wildcards")
	}
	if err := validateGitSourceToken(bitbucketDCOrigin, s.Token); err != nil {
		return "", err
	}
	base, err := gitInstanceAPIURL(s.BaseURL, "/rest/api/1.0", bitbucketDCOrigin+": BaseURL")
	if err != nil {
		return "", err
	}
	endpoint, err := url.Parse(base + "/projects/" + url.PathEscape(s.Project) + "/repos/" + url.PathEscape(s.Repository) + "/archive")
	if err != nil {
		return "", errors.New(bitbucketDCOrigin + ": invalid archive endpoint")
	}
	query := url.Values{"at": {strings.ToLower(s.Commit)}, "format": {"tar"}, "prefix": {bitbucketDCPrefix}}
	if s.Dir != "" {
		query.Set("path", s.Dir)
	}
	endpoint.RawQuery = query.Encode()
	return endpoint.String(), nil
}

func (s BitbucketDataCenterSource) walk(ctx context.Context, visit func(string, []byte, error) error) error {
	if ctx == nil {
		return errors.New(bitbucketDCOrigin + ": nil context")
	}
	endpoint, err := s.validate()
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return errors.New(bitbucketDCOrigin + ": cannot construct HTTPS request")
	}
	req.Header.Set("Accept", "application/x-tar, application/octet-stream")
	req.Header.Set("Accept-Encoding", "identity")
	if s.Token != "" {
		req.Header.Set("Authorization", "Bearer "+s.Token)
	}
	resp, err := sourceHTTPClient(s.Client).Do(req)
	if err != nil {
		return sourceReadError(ctx, err, bitbucketDCOrigin)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: HTTP status %d", bitbucketDCOrigin, resp.StatusCode)
	}
	encodings := resp.Header.Values("Content-Encoding")
	if resp.Uncompressed || len(encodings) > 1 || len(encodings) == 1 && !strings.EqualFold(encodings[0], "identity") && encodings[0] != "" {
		return errors.New(bitbucketDCOrigin + ": compressed archive responses are unsupported")
	}
	if resp.ContentLength < -1 || resp.ContentLength > bitbucketDCMaxArchiveBytes {
		return errors.New(bitbucketDCOrigin + ": invalid or oversized archive response length")
	}
	body := &bitbucketDCBody{ctx: ctx, reader: resp.Body, length: resp.ContentLength}
	return readBitbucketDCArchive(ctx, body, strings.ToLower(s.Commit), s.Dir, func(name string, data []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return visit(name, data, nil)
	})
}

// Enforce a declared HTTP length at actual EOF, before the archive decoder
// publishes files. In particular a custom/chunked transport cannot silently
// substitute a shorter complete tar for the promised archive response.
type bitbucketDCBody struct {
	ctx           context.Context
	reader        io.Reader
	length, count int64
	terminal      error
}

func (r *bitbucketDCBody) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if r.terminal != nil {
		return 0, r.terminal
	}
	n, err := r.reader.Read(p)
	r.count += int64(n)
	if r.length >= 0 && (r.count > r.length || err == io.EOF && r.count != r.length) {
		r.terminal = io.ErrUnexpectedEOF
		return n, r.terminal
	}
	if err != nil && err != io.EOF {
		r.terminal = sourceReadError(r.ctx, err, bitbucketDCOrigin)
		return n, r.terminal
	}
	return n, err
}

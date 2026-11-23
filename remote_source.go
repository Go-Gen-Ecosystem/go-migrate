// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"sync"
	"time"
)

// RemoteFile identifies one SQL file in a trusted, caller-supplied manifest.
// Path is a slash-separated relative path with no hidden components, traversal,
// backslashes, or URL escape/query syntax. Size is the exact byte length, and
// SHA256 is the 64-digit hexadecimal digest of those bytes (either letter case).
// Obtain the manifest through a trusted channel; HTTPS alone does not establish
// that a changed manifest is an approved migration.
type RemoteFile struct {
	Path   string
	Size   int64
	SHA256 string
}

// RemoteSource loads a trusted SQL manifest over HTTPS during construction.
// Paths, size limits and digest encodings are checked before the first request.
// Each body must match its declared length and SHA-256 before it reaches the
// SQL scanner. Subsequent runs use the compiled catalog.
//
// Files are visited in fs.WalkDir component order, independently of download
// completion order. Only a sliding window of Concurrency files is downloaded.
// All started requests are canceled and joined before loading returns.
type RemoteSource struct {
	// BaseURL is an absolute HTTPS directory URL. A missing trailing slash is
	// added. Credentials, query strings, fragments, and escaped path separators
	// are not allowed.
	BaseURL string
	// Files is the complete trusted manifest; no remote listing is requested.
	Files []RemoteFile
	// Client supplies the transport, TLS configuration, timeout, and cookie jar.
	// It is copied, never modified. All redirects are disabled on that copy,
	// including when Client has its own redirect policy. Nil uses the default
	// transport with a 30-second timeout per request. A custom transport must
	// honor request cancellation so an early scanner error can join its workers.
	Client *http.Client
	// Concurrency defaults to 4. Values above 32 and negative values are invalid.
	Concurrency int
	// MaxBytes bounds the total SQL payload in the manifest. Zero defaults to
	// 64 MiB. Transport buffers, allocation overhead and the parsed catalog use
	// additional memory. One extra byte per file may be read to detect oversize.
	// Manifests are limited to 10,000 files, including zero-length files.
	MaxBytes int64
}

const (
	remoteDefaultMaxBytes = 64 << 20
	remoteMaxConcurrency  = 32
	remoteMaxFiles        = 10000
)

type remoteEntry struct {
	file RemoteFile
	hash [sha256.Size]byte
}

func (s RemoteSource) walk(ctx context.Context, visit func(name string, data []byte, readErr error) error) error {
	if ctx == nil {
		return errors.New("remote source: nil context")
	}
	base, entries, concurrency, err := s.validate()
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	client := sourceHTTPClient(s.Client)
	return walkRemoteResults(ctx, len(entries), concurrency, func(ctx context.Context, i int) ([]byte, error) {
		return downloadRemote(ctx, client, base, entries[i])
	}, func(i int, data []byte, err error) error {
		return visit(entries[i].file.Path, data, err)
	})
}

// Copy the caller's client before disabling redirects. A source credential
// belongs to its original host even when the caller usually follows redirects.
func sourceHTTPClient(configured *http.Client) *http.Client {
	client := http.Client{Timeout: 30 * time.Second}
	if configured != nil {
		client = *configured
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &client
}

// A bounded sliding window preserves directory walk order without retaining the
// entire downloaded catalog. Every started request is canceled and joined, even
// when the scanner or an earlier download fails.
func walkRemoteResults(ctx context.Context, count, concurrency int, download func(context.Context, int) ([]byte, error), visit func(int, []byte, error) error) error {
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
	}()
	type result struct {
		data []byte
		err  error
	}
	window := make([]chan result, min(concurrency, count))
	for slot := range window {
		ready := make(chan result)
		window[slot] = ready
		workers.Go(func() {
			// Reuse this slot only after its previous result has been consumed.
			for i := slot; i < count && ctx.Err() == nil; i += len(window) {
				data, err := download(ctx, i)
				select {
				case ready <- result{data, err}:
				case <-ctx.Done():
					return
				}
			}
		})
	}
	for i := range count {
		var downloaded result
		select {
		case <-ctx.Done():
			return ctx.Err()
		case downloaded = <-window[i%len(window)]:
		}
		if err := visit(i, downloaded.data, downloaded.err); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (s RemoteSource) validate() (*url.URL, []remoteEntry, int, error) {
	base, err := url.Parse(s.BaseURL)
	if err != nil || base.Scheme != "https" || base.Host == "" || base.Hostname() == "" ||
		base.Opaque != "" || base.User != nil || base.RawQuery != "" || base.ForceQuery || strings.Contains(s.BaseURL, "#") {
		return nil, nil, 0, errors.New("remote source: base URL must be absolute HTTPS without credentials, query, or fragment")
	}
	escapedPath := strings.ToLower(base.EscapedPath())
	if strings.Contains(escapedPath, "%2f") || strings.Contains(escapedPath, "%5c") || strings.Contains(base.Path, "\\") {
		return nil, nil, 0, errors.New("remote source: base URL must not contain escaped path separators or backslashes")
	}
	base.Path = strings.TrimSuffix(base.Path, "/") + "/"
	if base.RawPath != "" {
		base.RawPath = strings.TrimSuffix(base.RawPath, "/") + "/"
	}
	entries, concurrency, err := validateRemoteFiles(s.Files, s.MaxBytes, s.Concurrency)
	if err != nil {
		return nil, nil, 0, err
	}
	return base, entries, concurrency, nil
}

// Share path, size, identity and ordering rules across verified object sources.
func validateRemoteFiles(files []RemoteFile, maxBytes int64, concurrency int) ([]remoteEntry, int, error) {
	if maxBytes == 0 {
		maxBytes = remoteDefaultMaxBytes
	}
	if maxBytes < 0 {
		return nil, 0, errors.New("remote source: MaxBytes must not be negative")
	}
	if concurrency == 0 {
		concurrency = 4
	}
	if concurrency < 0 || concurrency > remoteMaxConcurrency {
		return nil, 0, errors.New("remote source: Concurrency must be between 1 and 32, or zero for the default")
	}
	if len(files) > remoteMaxFiles {
		return nil, 0, errors.New("remote source: manifest exceeds 10000 files")
	}
	entries := make([]remoteEntry, len(files))
	names := make(map[string]bool, len(files))
	var total int64
	for i, file := range files {
		if !fs.ValidPath(file.Path) || file.Path == "." || strings.ContainsAny(file.Path, "\\%?#:") ||
			!strings.EqualFold(path.Ext(file.Path), ".sql") {
			return nil, 0, fmt.Errorf("remote source: manifest entry %d has an unsafe or non-SQL path", i)
		}
		for component := range strings.SplitSeq(file.Path, "/") {
			if strings.HasPrefix(component, ".") || strings.ContainsAny(component, "\x00\r\n") {
				return nil, 0, fmt.Errorf("remote source: manifest entry %d has a hidden or unsafe path component", i)
			}
		}
		if names[file.Path] {
			return nil, 0, fmt.Errorf("remote source: duplicate manifest path %q", file.Path)
		}
		names[file.Path] = true
		// Subtract before adding: an adversarial int64 size cannot wrap total.
		if file.Size < 0 || file.Size > maxBytes-total || uint64(file.Size) > uint64(^uint(0)>>1) {
			return nil, 0, fmt.Errorf("remote source: manifest entry %d exceeds the byte limit or has an invalid size", i)
		}
		total += file.Size
		if len(file.SHA256) != sha256.Size*2 {
			return nil, 0, fmt.Errorf("remote source: manifest entry %d needs a SHA-256 hexadecimal digest", i)
		}
		if _, err := hex.Decode(entries[i].hash[:], []byte(file.SHA256)); err != nil {
			return nil, 0, fmt.Errorf("remote source: manifest entry %d has a non-hexadecimal SHA-256 digest", i)
		}
		entries[i].file = file
	}
	for _, entry := range entries {
		for parent := path.Dir(entry.file.Path); parent != "."; parent = path.Dir(parent) {
			if names[parent] {
				return nil, 0, fmt.Errorf("remote source: file/directory collision at %q", parent)
			}
		}
	}
	sort.Slice(entries, func(i, j int) bool { return remotePathLess(entries[i].file.Path, entries[j].file.Path) })
	return entries, min(concurrency, len(entries)), nil
}

// Compare components, not whole paths: fs.WalkDir visits a.sql/1.sql before
// a.sql.sql, even though '/' sorts after '.'.
func remotePathLess(a, b string) bool {
	for {
		ac, ar, _ := strings.Cut(a, "/")
		bc, br, _ := strings.Cut(b, "/")
		if ac != bc {
			return ac < bc
		}
		if ar == "" || br == "" {
			return ar < br
		}
		a, b = ar, br
	}
}

func downloadRemote(ctx context.Context, client *http.Client, base *url.URL, entry remoteEntry) ([]byte, error) {
	u := *base
	u.Path += entry.file.Path
	if u.RawPath != "" {
		u.RawPath += (&url.URL{Path: entry.file.Path}).EscapedPath()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, errors.New("remote source: cannot construct HTTPS request")
	}
	// Hashes and sizes describe the stored bytes, not a transparently decoded
	// representation selected by the default transport.
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := client.Do(req)
	if err != nil {
		return nil, sourceReadError(ctx, err, "remote source")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("remote source: HTTP status %d", resp.StatusCode)
	}
	data, err := readExactPayload(ctx, resp, entry.file.Size, "remote source", "manifest")
	if err != nil {
		return nil, err
	}
	if sha256.Sum256(data) != entry.hash {
		return nil, errors.New("remote source: SHA-256 does not match manifest")
	}
	return data, nil
}

// Check both the declared length and the end of the stream, including when
// a chunked response carries no Content-Length. The caller verifies the digest.
func readExactPayload(ctx context.Context, resp *http.Response, size int64, origin, metadata string) ([]byte, error) {
	return readExactBody(ctx, resp.Body, resp.ContentLength, size, origin, metadata)
}

func readExactBody(ctx context.Context, body io.Reader, contentLength, size int64, origin, metadata string) ([]byte, error) {
	if contentLength >= 0 && contentLength != size {
		return nil, fmt.Errorf("%s: response length does not match %s", origin, metadata)
	}
	data, err := readRemoteBody(body, size)
	if err != nil {
		return nil, sourceReadError(ctx, err, origin)
	}
	var extra [1]byte
	n, err := io.ReadFull(body, extra[:])
	if n != 0 {
		return nil, fmt.Errorf("%s: response exceeds %s size", origin, metadata)
	}
	if err != io.EOF {
		return nil, sourceReadError(ctx, err, origin)
	}
	return data, nil
}

// Use a single allocation for ordinary migrations. When the caller raises the
// budget for large files, grow as bytes arrive so a short response cannot
// force an allocation for the entire declared size.
func readRemoteBody(r io.Reader, size int64) ([]byte, error) {
	if size > remoteDefaultMaxBytes {
		var buf bytes.Buffer
		_, err := io.CopyN(&buf, r, size)
		return buf.Bytes(), err
	}
	data := make([]byte, int(size))
	_, err := io.ReadFull(r, data)
	return data, err
}

// Transport and body errors can embed full URLs, credentials, or arbitrary
// server text. Only stable context identities are safe to propagate.
func sourceReadError(ctx context.Context, err error, prefix string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return errors.New(prefix + ": HTTPS request or body read failed")
}

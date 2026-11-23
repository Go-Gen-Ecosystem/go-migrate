// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

// GCSSource loads an approved JSON manifest and SQL object generations from
// Google Cloud Storage. ManifestGeneration must be positive; latest-object
// reads are never used. ManifestSHA256 pins the exact manifest bytes through
// an independently approved SHA-256 digest.
//
// The manifest is a nonempty JSON array of required path, size, sha256 and
// generation fields. Generation is a quoted positive decimal int64 without
// leading zeros. SQL paths are relative to the manifest's parent directory;
// every object generation's size and SHA-256 are verified before parsing.
// The limits are 8 MiB of manifest JSON, 10,000 files, 64 MiB of SQL, 1,024-byte
// full object keys, and four concurrent SQL downloads.
//
// Client is an authenticated HTTP client. Nil uses google.DefaultClient with
// Application Default Credentials and the devstorage.read_only OAuth scope.
// The principal needs storage.objects.get on the manifest and SQL objects;
// no listing or writes are performed. The client is copied with redirects
// disabled; all object GETs target storage.googleapis.com. A custom transport
// must honor cancellation and preserve stored bytes. ctx bounds retrieval;
// all started workers are canceled and joined before construction returns.
type GCSSource struct {
	Bucket, ManifestKey, ManifestSHA256 string
	ManifestGeneration                  int64
	Client                              *http.Client
}

// WithGCSSource loads a generation-pinned GCS catalog during New or Lint.
// The last SQL source option selects the source. Execution uses its catalog.
func WithGCSSource(ctx context.Context, src GCSSource) Option { return withCatalogSource(ctx, src) }

const gcsReadOnlyScope = "https://www.googleapis.com/auth/devstorage.read_only"

func (s GCSSource) validate() ([sha256.Size]byte, error) {
	var hash [sha256.Size]byte
	alnum := func(c byte) bool { return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' }
	valid := len(s.Bucket) >= 3 && len(s.Bucket) <= 222 && alnum(s.Bucket[0]) && alnum(s.Bucket[len(s.Bucket)-1]) && net.ParseIP(s.Bucket) == nil
	for _, c := range s.Bucket {
		valid = valid && (c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.')
	}
	for component := range strings.SplitSeq(s.Bucket, ".") {
		valid = valid && len(component) > 0 && len(component) <= 63
	}
	if !valid {
		return hash, errors.New("gcs source: Bucket must be an ordinary GCS bucket name")
	}
	if s.ManifestGeneration <= 0 {
		return hash, errors.New("gcs source: ManifestGeneration must be positive")
	}
	return validateObjectManifestIdentity(s.ManifestKey, s.ManifestSHA256, "gcs source")
}

func (s GCSSource) walk(ctx context.Context, visit func(string, []byte, error) error) error {
	if ctx == nil {
		return errors.New("gcs source: nil context")
	}
	hash, err := s.validate()
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	client := s.Client
	if client == nil {
		client, err = google.DefaultClient(gcsCredentialContext(ctx), gcsReadOnlyScope)
		if err != nil {
			return sourceReadError(ctx, err, "gcs source: application default credentials")
		}
	}
	client = sourceHTTPClient(client)
	resp, err := s.getObject(ctx, client, s.ManifestKey, s.ManifestGeneration)
	if err != nil {
		return err
	}
	var length *int64
	if resp.ContentLength != -1 {
		length = &resp.ContentLength
	}
	manifest, err := readObjectManifest(ctx, resp.Body, length, hash, "gcs source")
	_ = resp.Body.Close()
	if err != nil {
		return err
	}
	files, generations, err := decodeObjectManifest(manifest, "gcs source", true)
	if err != nil {
		return err
	}
	entries, concurrency, err := validateRemoteFiles(files, 0, 0)
	if err != nil {
		return err
	}
	prefix, err := objectManifestPrefix(s.ManifestKey, entries, "gcs source")
	if err != nil {
		return err
	}
	return walkRemoteResults(ctx, len(entries), concurrency, func(ctx context.Context, i int) ([]byte, error) {
		entry := entries[i]
		resp, err := s.getObject(ctx, client, prefix+entry.file.Path, generations[entry.file.Path])
		if err != nil {
			return nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		return readVerifiedObject(ctx, resp.Body, resp.ContentLength, entry, "gcs source")
	}, func(i int, data []byte, err error) error { return visit(entries[i].file.Path, data, err) })
}

func (s GCSSource) getObject(ctx context.Context, client *http.Client, key string, generation int64) (*http.Response, error) {
	// generation is supplied by validated source configuration or the approved
	// strict manifest; this guard also prevents accidental latest-object reads.
	if generation <= 0 {
		return nil, errors.New("gcs source: object generation must be positive")
	}
	endpoint := "https://storage.googleapis.com/storage/v1/b/" + url.PathEscape(s.Bucket) + "/o/" + url.PathEscape(key) + "?alt=media&generation=" + strconv.FormatInt(generation, 10)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, errors.New("gcs source: cannot construct object request")
	}
	// GCS identity requests can trigger server-side gzip decompression. An
	// explicit gzip request preserves stored bytes and also prevents Go's
	// transport from transparently decoding the response.
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := client.Do(req)
	if err != nil {
		return nil, sourceReadError(ctx, err, "gcs source")
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("gcs source: HTTP status %d", resp.StatusCode)
	}
	if actual := resp.Header.Get("X-Goog-Generation"); actual != "" && actual != strconv.FormatInt(generation, 10) {
		_ = resp.Body.Close()
		return nil, errors.New("gcs source: response generation does not match pinned generation")
	}
	return resp, nil
}

// Older credential providers can create token requests with Background rather
// than the supplied context. Scope both those requests and normal object reads
// to this load, preserving any earlier per-request/worker cancellation.
func gcsCredentialContext(ctx context.Context) context.Context {
	client := http.DefaultClient
	if configured, ok := ctx.Value(oauth2.HTTPClient).(*http.Client); ok && configured != nil {
		client = configured
	}
	scoped := sourceHTTPClient(client)
	if scoped.Timeout == 0 {
		scoped.Timeout = 30 * time.Second
	}
	base := scoped.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	scoped.Transport = gcsContextTransport{ctx: ctx, base: base}
	return context.WithValue(ctx, oauth2.HTTPClient, scoped)
}

type gcsContextTransport struct {
	ctx  context.Context
	base http.RoundTripper
}

func (t gcsContextTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(req.Context())
	stop := context.AfterFunc(t.ctx, cancel)
	cleanup := func() { stop(); cancel() }
	resp, err := t.base.RoundTrip(req.Clone(ctx))
	if err != nil || resp == nil || resp.Body == nil {
		cleanup()
		return resp, err
	}
	// Keep the merged context alive while the caller consumes the body.
	resp.Body = &gcsContextBody{ReadCloser: resp.Body, cleanup: cleanup}
	return resp, nil
}

type gcsContextBody struct {
	io.ReadCloser
	once    sync.Once
	cleanup func()
}

func (b *gcsContextBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.once.Do(b.cleanup)
	}
	return n, err
}

func (b *gcsContextBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(b.cleanup)
	return err
}

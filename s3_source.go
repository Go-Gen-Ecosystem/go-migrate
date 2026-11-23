// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"path"
	"strings"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/go-gen-ecosystem/go-migrate/internal/script"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
)

// S3ObjectReader is implemented by *s3.Client. Custom implementations must honor
// cancellation and return the stored object bytes without content decoding.
type S3ObjectReader interface {
	GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

// S3Source loads an approved JSON manifest and SQL objects from an S3 bucket.
// ManifestSHA256 is the required, independently approved SHA-256 of the exact
// manifest bytes. The manifest is a nonempty JSON array of objects with required
// path, size and sha256 fields matching RemoteFile. Paths are relative to the
// manifest's parent directory; every SQL object is verified before parsing.
//
// Client defaults to the official AWS SDK v2 client with LoadDefaultConfig and
// its default credential and region providers (including IAM roles). Configure
// endpoints, credentials and SDK retries through the SDK/environment, never SQL
// source URLs. The principal needs s3:GetObject on the manifest and SQL objects;
// bucket listing is not used. SSE-KMS objects also need the relevant KMS access.
//
// Loading is bounded to 8 MiB of manifest JSON, 10,000 SQL files, 64 MiB of SQL
// and four concurrent SQL downloads. Object keys are at most 1,024 bytes. ctx
// controls the overall request/retry budget; the SDK defaults supply retries.
// All started workers are canceled and joined before construction returns.
type S3Source struct {
	Bucket, ManifestKey, ManifestSHA256 string
	Client                              S3ObjectReader
}

// WithS3Source loads a pinned S3 catalog during New or Lint. The last SQL source
// option selects the source. Execution uses the resulting verified catalog.
func WithS3Source(ctx context.Context, src S3Source) Option {
	return func(o *options) {
		o.loadSQL = func(lx script.Lexical) (*source.Set, error) {
			return source.LoadManifest(lx, func(visit func(string, []byte, error) error) error {
				return src.walk(ctx, visit)
			})
		}
	}
}

const s3MaxManifestBytes = 8 << 20

func (s S3Source) walk(ctx context.Context, visit func(string, []byte, error) error) error {
	if ctx == nil {
		return errors.New("s3 source: nil context")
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
		cfg, err := config.LoadDefaultConfig(ctx)
		if err != nil {
			return sourceReadError(ctx, err, "s3 source: AWS configuration")
		}
		client = s3.NewFromConfig(cfg)
	}
	manifest, err := s.readManifest(ctx, client, hash)
	if err != nil {
		return err
	}
	files, err := decodeS3Manifest(manifest)
	if err != nil {
		return err
	}
	entries, concurrency, err := validateRemoteFiles(files, 0, 0)
	if err != nil {
		return err
	}
	prefix := ""
	if parent := path.Dir(s.ManifestKey); parent != "." {
		prefix = parent + "/"
	}
	for _, entry := range entries {
		if len(prefix)+len(entry.file.Path) > 1024 {
			return errors.New("s3 source: SQL object key exceeds 1024 bytes")
		}
	}
	return walkRemoteResults(ctx, len(entries), concurrency, func(ctx context.Context, i int) ([]byte, error) {
		entry := entries[i]
		output, err := getS3Object(ctx, client, s.Bucket, prefix+entry.file.Path)
		if err != nil {
			return nil, err
		}
		defer func() { _ = output.Body.Close() }()
		length := int64(-1)
		if output.ContentLength != nil {
			length = *output.ContentLength
		}
		data, err := readExactBody(ctx, output.Body, length, entry.file.Size, "s3 source", "manifest")
		if err != nil {
			return nil, err
		}
		if sha256.Sum256(data) != entry.hash {
			return nil, errors.New("s3 source: SHA-256 does not match manifest")
		}
		return data, nil
	}, func(i int, data []byte, err error) error {
		return visit(entries[i].file.Path, data, err)
	})
}

func (s S3Source) validate() ([sha256.Size]byte, error) {
	var hash [sha256.Size]byte
	// Deliberately accept ordinary bucket names, not URLs or access point ARNs.
	validBucket := len(s.Bucket) >= 3 && len(s.Bucket) <= 63 && s.Bucket[0] != '.' && s.Bucket[0] != '-' &&
		s.Bucket[len(s.Bucket)-1] != '.' && s.Bucket[len(s.Bucket)-1] != '-' && !strings.Contains(s.Bucket, "..")
	for _, c := range s.Bucket {
		validBucket = validBucket && (c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '-')
	}
	if !validBucket {
		return hash, errors.New("s3 source: Bucket must be an ordinary S3 bucket name")
	}
	if !fs.ValidPath(s.ManifestKey) || s.ManifestKey == "." || len(s.ManifestKey) > 1024 || strings.ContainsAny(s.ManifestKey, "\\%?#:\x00\r\n") {
		return hash, errors.New("s3 source: ManifestKey must be a safe relative object key")
	}
	for component := range strings.SplitSeq(s.ManifestKey, "/") {
		if strings.HasPrefix(component, ".") {
			return hash, errors.New("s3 source: ManifestKey must not contain hidden components")
		}
	}
	if len(s.ManifestSHA256) != sha256.Size*2 {
		return hash, errors.New("s3 source: ManifestSHA256 must be a full SHA-256 hexadecimal digest")
	}
	if _, err := hex.Decode(hash[:], []byte(s.ManifestSHA256)); err != nil {
		return hash, errors.New("s3 source: ManifestSHA256 must be a full SHA-256 hexadecimal digest")
	}
	return hash, nil
}

func getS3Object(ctx context.Context, client S3ObjectReader, bucket, key string) (*s3.GetObjectOutput, error) {
	output, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: &bucket, Key: &key})
	if err != nil {
		return nil, sourceReadError(ctx, err, "s3 source")
	}
	if output == nil || output.Body == nil {
		return nil, errors.New("s3 source: missing object response body")
	}
	return output, nil
}

func (s S3Source) readManifest(ctx context.Context, client S3ObjectReader, hash [sha256.Size]byte) ([]byte, error) {
	output, err := getS3Object(ctx, client, s.Bucket, s.ManifestKey)
	if err != nil {
		return nil, err
	}
	defer func() { _ = output.Body.Close() }()
	if output.ContentLength != nil && (*output.ContentLength < 0 || *output.ContentLength > s3MaxManifestBytes) {
		return nil, errors.New("s3 source: manifest exceeds metadata byte limit or has invalid size")
	}
	data, err := io.ReadAll(io.LimitReader(output.Body, s3MaxManifestBytes+1))
	if err != nil {
		return nil, sourceReadError(ctx, err, "s3 source")
	}
	if len(data) > s3MaxManifestBytes {
		return nil, errors.New("s3 source: manifest exceeds metadata byte limit")
	}
	if output.ContentLength != nil && *output.ContentLength != int64(len(data)) {
		return nil, errors.New("s3 source: manifest length does not match response")
	}
	if sha256.Sum256(data) != hash {
		return nil, errors.New("s3 source: manifest SHA-256 does not match approved digest")
	}
	return data, nil
}

// Strict, bounded decoding distinguishes a declared zero-byte file from a
// missing size and prevents duplicate fields from changing the approved entry.
func decodeS3Manifest(data []byte) ([]RemoteFile, error) {
	invalid := errors.New("s3 source: invalid or incomplete JSON manifest")
	d := json.NewDecoder(bytes.NewReader(data))
	opening, err := d.Token()
	if err != nil || opening != json.Delim('[') {
		return nil, invalid
	}
	var files []RemoteFile
	for d.More() {
		if len(files) >= remoteMaxFiles {
			return nil, errors.New("s3 source: manifest exceeds 10000 files")
		}
		opening, err := d.Token()
		if err != nil || opening != json.Delim('{') {
			return nil, invalid
		}
		var file RemoteFile
		seen := make(map[string]bool, 3)
		for d.More() {
			key, err := d.Token()
			name, ok := key.(string)
			name = strings.ToLower(name)
			if err != nil || !ok || seen[name] {
				return nil, invalid
			}
			seen[name] = true
			switch name {
			case "path":
				err = d.Decode(&file.Path)
			case "size":
				var size *int64
				err = d.Decode(&size)
				if size == nil {
					return nil, invalid
				}
				file.Size = *size
			case "sha256":
				err = d.Decode(&file.SHA256)
			default:
				return nil, invalid
			}
			if err != nil {
				return nil, invalid
			}
		}
		if closing, err := d.Token(); err != nil || closing != json.Delim('}') || len(seen) != 3 {
			return nil, invalid
		}
		files = append(files, file)
	}
	if closing, err := d.Token(); err != nil || closing != json.Delim(']') || len(files) == 0 {
		return nil, invalid
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, invalid
	}
	return files, nil
}

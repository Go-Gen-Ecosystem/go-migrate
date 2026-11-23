// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"fmt"
	"io/fs"
	"net/url"
	"regexp"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

var manifestDigest = regexp.MustCompile(`^[a-fA-F0-9]{64}$`)
var s3Bucket = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

func (g *globals) parseS3Source(spec string) (*migrate.S3Source, error) {
	u, err := url.Parse(spec)
	if err != nil || u.Scheme != "s3" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Opaque != "" ||
		!s3Bucket.MatchString(u.Host) || !manifestDigest.MatchString(u.Fragment) {
		return nil, invalidS3Source()
	}
	key := strings.TrimPrefix(u.Path, "/")
	if !fs.ValidPath(key) || key == "." || strings.ContainsAny(key, `\:`) {
		return nil, invalidS3Source()
	}
	return &migrate.S3Source{Bucket: u.Host, ManifestKey: key, ManifestSHA256: u.Fragment, Client: g.s3Client}, nil
}

func invalidS3Source() error {
	// Never echo malformed source URLs, which may contain credentials.
	return fmt.Errorf("--s3-source requires s3://BUCKET/path/to/manifest.json#<64-hex-sha256> without credentials or query parameters: %w", migrate.ErrInvalidArgument)
}

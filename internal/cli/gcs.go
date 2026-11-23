// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"fmt"
	"io/fs"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

var gcsGeneration = regexp.MustCompile(`^[1-9][0-9]*$`)

func (g *globals) parseGCSSource(spec string) (*migrate.GCSSource, error) {
	u, err := url.Parse(spec)
	if err != nil || u.Scheme != "gs" || u.User != nil || u.Opaque != "" || u.Host == "" || !manifestDigest.MatchString(u.Fragment) {
		return nil, invalidGCSSource()
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(query) != 1 || len(query["generation"]) != 1 || !gcsGeneration.MatchString(query.Get("generation")) {
		return nil, invalidGCSSource()
	}
	generation, err := strconv.ParseInt(query.Get("generation"), 10, 64)
	if err != nil || generation <= 0 {
		return nil, invalidGCSSource()
	}
	key := strings.TrimPrefix(u.Path, "/")
	if !fs.ValidPath(key) || key == "." || strings.ContainsAny(key, `\:`) {
		return nil, invalidGCSSource()
	}
	return &migrate.GCSSource{Bucket: u.Host, ManifestKey: key, ManifestSHA256: u.Fragment, ManifestGeneration: generation, Client: g.gcsClient}, nil
}

func invalidGCSSource() error {
	// Do not echo malformed URLs; they may contain credentials or signed tokens.
	return fmt.Errorf("--gcs-source requires gs://BUCKET/path/to/manifest.json?generation=<positive-int64>#<64-hex-sha256> without credentials or other query parameters: %w", migrate.ErrInvalidArgument)
}

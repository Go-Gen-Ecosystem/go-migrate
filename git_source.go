// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

import (
	"crypto/sha1" // Git object identifiers use SHA-1.
	"encoding/hex"
	"fmt"
	"io/fs"
	"net/url"
	"strings"
)

const (
	maxGitTreeBytes   = 32 << 20
	maxGitTreeEntries = 100000
)

func validGitObjectID(s string) bool {
	if len(s) != sha1.Size*2 {
		return false
	}
	var digest [sha1.Size]byte
	_, err := hex.Decode(digest[:], []byte(s))
	return err == nil
}

func validateGitSourceToken(origin, token string) error {
	for _, c := range token {
		if c < '!' || c > '~' {
			return fmt.Errorf("%s: Token must contain only visible ASCII characters", origin)
		}
	}
	return nil
}

func safeRepositoryPath(p string) bool {
	return len(p) <= 4096 && fs.ValidPath(p) && p != "." && !strings.ContainsAny(p, "\\%?#:\x00\r\n")
}

func hiddenRepositoryPath(p string) bool {
	for component := range strings.SplitSeq(p, "/") {
		if strings.HasPrefix(component, ".") {
			return true
		}
	}
	return false
}

func gitBlobMatches(data []byte, identity string) bool {
	h := sha1.New()
	_, _ = fmt.Fprintf(h, "blob %d\x00", len(data))
	_, _ = h.Write(data)
	return strings.EqualFold(hex.EncodeToString(h.Sum(nil)), identity)
}

// Append a fixed API route to a validated installation root. Constructing API
// endpoints locally keeps tokens on the configured origin and prefix.
func gitInstanceAPIURL(instance, apiPath, field string) (string, error) {
	u, err := url.Parse(instance)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Hostname() == "" || u.User != nil || u.Opaque != "" ||
		u.RawQuery != "" || u.ForceQuery || strings.Contains(instance, "#") || u.RawPath != "" || strings.ContainsAny(u.Path, "\\%?#:\x00\r\n") {
		return "", fmt.Errorf("%s must be an HTTPS instance URL without credentials, escapes, query, or fragment", field)
	}
	u.Path = strings.TrimSuffix(u.Path, "/")
	if u.Path != "" && (!safeRepositoryPath(strings.TrimPrefix(u.Path, "/")) || hiddenRepositoryPath(strings.TrimPrefix(u.Path, "/"))) {
		return "", fmt.Errorf("%s has an unsafe installation prefix", field)
	}
	if strings.HasSuffix(u.Path, apiPath) {
		return "", fmt.Errorf("%s must identify the instance, without %s", field, apiPath)
	}
	return u.String() + apiPath, nil
}

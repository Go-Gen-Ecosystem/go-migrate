// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

import (
	"crypto/sha1" // Git object identifiers use SHA-1.
	"encoding/hex"
	"fmt"
	"io/fs"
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

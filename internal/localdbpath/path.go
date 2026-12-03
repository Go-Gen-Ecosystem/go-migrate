// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package localdbpath validates local disk filenames for embedded databases.
package localdbpath

import (
	"path/filepath"
	"strings"
)

// Resolve resolves a disk filename for an embedded database. A URI must have
// been decoded by the caller. No filesystem object is opened or created.
func Resolve(path string) (string, bool) {
	if path == "" || strings.TrimSpace(path) != path || strings.ContainsAny(path, "?#\x00") {
		return "", false
	}
	const separators = `/\`
	if len(path) > 1 && strings.ContainsRune(separators, rune(path[0])) && strings.ContainsRune(separators, rune(path[1])) {
		return "", false
	}
	volume := filepath.VolumeName(path)
	if strings.Contains(strings.TrimPrefix(path, volume), ":") || volume != "" && (len(volume) != 2 || !filepath.IsAbs(path)) {
		return "", false
	}
	filename, err := filepath.Abs(path)
	if err != nil {
		return "", false
	}
	// IsLocal rejects platform-specific reserved devices on Windows. Check the
	// whole path below its volume, including intermediate components.
	relative := strings.TrimPrefix(strings.TrimPrefix(filename, filepath.VolumeName(filename)), string(filepath.Separator))
	if relative == "" || !filepath.IsLocal(relative) {
		return "", false
	}
	return filename, true
}

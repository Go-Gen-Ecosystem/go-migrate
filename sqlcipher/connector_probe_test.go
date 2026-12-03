//go:build cgo && libsqlite3

// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package sqlcipher

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExternalCapabilityProbeDoesNotOpenTarget(t *testing.T) {
	directory := t.TempDir()
	t.Logf("project=go-migrate owner=%s resource=%s termination=test completion; testing.TempDir owns cleanup", t.Name(), directory)
	filename := filepath.Join(directory, "not-opened-by-probe.db")
	key := strings.Repeat("f1", 32)
	connector, err := newConnector(t.Context(), filename, key)
	if err != nil && !errors.Is(err, ErrUnsupported) {
		t.Fatal("capability probe returned an unexpected failure identity")
	}
	if connector != nil {
		for _, rendered := range []string{fmt.Sprintf("%v", connector), fmt.Sprintf("%+v", connector), fmt.Sprintf("%#v", connector)} {
			if strings.Contains(rendered, key) || strings.Contains(rendered, filename) {
				t.Fatal("connector formatting exposed private configuration")
			}
		}
	} else {
		db, err := Open(t.Context(), filename, key)
		if db != nil {
			_ = db.Close()
			t.Fatal("unsupported external library returned a target pool")
		}
		if !errors.Is(err, ErrUnsupported) {
			t.Fatal("unsupported external library fell through the public open path")
		}
	}
	if _, err := os.Stat(filename); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("capability probe or unsupported backend touched the target file")
	}
}

func TestCipherVersionIsExplicitlyVetted(t *testing.T) {
	for _, version := range []string{"4.12.0 community", "4.21.0 community", "4.12.1"} {
		if !supportedVersion(version) {
			t.Fatalf("supported cipher API rejected: %s", version)
		}
	}
	for _, version := range []any{"", "3.4.2", "4.11.9", "5.0.0", "4.21.0-rc", "4.21", "not SQLCipher", int64(4)} {
		if supportedVersion(version) {
			t.Fatal("unverified cipher version accepted")
		}
	}
}

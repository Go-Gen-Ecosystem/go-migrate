// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package testfixture

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFixtureLockContentionCancellationReacquisitionAndRemoval(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "fixture.lock")
	t.Logf("project=go-migrate; owner=%s; resource=%s; termination=test cleanup; exclusive empty lock directories only", t.Name(), lockPath)
	first, err := acquireDirectory(t.Context(), lockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := first(); err != nil {
			t.Error(err)
		}
	})
	owned, err := os.Lstat(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if second, err := acquireDirectory(ctx, lockPath); !errors.Is(err, context.DeadlineExceeded) || second != nil {
		t.Fatalf("contending acquisition took ownership: %v", err)
	}
	current, err := os.Lstat(lockPath)
	if err != nil || !os.SameFile(owned, current) {
		t.Fatal("canceled waiter changed the held lock")
	}
	if err := first(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("clean release left a lock artifact")
	}
	second, err := acquireDirectory(t.Context(), lockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := second(); err != nil {
			t.Error(err)
		}
	})
	if err := first(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(lockPath); err != nil {
		t.Fatal("idempotent old release removed a later owner's lock")
	}
	if err := second(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("reacquired lock was not removed")
	}
}

func TestFixtureLockReleaseRefusesReplacementAndForeignContents(t *testing.T) {
	base := t.TempDir()
	lockPath, retained := filepath.Join(base, "fixture.lock"), filepath.Join(base, "original.lock")
	release, err := acquireDirectory(t.Context(), lockPath)
	if err != nil {
		t.Fatal(err)
	}
	// Both exact directories stay in this test-owned base. Keeping the original
	// inode alive also makes identity replacement deterministic across OSes.
	if err := os.Rename(lockPath, retained); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(lockPath, 0700); err != nil {
		t.Fatal(err)
	}
	if err := release(); err == nil {
		t.Fatal("release removed a replacement directory")
	}
	if _, err := os.Lstat(lockPath); err != nil {
		t.Fatal("foreign replacement disappeared")
	}
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(retained, lockPath); err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(lockPath, "foreign")
	if err := os.WriteFile(foreign, []byte("retain"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := release(); err == nil {
		t.Fatal("release recursively removed foreign contents")
	}
	if _, err := os.Lstat(foreign); err != nil {
		t.Fatal("foreign contents disappeared")
	}
	if err := os.Remove(foreign); err != nil {
		t.Fatal(err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
}

func TestNeo4jFixtureLockCanonicalScopeAndInvalidConfiguration(t *testing.T) {
	want, err := neo4jLockPath("http://127.0.0.1:54321")
	if err != nil {
		t.Fatal(err)
	}
	for _, address := range []string{"http://[::1]:54321/", "http://127.0.0.2:054321"} {
		got, err := neo4jLockPath(address)
		if err != nil || got != want {
			t.Fatalf("loopback aliases bypass exclusion: %q %v", got, err)
		}
	}
	for _, address := range []string{"http://localhost:54321", "http://192.0.2.1:54321", "http://127.0.0.1", "http://127.0.0.1:0", "http://127.0.0.1:65536", "http://user:secret@127.0.0.1:54321", "https://127.0.0.1:54321", "http://127.0.0.1:54321/path"} {
		if release, err := AcquireNeo4j(t.Context(), address); err == nil || release != nil {
			t.Fatal("unsafe lock endpoint accepted")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if release, err := AcquireNeo4j(ctx, "http://127.0.0.1:54321"); !errors.Is(err, context.Canceled) || release != nil {
		t.Fatalf("canceled acquisition: %v", err)
	}
}

// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package testfixture coordinates exclusive disposable integration fixtures
// across independently executed Go test packages. It is not a runtime lock.
package testfixture

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

// AcquireNeo4j serializes use of a disposable loopback HTTP fixture. Packages
// sharing the fixture must inherit the same temporary directory. Register the
// returned release before resource cleanups, so it runs after them. A stale
// directory is never taken over; acquisition fails after at most two minutes.
func AcquireNeo4j(ctx context.Context, address string) (func() error, error) {
	lockPath, err := neo4jLockPath(address)
	if err != nil {
		return nil, err
	}
	return acquireDirectory(ctx, lockPath)
}

func neo4jLockPath(address string) (string, error) {
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "http" || u.Host == "" || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.Fragment != "" || u.Path != "" && u.Path != "/" {
		return "", errors.New("Neo4j fixture lock requires a loopback HTTP endpoint")
	}
	ip := net.ParseIP(u.Hostname())
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	if ip == nil || !ip.IsLoopback() || err != nil || port == 0 {
		return "", errors.New("Neo4j fixture lock requires an explicit loopback port")
	}
	// Key only by port, so IPv4/IPv6 or alternate loopback spellings cannot
	// bypass exclusion for the same fixture listener.
	return filepath.Join(os.TempDir(), "gomigrate-neo4j-"+strconv.FormatUint(port, 10)+".lock"), nil
}

func acquireDirectory(parent context.Context, lockPath string) (func() error, error) {
	if parent == nil {
		return nil, errors.New("Neo4j fixture lock requires a context")
	}
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()
	for {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("waiting for Neo4j fixture lock %s: %w", lockPath, err)
		}
		err := os.Mkdir(lockPath, 0700)
		if err == nil {
			pathInfo, err := os.Lstat(lockPath)
			if err != nil || !pathInfo.IsDir() || pathInfo.Mode()&os.ModeSymlink != 0 {
				return nil, fmt.Errorf("cannot verify newly acquired Neo4j fixture lock %s", lockPath)
			}
			// File.Stat captures the opened directory's identity, independent of
			// later path replacement. Close the handle before returning ownership.
			directory, err := os.Open(lockPath)
			if err != nil {
				return nil, fmt.Errorf("cannot open newly acquired Neo4j fixture lock %s", lockPath)
			}
			owned, statErr := directory.Stat()
			closeErr := directory.Close()
			if statErr != nil || closeErr != nil || !owned.IsDir() || !os.SameFile(pathInfo, owned) {
				return nil, fmt.Errorf("cannot identify newly acquired Neo4j fixture lock %s", lockPath)
			}
			return directoryRelease(lockPath, owned), nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("acquire Neo4j fixture lock %s: %w", lockPath, err)
		}
		current, err := os.Lstat(lockPath)
		if errors.Is(err, os.ErrNotExist) {
			continue // The previous owner released between Mkdir and Lstat.
		}
		if err != nil || !current.IsDir() || current.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("Neo4j fixture lock path is not an ordinary directory: %s", lockPath)
		}
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
}

func directoryRelease(lockPath string, owned os.FileInfo) func() error {
	var mu sync.Mutex
	released := false
	return func() error {
		mu.Lock()
		defer mu.Unlock()
		if released {
			return nil
		}
		current, err := os.Lstat(lockPath)
		if err != nil || !current.IsDir() || current.Mode()&os.ModeSymlink != 0 || !os.SameFile(owned, current) {
			return fmt.Errorf("Neo4j fixture lock ownership changed; refusing removal: %s", lockPath)
		}
		// Remove only this verified empty directory, never recursive contents.
		if err := os.Remove(lockPath); err != nil {
			return fmt.Errorf("release Neo4j fixture lock %s: %w", lockPath, err)
		}
		released = true
		return nil
	}
}

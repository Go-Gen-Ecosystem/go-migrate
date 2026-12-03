// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package managedcli drives the production CLI for opt-in managed database
// tests. Database admission, identity, resource ownership and cleanup remain the
// responsibility of the calling engine's fixture.
package managedcli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"

	"github.com/go-gen-ecosystem/go-migrate/internal/cli"
)

const stdoutLimit = 256 << 10
const stderrLimit = 16 << 10

// ErrEnvelope means CLI output was oversized, malformed, credential-bearing or
// inconsistent with its exit status. Its diagnostic never includes raw output.
var ErrEnvelope = errors.New("managed CLI output failed its bounded JSON/exit/redaction contract")

// Failure preserves machine-readable diagnostics while discarding the raw CLI
// error message, which can contain service- or driver-supplied values.
type Failure struct {
	Code  string   `json:"code"`
	Codes []string `json:"codes"`
}

// Envelope retains the public result data, pass/fail and exact exit status.
// Neither stderr nor the raw error message is returned or logged.
type Envelope struct {
	OK       bool            `json:"ok"`
	Data     json.RawMessage `json:"data"`
	Error    *Failure        `json:"error"`
	ExitCode int             `json:"-"`
}

// Run uses an isolated injected environment and real cli.Run. It does not fall
// back to ambient driver/DSN settings, report via testing.T, or call Fatal, so
// concurrent reviewers can always return their results and be drained safely.
// The JSON/exit invariant applies to database commands, not lint's findings exit.
func Run(ctx context.Context, driver, dsn, dir string, args ...string) (Envelope, error) {
	if ctx == nil || driver == "" || dsn == "" || dir == "" {
		return Envelope{}, ErrEnvelope
	}
	lookup := func(key string) (string, bool) {
		switch key {
		case "GOMIGRATE_DRIVER":
			return driver, true
		case "GOMIGRATE_DSN":
			return dsn, true
		default:
			return "", false
		}
	}
	stdout, stderr := boundedOutput{limit: stdoutLimit}, boundedOutput{limit: stderrLimit}
	code := cli.Run(ctx, "managed-source", append([]string{"--dir", dir, "--output", "json"}, args...), &stdout, &stderr, lookup)
	result := Envelope{ExitCode: code}
	if stdout.overflow || stderr.overflow || echoedCredentials(stdout.buffer.Bytes(), dsn) || echoedCredentials(stderr.buffer.Bytes(), dsn) {
		return result, contractError(code, stdout.total, stderr.total)
	}
	if json.Unmarshal(stdout.buffer.Bytes(), &result) != nil || result.OK != (code == 0) || result.OK && result.Error != nil || !result.OK && (result.Error == nil || result.Error.Code == "") {
		return Envelope{ExitCode: code}, contractError(code, stdout.total, stderr.total)
	}
	return result, nil
}

func contractError(code, stdout, stderr int) error {
	return fmt.Errorf("%w (exit=%d stdout_bytes=%d stderr_bytes=%d)", ErrEnvelope, code, stdout, stderr)
}

// Catch full DSN/userinfo echoes without guessing whether a short password is
// also a legitimate database name or other public result value. Raw messages
// and stderr are never exposed even when they contain other private values.
func echoedCredentials(output []byte, dsn string) bool {
	if dsn != "" && bytes.Contains(output, []byte(dsn)) {
		return true
	}
	u, err := url.Parse(dsn)
	if err == nil && u.User != nil {
		if _, hasPassword := u.User.Password(); hasPassword && bytes.Contains(output, []byte(u.User.String())) {
			return true
		}
	}
	return false
}

type boundedOutput struct {
	buffer       bytes.Buffer
	limit, total int
	overflow     bool
}

func (w *boundedOutput) Write(p []byte) (int, error) {
	w.total += len(p)
	remaining := w.limit - w.buffer.Len()
	if len(p) > remaining {
		w.overflow = true
	}
	_, _ = w.buffer.Write(p[:min(len(p), remaining)])
	// Continue consuming output so a broken harness never changes the CLI's
	// result by inducing its own short-write failure. Retention stays bounded.
	return len(p), nil
}

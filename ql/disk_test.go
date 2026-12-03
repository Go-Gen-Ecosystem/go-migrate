// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package ql

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	native "modernc.org/ql"
)

func qlDiskCatalog(t *testing.T) *Catalog {
	t.Helper()
	c, err := ParseCatalog(fstest.MapFS{
		"1_events.up.sql":   {Data: []byte("CREATE TABLE Events (UserID int64 NOT NULL)")},
		"1_events.down.sql": {Data: []byte("DROP TABLE Events")},
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func qlDiskPath(t *testing.T) string {
	t.Helper()
	t.Logf("project=go-migrate owner=%s resource=exclusive Go test temporary QL directory; termination=close all native/runner handles and wait owned children before t.TempDir cleanup", t.Name())
	name := filepath.Join(t.TempDir(), "migration.ql")
	t.Logf("registered exclusive QL path=%s", name)
	return name
}

func qlDiskOpen(t *testing.T, path string, c *Catalog) *Runner {
	t.Helper()
	r, err := Open(t.Context(), path, c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Error(err)
		}
	})
	return r
}

// Use an independently opened native engine only while every Runner for this
// file is closed. Native fcntl locks are process-scoped and must not be bypassed
// with same-process alias opens.
func qlDiskInspect(t *testing.T, path string, mutate bool, statements string) [][]any {
	t.Helper()
	db, err := native.OpenFile(path, &native.Options{CanCreate: false, FileFormat: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}()
	var tx *native.TCtx
	if mutate {
		tx = native.NewRWCtx()
		if _, _, err := db.Run(tx, "BEGIN TRANSACTION;"); err != nil {
			t.Fatal(err)
		}
		defer func() { _, _, _ = db.Run(tx, "ROLLBACK;") }()
	}
	sets, _, err := db.Run(tx, statements)
	if err != nil {
		t.Fatal(err)
	}
	var rows [][]any
	if len(sets) != 0 {
		rows, err = sets[len(sets)-1].Rows(-1, 0)
		if err != nil {
			t.Fatal(err)
		}
	}
	if mutate {
		if _, _, err := db.Run(tx, "COMMIT;"); err != nil {
			t.Fatal(err)
		}
	}
	return rows
}

func TestDiskConcurrentApprovedApply(t *testing.T) {
	path, catalog := qlDiskPath(t), qlDiskCatalog(t)
	a := qlDiskOpen(t, path, catalog)
	if err := a.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	b := qlDiskOpen(t, path, catalog)
	pa, err := a.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	pb, err := b.Plan(t.Context(), migrate.Up)
	if err != nil || pa.ID == "" || pa.ID != pb.ID {
		t.Fatal("same disk snapshot must produce the same approval")
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	var workers sync.WaitGroup
	for _, r := range []*Runner{a, b} {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			_, err := r.Execute(t.Context(), migrate.Up, pa.ID)
			results <- err
		}()
	}
	close(start)
	workers.Wait()
	close(results)
	wins, stale := 0, 0
	for err := range results {
		switch {
		case err == nil:
			wins++
		case errors.Is(err, migrate.ErrPlanChanged):
			stale++
		default:
			t.Fatalf("unexpected competing apply result: %v", err)
		}
	}
	if wins != 1 || stale != 1 {
		t.Fatalf("expected one committed apply and one stale approval: wins=%d stale=%d", wins, stale)
	}
	receipt, found, err := a.Receipt(t.Context(), pa.ID)
	if err != nil || !found || receipt.PlanID != pa.ID || receipt.Revision != pa.Revision+1 {
		t.Fatal("winning disk transaction lacks its exact durable receipt")
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	rows := qlDiskInspect(t, path, false, `SELECT Name FROM __Table WHERE Name == "Events";`)
	if !reflect.DeepEqual(rows, [][]any{{"Events"}}) {
		t.Fatal("competing production applies did not leave exactly the approved table")
	}
	reopened := qlDiskOpen(t, path, catalog)
	if err := reopened.Validate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Execute(t.Context(), migrate.Up, pa.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatal("consumed approval must remain consumed across disk reopen")
	}
}

func TestDiskExecuteMarkerCollisionRollsBack(t *testing.T) {
	path, catalog := qlDiskPath(t), qlDiskCatalog(t)
	r := qlDiskOpen(t, path, catalog)
	if err := r.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	approved, err := r.Plan(t.Context(), migrate.Up)
	if err != nil || approved.Marker == "" {
		t.Fatal("missing reviewed ownership marker")
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	// The table is unrelated to the planned application object. Its index
	// occupies the global name that Execute will need after creating Events.
	qlDiskInspect(t, path, true, `CREATE TABLE Collision (Owner string); INSERT INTO Collision VALUES ("owned collision fixture"); CREATE INDEX `+approved.Marker+` ON Collision (id());`)
	blocked := qlDiskOpen(t, path, catalog)
	if _, err := blocked.Execute(t.Context(), migrate.Up, approved.ID); !errors.Is(err, ErrDatabase) || errors.Is(err, migrate.ErrPlanChanged) || errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
		t.Fatal("marker collision must reach native DDL and fail without a stale-plan or ambiguous-commit result")
	}
	if _, found, err := blocked.Receipt(t.Context(), approved.ID); err != nil || found {
		t.Fatal("failed marker creation must not leave a migration receipt")
	}
	if err := blocked.Close(); err != nil {
		t.Fatal(err)
	}
	if rows := qlDiskInspect(t, path, false, `SELECT Name FROM __Table WHERE Name == "Events";`); len(rows) != 0 {
		t.Fatal("failed marker creation left partial application DDL")
	}
	if rows := qlDiskInspect(t, path, false, "SELECT Owner FROM Collision;"); !reflect.DeepEqual(rows, [][]any{{"owned collision fixture"}}) {
		t.Fatal("failed migration damaged unrelated collision data")
	}
	qlDiskInspect(t, path, true, "DROP TABLE Collision;")
	retry := qlDiskOpen(t, path, catalog)
	fresh, err := retry.Plan(t.Context(), migrate.Up)
	if err != nil || fresh.ID != approved.ID || fresh.Revision != approved.Revision {
		t.Fatal("failed marker creation must leave original schema/history approval unchanged")
	}
	if _, err := retry.Execute(t.Context(), migrate.Up, fresh.ID); err != nil {
		t.Fatal(err)
	}
	receipt, found, err := retry.Receipt(t.Context(), fresh.ID)
	if err != nil || !found || receipt.PlanID != fresh.ID || receipt.Revision != fresh.Revision+1 {
		t.Fatal("collision-free apply must commit exactly one receipt")
	}
}

const qlDiskCrashSwitch = "GOMIGRATE_TEST_QL_DISK_CRASH_CHILD"

// This child pauses either the actual transaction before commit, using the
// same validated execute body, or the public Execute after commit but before
// publishing its result. Both phases use one handshake and teardown protocol.
func TestQLDiskCrashProcess(t *testing.T) {
	if os.Getenv(qlDiskCrashSwitch) != "1" {
		return
	}
	r, err := OpenExisting(t.Context(), os.Getenv("GOMIGRATE_TEST_QL_DISK_PATH"), qlDiskCatalog(t))
	if err != nil {
		os.Exit(2)
	}
	approvedID := os.Getenv("GOMIGRATE_TEST_QL_DISK_PLAN")
	approved, err := r.Plan(t.Context(), migrate.Down)
	if err != nil || approvedID == "" || approved.ID != approvedID {
		_ = r.Close()
		os.Exit(3)
	}
	phase := os.Getenv("GOMIGRATE_TEST_QL_DISK_PHASE")
	pause := func() error {
		if _, err := fmt.Fprintln(os.Stdout, "QL_DISK_CRASH_READY "+phase+" "+approvedID); err != nil {
			return err
		}
		_, err := io.Copy(io.Discard, os.Stdin)
		return err
	}
	switch phase {
	case "before_commit":
		stop := errors.New("normal crash-fixture shutdown requested")
		err = r.operation(t.Context(), true, true, func(tx *nativeTx) error {
			if _, err := r.executeTx(tx, migrate.Down, approvedID); err != nil {
				return err
			}
			if err := pause(); err != nil {
				return err
			}
			return stop // Normal EOF rolls back the still-open outer transaction.
		})
		if errors.Is(err, stop) {
			err = nil
		}
	case "after_commit":
		// Execute and COMMIT finish, then the process pauses before publishing
		// any execution result to its caller. Recovery must use the receipt.
		if _, err = r.Execute(t.Context(), migrate.Down, approvedID); err == nil {
			err = pause()
		}
	default:
		err = ErrConfig
	}
	closeErr := r.Close()
	if err != nil || closeErr != nil {
		os.Exit(4)
	}
	os.Exit(0)
}

func TestDiskCrashRecoveryReopenAndRollback(t *testing.T) {
	for _, phase := range []string{"before_commit", "after_commit"} {
		t.Run(phase, func(t *testing.T) { qlDiskCrashPhase(t, phase) })
	}
}

func qlDiskCrashPhase(t *testing.T, phase string) {
	t.Helper()
	path, catalog := qlDiskPath(t), qlDiskCatalog(t)
	r := qlDiskOpen(t, path, catalog)
	if err := r.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	var magic [4]byte
	_, readErr := io.ReadFull(file, magic[:])
	closeErr := file.Close()
	if readErr != nil || closeErr != nil || string(magic[:]) != "\x60\xdbql" {
		t.Fatal("production creation must use the crash-tested native file format1")
	}
	up, err := r.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Execute(t.Context(), migrate.Up, up.ID); err != nil {
		t.Fatal(err)
	}
	pendingDown, err := r.Plan(t.Context(), migrate.Down)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	qlDiskInspect(t, path, true, "INSERT INTO Events VALUES (7);")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("register owned crash child executable=%s path=%s phase=%s; termination=normal stdin EOF and Close, with outer rollback before commit; intentional Kill only after exact phase/plan handshake", exe, path, phase)
	cmd := exec.Command(exe, "-test.run=^TestQLDiskCrashProcess$")
	for _, value := range os.Environ() {
		key, _, _ := strings.Cut(value, "=")
		if !strings.HasPrefix(value, "GOMIGRATE_TEST_QL_DISK_") && !strings.EqualFold(key, "TMPDIR") && !strings.EqualFold(key, "TMP") && !strings.EqualFold(key, "TEMP") {
			cmd.Env = append(cmd.Env, value)
		}
	}
	// Native statement-level WALs use os.TempDir. Keep even crash-orphaned
	// scratch files inside this registered directory so no resources escape.
	cmd.Env = append(cmd.Env, qlDiskCrashSwitch+"=1", "GOMIGRATE_TEST_QL_DISK_PATH="+path, "GOMIGRATE_TEST_QL_DISK_PLAN="+pendingDown.ID, "GOMIGRATE_TEST_QL_DISK_PHASE="+phase, "TMPDIR="+filepath.Dir(path), "TMP="+filepath.Dir(path), "TEMP="+filepath.Dir(path))
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Logf("owned crash child pid=%d started=%s", cmd.Process.Pid, time.Now().UTC().Format(time.RFC3339Nano))
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		_ = stdin.Close()
		select {
		case <-done:
			return
		case <-time.After(2 * time.Second):
			t.Logf("owned child pid=%d did not exit after EOF; forcing termination", cmd.Process.Pid)
			_ = cmd.Process.Kill()
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("owned QL child termination unconfirmed")
		}
	})
	ready := make(chan bool, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 128), 4096)
		ready <- scanner.Scan() && scanner.Text() == "QL_DISK_CRASH_READY "+phase+" "+pendingDown.ID
	}()
	select {
	case ok := <-ready:
		if !ok {
			t.Fatal("child failed before native transaction-ready handshake")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("native crash child readiness timed out")
	}
	other, lockErr := OpenExisting(t.Context(), path, nil)
	if lockErr == nil {
		_ = other.Close()
		t.Fatal("production opener must refuse the live child's exclusively locked database")
	}
	t.Logf("simulate abrupt native transaction crash of exact owned child pid=%d; retain DB/WAL/lock files for native recovery", cmd.Process.Pid)
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("intentional crash child did not exit")
	}
	// Do not unlink a leftover lock or WAL: the kernel releases the lock on
	// process exit, and QL must perform recovery through the production opener.
	recovered := qlDiskOpen(t, path, catalog)
	if err := recovered.Validate(t.Context()); err != nil {
		t.Fatal(err)
	}
	receipt, found, err := recovered.Receipt(t.Context(), up.ID)
	if err != nil || !found || receipt.PlanID != up.ID || receipt.Revision != up.Revision+1 {
		t.Fatal("committed migration receipt did not survive interrupted native transaction")
	}
	committedDown, found, err := recovered.Receipt(t.Context(), pendingDown.ID)
	if err != nil || found != (phase == "after_commit") {
		t.Fatal("recovered receipt presence does not match the interrupted commit phase")
	}
	if found && (committedDown.PlanID != pendingDown.ID || committedDown.Revision != pendingDown.Revision+1 || committedDown.Direction != migrate.Down) {
		t.Fatal("committed rollback receipt does not match the held approval")
	}
	if err := recovered.Close(); err != nil {
		t.Fatal(err)
	}
	if phase == "before_commit" {
		if rows := qlDiskInspect(t, path, false, "SELECT UserID FROM Events;"); !reflect.DeepEqual(rows, [][]any{{int64(7)}}) {
			t.Fatal("uncommitted DROP damaged the prior committed row")
		}
	}
	rollback := qlDiskOpen(t, path, catalog)
	if phase == "before_commit" {
		down, err := rollback.Plan(t.Context(), migrate.Down)
		if err != nil || down.ID != pendingDown.ID || down.Revision != pendingDown.Revision {
			t.Fatal("interrupted production transaction changed the durable rollback approval")
		}
		if _, err := rollback.Execute(t.Context(), migrate.Down, down.ID); err != nil {
			t.Fatal(err)
		}
	} else {
		if _, err := rollback.Execute(t.Context(), migrate.Down, pendingDown.ID); !errors.Is(err, migrate.ErrNotEnoughApplied) && !errors.Is(err, migrate.ErrPlanChanged) {
			t.Fatal("receipt-confirmed committed rollback must not be replayed")
		}
		next, err := rollback.Plan(t.Context(), migrate.Up)
		if err != nil || next.Revision != pendingDown.Revision+1 {
			t.Fatal("rejected committed replay changed the journal revision")
		}
	}
	downReceipt, found, err := rollback.Receipt(t.Context(), pendingDown.ID)
	if err != nil || !found || downReceipt.PlanID != pendingDown.ID || downReceipt.Revision != pendingDown.Revision+1 || downReceipt.Direction != migrate.Down {
		t.Fatal("approved rollback lacks durable receipt after crash recovery")
	}
	if err := rollback.Close(); err != nil {
		t.Fatal(err)
	}
	if rows := qlDiskInspect(t, path, false, `SELECT Name FROM __Table WHERE Name == "Events";`); len(rows) != 0 {
		t.Fatal("approved production rollback left the table present")
	}
}

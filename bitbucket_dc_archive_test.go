// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"
)

const dcArchiveCommit = "1234567890abcdef1234567890abcdef12345678"

type dcArchiveMember struct {
	header tar.Header
	body   string
}

func dcArchiveFile(name, body string) dcArchiveMember {
	return dcArchiveMember{header: tar.Header{Name: bitbucketDCPrefix + name, Typeflag: tar.TypeReg, Size: int64(len(body)), Mode: 0644}, body: body}
}

func dcArchiveDirectory(name string) dcArchiveMember {
	return dcArchiveMember{header: tar.Header{Name: bitbucketDCPrefix + name, Typeflag: tar.TypeDir, Mode: 0755}}
}

// These fixtures use Go's real tar writer, including its PAX extension records.
// No subprocess, listener, extraction, temporary file or external I/O is used.
func dcArchive(t *testing.T, global map[string]string, members ...dcArchiveMember) []byte {
	t.Helper()
	var out bytes.Buffer
	w := tar.NewWriter(&out)
	if global != nil {
		if err := w.WriteHeader(&tar.Header{Name: "noncanonical_global_name", Typeflag: tar.TypeXGlobalHeader, PAXRecords: global}); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range members {
		if err := w.WriteHeader(&m.header); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, m.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func dcPinnedArchive(t *testing.T, members ...dcArchiveMember) []byte {
	t.Helper()
	return dcArchive(t, map[string]string{"comment": dcArchiveCommit}, members...)
}

func dcRawHeader(t *testing.T, name string, size int64) []byte {
	t.Helper()
	var out bytes.Buffer
	w := tar.NewWriter(&out)
	if err := w.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Size: size, Mode: 0644}); err != nil {
		t.Fatal(err)
	}
	// Intentionally omit the body/footer to exercise early size rejection.
	return out.Bytes()
}

type dcObservedReader struct {
	*bytes.Reader
	eof bool
}

func (r *dcObservedReader) Read(p []byte) (int, error) {
	// Fragment header/payload boundaries as a streaming HTTP body can.
	if len(p) > 13 {
		p = p[:13]
	}
	n, err := r.Reader.Read(p)
	if errors.Is(err, io.EOF) {
		r.eof = true
	}
	return n, err
}

func TestBitbucketDCArchiveValidatesBeforeSortedVisits(t *testing.T) {
	long := "deep/" + strings.Repeat("component/", 16) + "1_long.sql"
	members := []dcArchiveMember{
		dcArchiveFile("sql/z.sql", "last"),
		dcArchiveFile("sql/a.sql.sql", "outer"),
		dcArchiveFile("sql/a.sql/1.sql", "inner"),
		dcArchiveFile("sql/empty.sql", ""),
		dcArchiveFile("sql/"+long, "long"),
		dcArchiveFile("sql/.hidden.sql", "hidden"),
		dcArchiveFile("sql/nested/.cache/1.sql", "hidden descendant"),
		dcArchiveFile("sql/readme.txt", "not SQL"),
		// Directory entries may follow the descendants that establish them.
		dcArchiveDirectory("sql/a.sql/"), dcArchiveDirectory("sql/"), dcArchiveDirectory(""),
	}
	data := dcPinnedArchive(t, members...)
	// git archive emits complete zero record padding out to 10240-byte units.
	data = append(data, make([]byte, (10240-len(data)%10240)%10240)...)
	body := &dcObservedReader{Reader: bytes.NewReader(data)}
	var names []string
	values := make(map[string]string)
	err := readBitbucketDCArchive(t.Context(), body, strings.ToUpper(dcArchiveCommit), "sql", func(name string, data []byte) error {
		if !body.eof {
			t.Error("visitor ran before actual body EOF")
		}
		names = append(names, name)
		values[name] = string(data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"a.sql/1.sql", "a.sql.sql", long, "empty.sql", "z.sql"}
	if !reflect.DeepEqual(names, want) || values["a.sql/1.sql"] != "inner" || values["a.sql.sql"] != "outer" || values[long] != "long" || values["empty.sql"] != "" {
		t.Fatalf("streamed catalog differs: names=%v values=%v", names, values)
	}
}

func TestBitbucketDCArchiveAcceptsSemanticNoncanonicalTar(t *testing.T) {
	member := dcArchiveFile("sql/1_owner.sql", "noncanonical but valid")
	member.header.Format = tar.FormatGNU
	member.header.ModTime = time.Unix(-12345, 0)
	member.header.Uid, member.header.Gid = 12345, 23456
	member.header.Uname, member.header.Gname = "archive-owner", "archive-group"
	var visits int
	if err := readBitbucketDCArchive(t.Context(), bytes.NewReader(dcPinnedArchive(t, member)), dcArchiveCommit, "sql", func(name string, data []byte) error {
		visits++
		if name != "1_owner.sql" || string(data) != member.body {
			t.Fatal("noncanonical header changed content")
		}
		return nil
	}); err != nil || visits != 1 {
		t.Fatalf("valid noncanonical tar rejected: %v visits=%d", err, visits)
	}
}

func TestBitbucketDCArchiveExplicitDirectoryExistence(t *testing.T) {
	for _, tc := range []struct {
		name    string
		members []dcArchiveMember
		valid   bool
	}{
		{"real empty directory", []dcArchiveMember{dcArchiveDirectory(""), dcArchiveDirectory("db/"), dcArchiveDirectory("db/migrations/")}, true},
		{"implicit from descendant", []dcArchiveMember{dcArchiveFile("db/migrations/1_ok.sql", "ok")}, true},
		{"prefix only", []dcArchiveMember{dcArchiveDirectory("")}, false},
		{"ancestors only", []dcArchiveMember{dcArchiveDirectory(""), dcArchiveDirectory("db/")}, false},
		{"out of selected sibling", []dcArchiveMember{dcArchiveFile("db/other/1_bad.sql", "bad")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			visits := 0
			err := readBitbucketDCArchive(t.Context(), bytes.NewReader(dcPinnedArchive(t, tc.members...)), dcArchiveCommit, "db/migrations", func(string, []byte) error { visits++; return nil })
			if (err == nil) != tc.valid || !tc.valid && visits != 0 {
				t.Fatalf("directory existence: err=%v visits=%d", err, visits)
			}
		})
	}
}

func TestBitbucketDCArchiveRejectsUnsafeEntriesBeforeVisit(t *testing.T) {
	for _, name := range []string{
		"../escape.sql", "gomigrate-source/../escape.sql", bitbucketDCPrefix + "sql/../escape.sql",
		"/gomigrate-source/sql/1_bad.sql", bitbucketDCPrefix + "sql//1_bad.sql", bitbucketDCPrefix + "sql/./1_bad.sql",
		bitbucketDCPrefix + "sql\\1_bad.sql", bitbucketDCPrefix + "sql/%2e%2e/1_bad.sql", bitbucketDCPrefix + "sql/C:bad.sql",
		bitbucketDCPrefix + "sql/1_bad.sql\nsecret", bitbucketDCPrefix + "sql2/1_bad.sql", bitbucketDCPrefix + "gomigrate-source/sql/1_bad.sql",
	} {
		t.Run(name, func(t *testing.T) {
			bad := dcArchiveFile("sql/placeholder.sql", "bad")
			bad.header.Name = name
			dcExpectArchiveFailure(t, bytes.NewReader(dcPinnedArchive(t, dcArchiveFile("sql/1_valid.sql", "valid"), bad)), "sql")
		})
	}
	for _, kind := range []byte{tar.TypeSymlink, tar.TypeLink, tar.TypeChar, tar.TypeBlock, tar.TypeFifo, tar.TypeCont} {
		t.Run(fmt.Sprintf("type_%d", kind), func(t *testing.T) {
			bad := dcArchiveMember{header: tar.Header{Name: bitbucketDCPrefix + "sql/unsupported", Typeflag: kind, Mode: 0644, Linkname: "elsewhere"}}
			dcExpectArchiveFailure(t, bytes.NewReader(dcPinnedArchive(t, dcArchiveFile("sql/1_valid.sql", "valid"), bad)), "sql")
		})
	}
	for _, records := range []map[string]string{{"comment": dcArchiveCommit}, {"private.unsafe": "do-not-echo"}, {"SCHILY.xattr.user.bad": "do-not-echo"}} {
		bad := dcArchiveFile("sql/2_bad.sql", "bad")
		bad.header.PAXRecords = records
		dcExpectArchiveFailure(t, bytes.NewReader(dcPinnedArchive(t, dcArchiveFile("sql/1_valid.sql", "valid"), bad)), "sql")
	}
}

func TestBitbucketDCArchiveRejectsDuplicatesAndParentCollisions(t *testing.T) {
	for _, members := range [][]dcArchiveMember{
		{dcArchiveFile("sql/1.sql", "first"), dcArchiveFile("sql/1.sql", "second")},
		{dcArchiveDirectory("sql/"), dcArchiveDirectory("sql/")},
		{dcArchiveDirectory("sql/a/"), dcArchiveFile("sql/a", "file")},
		{dcArchiveFile("sql/a", "file"), dcArchiveFile("sql/a/1.sql", "child")},
		{dcArchiveFile("sql/a/1.sql", "child"), dcArchiveFile("sql/a", "file")},
		{dcArchiveFile("sql/.hidden", "ignored"), dcArchiveDirectory("sql/.hidden/")},
	} {
		dcExpectArchiveFailure(t, bytes.NewReader(dcPinnedArchive(t, members...)), "sql")
	}
}

func TestBitbucketDCArchiveCommitBindingAndPAX(t *testing.T) {
	member := dcArchiveFile("sql/1_ok.sql", "payload")
	for _, global := range []map[string]string{nil, {"comment": strings.Repeat("b", 40)}, {"comment": dcArchiveCommit, "private.unsafe": "do-not-echo"}} {
		dcExpectArchiveFailure(t, bytes.NewReader(dcArchive(t, global, member)), "sql")
	}
	second := dcArchiveMember{header: tar.Header{Name: "second_global", Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": dcArchiveCommit}}}
	dcExpectArchiveFailure(t, bytes.NewReader(dcPinnedArchive(t, member, second)), "sql")
	// A second fixed prefix is a repository component, not another wrapper.
	var got string
	if err := readBitbucketDCArchive(t.Context(), bytes.NewReader(dcPinnedArchive(t, dcArchiveFile("gomigrate-source/1.sql", "once"))), dcArchiveCommit, "", func(name string, _ []byte) error { got = name; return nil }); err != nil || got != "gomigrate-source/1.sql" {
		t.Fatalf("wrapper was stripped more than once: %q %v", got, err)
	}
}

func TestBitbucketDCArchiveRequiresCompleteFooterAndBody(t *testing.T) {
	data := dcPinnedArchive(t, dcArchiveDirectory(""), dcArchiveDirectory("sql/"), dcArchiveFile("sql/1_ok.sql", "ok"))
	for _, cut := range []int{1, 511, 512, 513, 1024, 1025} {
		t.Run(fmt.Sprintf("cut_%d", cut), func(t *testing.T) { dcExpectArchiveFailure(t, bytes.NewReader(data[:len(data)-cut]), "sql") })
	}
	dcExpectArchiveFailure(t, bytes.NewReader(append(bytes.Clone(data), 0)), "sql")
	dcExpectArchiveFailure(t, bytes.NewReader(append(bytes.Clone(data), append([]byte{'x'}, make([]byte, 511)...)...)), "sql")
	dcExpectArchiveFailure(t, bytes.NewReader(append(bytes.Clone(data), data...)), "sql")
	dcExpectArchiveFailure(t, bytes.NewReader(data[:13]), "sql")
	// A dangling PAX extension cannot substitute for a normal entry/footer.
	longHeader := dcRawHeader(t, bitbucketDCPrefix+"sql/"+strings.Repeat("p", 110)+".sql", 0)
	global := dcPinnedArchive(t)
	dangling := append(bytes.Clone(global[:len(global)-1024]), longHeader[:len(longHeader)-512]...)
	dangling = append(dangling, make([]byte, 1024)...)
	dcExpectArchiveFailure(t, bytes.NewReader(dangling), "sql")
	private := errors.New("upstream https://secret@host/private-body")
	message := dcExpectArchiveFailure(t, io.MultiReader(bytes.NewReader(data), dcArchiveErrorReader{private}), "sql")
	if strings.Contains(message, "secret") {
		t.Fatalf("raw body error exposed: %s", message)
	}
}

type dcArchiveErrorReader struct{ err error }

func (r dcArchiveErrorReader) Read([]byte) (int, error) { return 0, r.err }

type dcArchiveZeros struct{}

func (dcArchiveZeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestBitbucketDCArchiveBoundsBeforeAllocatingOrVisiting(t *testing.T) {
	for _, tc := range []struct {
		name   string
		first  dcArchiveMember
		size   int64
		target string
	}{
		{"SQL declared size", dcArchiveFile("sql/1_first.sql", ""), remoteDefaultMaxBytes + 1, "sql/2_large.sql"},
		{"SQL cumulative", dcArchiveFile("sql/1_first.sql", "x"), remoteDefaultMaxBytes, "sql/2_large.sql"},
		{"other bytes", dcArchiveFile("sql/1_first.sql", ""), maxGitTreeBytes, "sql/large.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := dcPinnedArchive(t, tc.first)
			body := io.MultiReader(bytes.NewReader(prefix[:len(prefix)-1024]), bytes.NewReader(dcRawHeader(t, bitbucketDCPrefix+tc.target, tc.size)))
			dcExpectArchiveFailure(t, body, "sql")
		})
	}
	data := dcPinnedArchive(t, dcArchiveFile("sql/1_ok.sql", "ok"))
	dcExpectArchiveFailure(t, io.MultiReader(bytes.NewReader(data), io.LimitReader(dcArchiveZeros{}, maxGitTreeBytes)), "sql")
	members := make([]dcArchiveMember, remoteMaxFiles+1)
	for i := range members {
		members[i] = dcArchiveFile(fmt.Sprintf("sql/%05d.sql", i), "")
	}
	dcExpectArchiveFailure(t, bytes.NewReader(dcPinnedArchive(t, members...)), "sql")
}

func TestBitbucketDCArchiveBoundsImplicitParents(t *testing.T) {
	members := make([]dcArchiveMember, 0, 60)
	for i := range 60 {
		members = append(members, dcArchiveFile(fmt.Sprintf("d%02d/", i)+strings.Repeat("p/", 2000)+"1.sql", ""))
	}
	message := dcExpectArchiveFailure(t, bytes.NewReader(dcPinnedArchive(t, members...)), "")
	if !strings.Contains(message, "limits") {
		t.Fatalf("implicit parents were not bounded: %s", message)
	}
}

type dcArchiveCancelReader struct {
	body    io.Reader
	cancel  context.CancelFunc
	whenEOF bool
}

func (r dcArchiveCancelReader) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	if !r.whenEOF || errors.Is(err, io.EOF) {
		r.cancel()
	}
	return n, err
}

func TestBitbucketDCArchiveCancellationAndVisitorErrorIdentity(t *testing.T) {
	data := dcPinnedArchive(t, dcArchiveFile("sql/2_last.sql", "last"), dcArchiveFile("sql/1_first.sql", "first"))
	for _, whenEOF := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		visits := 0
		err := readBitbucketDCArchive(ctx, dcArchiveCancelReader{bytes.NewReader(data), cancel, whenEOF}, dcArchiveCommit, "sql", func(string, []byte) error { visits++; return nil })
		cancel()
		if !errors.Is(err, context.Canceled) || visits != 0 {
			t.Fatalf("canceled stream published SQL: err=%v visits=%d", err, visits)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := readBitbucketDCArchive(ctx, dcArchiveErrorReader{errors.New("must not read")}, dcArchiveCommit, "sql", func(string, []byte) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled context lost: %v", err)
	}
	want := errors.New("caller compiler failure")
	visits := 0
	err := readBitbucketDCArchive(t.Context(), bytes.NewReader(data), dcArchiveCommit, "sql", func(string, []byte) error { visits++; return want })
	if err != want || visits != 1 {
		t.Fatalf("visitor error wrapped or retried: %v visits=%d", err, visits)
	}
}

func dcExpectArchiveFailure(t *testing.T, body io.Reader, dir string) string {
	t.Helper()
	visits := 0
	err := readBitbucketDCArchive(t.Context(), body, dcArchiveCommit, dir, func(string, []byte) error { visits++; return nil })
	if err == nil || visits != 0 {
		t.Fatalf("invalid archive accepted/published: err=%v visits=%d", err, visits)
	}
	if strings.Contains(err.Error(), "do-not-echo") {
		t.Fatal("upstream PAX value exposed")
	}
	return err.Error()
}

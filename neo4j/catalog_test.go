// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package neo4j

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"unsafe"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

const indexCypher = "CREATE RANGE INDEX person_email FOR (p:Person) ON (p.email)"
const uniqueCypher = "CREATE CONSTRAINT person_id FOR (person:Person) REQUIRE person.id IS UNIQUE"

func TestCatalogApprovalDigestBindsBothDirectionsAndFileIdentity(t *testing.T) {
	parse := func(fsys fs.FS) string {
		t.Helper()
		c, err := ParseCatalog(fsys)
		if err != nil || len(c.digest) != 64 {
			t.Fatalf("catalog digest unavailable: %v", err)
		}
		return c.digest
	}
	down := "DROP INDEX person_email"
	original := parse(migrationFS(indexCypher, down))
	if original != parse(migrationFS("// a comment\n"+indexCypher, "drop index person_email;")) {
		t.Fatal("equivalent canonical catalog changed its digest")
	}
	renamed := fstest.MapFS{"new/1_person.up.cypher": {Data: []byte(indexCypher)}, "new/1_person.down.cypher": {Data: []byte(down)}}
	for _, other := range []fstest.MapFS{renamed, migrationFS(uniqueCypher, down), migrationFS(indexCypher, "DROP INDEX another"), migrationFS(indexCypher, "")} {
		if original == parse(other) {
			t.Fatal("changed catalog retained its approval digest")
		}
	}
}

func migrationFS(up, down string) fstest.MapFS {
	f := fstest.MapFS{"1_person.up.cypher": {Data: []byte(up)}}
	if down != "" {
		f["1_person.down.cypher"] = &fstest.MapFile{Data: []byte(down)}
	}
	return f
}

func TestCatalogTypedCompilerAndExactCanonicalCypher(t *testing.T) {
	for _, tc := range []struct {
		name, input, output string
		kind                Kind
		schema, label       string
		properties          []string
	}{
		{"range", indexCypher, "CREATE RANGE INDEX `person_email` FOR (n:`Person`) ON (n.`email`)", CreateRangeIndex, "person_email", "Person", []string{"email"}},
		{"default range", "create index `INDEX` for (`alias`:`MATCH`) on (`alias`.`RETURN`)", "CREATE RANGE INDEX `INDEX` FOR (n:`MATCH`) ON (n.`RETURN`)", CreateRangeIndex, "INDEX", "MATCH", []string{"RETURN"}},
		{"composite range", "CREATE RANGE INDEX people FOR (p:Person) ON (p.lastName, p.firstName)", "CREATE RANGE INDEX `people` FOR (n:`Person`) ON (n.`lastName`, n.`firstName`)", CreateRangeIndex, "people", "Person", []string{"lastName", "firstName"}},
		{"unique", uniqueCypher, "CREATE CONSTRAINT `person_id` FOR (n:`Person`) REQUIRE (n.`id`) IS UNIQUE", CreateUniqueConstraint, "person_id", "Person", []string{"id"}},
		{"composite unique", "create constraint people FOR (p:Person) REQUIRE (p.lastName,p.firstName) is unique", "CREATE CONSTRAINT `people` FOR (n:`Person`) REQUIRE (n.`lastName`, n.`firstName`) IS UNIQUE", CreateUniqueConstraint, "people", "Person", []string{"lastName", "firstName"}},
		{"drop range", "drop index `INDEX`", "DROP INDEX `INDEX`", DropIndex, "INDEX", "", nil},
		{"drop constraint", "DROP CONSTRAINT person_id", "DROP CONSTRAINT `person_id`", DropConstraint, "person_id", "", nil},
		{"comments and terminator", "\ufeff// comment ; CALL unsafe\nCREATE/* comment */INDEX person_email FOR(p:Person) ON(p.email); // trailing\n", "CREATE RANGE INDEX `person_email` FOR (n:`Person`) ON (n.`email`)", CreateRangeIndex, "person_email", "Person", []string{"email"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalog, err := ParseCatalog(migrationFS(tc.input, ""))
			if err != nil {
				t.Fatal(err)
			}
			statement, err := catalog.Statement("0001.0", migrate.Up)
			if err != nil || statement.Cypher != tc.output || statement.Kind != tc.kind || statement.Name != tc.schema || statement.Label != tc.label || !slices.Equal(statement.Properties, tc.properties) {
				t.Fatalf("compiled=%+v err=%v", statement, err)
			}
		})
	}
}

func TestCatalogVersionOrderingPairingAndImmutability(t *testing.T) {
	f := fstest.MapFS{
		"nested/000_person.UP.CYPHER":   {Data: []byte(indexCypher)},
		"nested/000_person.down.cypher": {Data: []byte("DROP INDEX person_email")},
		"01.02_person.up.cypher":        {Data: []byte(uniqueCypher)},
		"2_later.up.cypher":             {Data: []byte(indexCypher)},
		"10_last.up.cypher":             {Data: []byte(indexCypher)},
		".hidden/1_bad.up.cypher":       {Data: []byte("invalid")},
		"README.md":                     {Data: []byte("ancillary")},
	}
	catalog, err := ParseCatalog(f)
	if err != nil {
		t.Fatal(err)
	}
	metadata := catalog.Migrations()
	versions := make([]string, 0, len(metadata))
	for _, m := range metadata {
		versions = append(versions, m.Version)
	}
	if !slices.Equal(versions, []string{"0", "1.2", "2", "10"}) || metadata[0].UpFile != "nested/000_person.UP.CYPHER" || metadata[0].DownFile != "nested/000_person.down.cypher" || !metadata[0].Reversible {
		t.Fatalf("metadata=%+v", metadata)
	}
	metadata[0].Version = "modified"
	up, err := catalog.Statement("0.0", migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	up.Properties[0] = "modified"
	f["nested/000_person.UP.CYPHER"].Data = []byte("modified")
	again, err := catalog.Statement("0", migrate.Up)
	if err != nil || again.Properties[0] != "email" || catalog.Migrations()[0].Version != "0" {
		t.Fatalf("catalog mutated: %+v %v", again, err)
	}
	down, err := catalog.Statement("000", migrate.Down)
	if err != nil || down.Kind != DropIndex || down.Cypher != "DROP INDEX `person_email`" {
		t.Fatalf("Down=%+v %v", down, err)
	}
	for _, tc := range []struct {
		version   string
		direction migrate.Direction
		want      error
	}{
		{"1.2", migrate.Down, migrate.ErrIrreversible}, {"3", migrate.Up, migrate.ErrVersionNotFound}, {"bad", migrate.Up, migrate.ErrInvalidVersion}, {"1", migrate.Direction(-1), migrate.ErrInvalidArgument},
	} {
		if _, err := catalog.Statement(tc.version, tc.direction); !errors.Is(err, tc.want) {
			t.Fatalf("selector %q/%v=%v", tc.version, tc.direction, err)
		}
	}
}

func TestCatalogChecksumCoversCanonicalCaseSensitiveUpOnly(t *testing.T) {
	checksum := func(up, down string) string {
		t.Helper()
		c, err := ParseCatalog(migrationFS(up, down))
		if err != nil {
			t.Fatal(err)
		}
		return c.Migrations()[0].Checksum
	}
	base := checksum(indexCypher, "DROP INDEX person_email")
	if len(base) != 64 || checksum("// comment\ncreate index `person_email` for (different:`Person`) on (different.`email`);", "DROP CONSTRAINT other") != base {
		t.Fatal("insignificant formatting/alias/Down changed Up checksum")
	}
	for _, changed := range []string{strings.Replace(indexCypher, "person_email", "Person_email", 1), strings.Replace(indexCypher, "Person", "person", 1), strings.Replace(indexCypher, "p.email", "p.Email", 1), uniqueCypher} {
		if checksum(changed, "") == base {
			t.Fatal("semantic Up change reused checksum")
		}
	}
	if checksum("CREATE INDEX person FOR(p:Person) ON(p.first,p.last)", "") == checksum("CREATE INDEX person FOR(p:Person) ON(p.last,p.first)", "") {
		t.Fatal("ordered schema properties ignored")
	}
}

func TestCatalogRejectsAmbiguousOrUnsupportedCypherWithoutLeakingValues(t *testing.T) {
	for _, input := range []string{
		"", "// comment only", indexCypher + "; DROP INDEX another", indexCypher + ";;", indexCypher + " RETURN 1", indexCypher + " OPTIONS {private:'private-payload'}",
		"CREATE INDEX FOR (p:Person) ON (p.email)", "CREATE INDEX person IF NOT EXISTS FOR(p:Person) ON(p.email)", "DROP INDEX person IF EXISTS",
		"CREATE TEXT INDEX person FOR(p:Person) ON(p.email)", "CREATE RANGE INDEX person FOR ()-[r:PERSON]-() ON(r.email)",
		"CREATE CONSTRAINT person FOR(p:Person) REQUIRE p.id IS NODE KEY", "CREATE CONSTRAINT person FOR(p:Person) REQUIRE p.id IS NOT NULL",
		"CREATE CONSTRAINT person FOR ()-[r:PERSON]-() REQUIRE r.id IS UNIQUE", "CREATE CONSTRAINT person FOR(p:Person) REQUIRE q.id IS UNIQUE",
		"CREATE INDEX person FOR(p:Person) ON(P.email)", "CREATE INDEX person FOR(p:Person) ON(p.email,p.email)", "CREATE INDEX person FOR(p:Person:Other) ON(p.email)",
		"CREATE INDEX gomigrate_history FOR(p:Person) ON(p.id)", "DROP CONSTRAINT GoMigrateControl", "CREATE INDEX ordinary FOR(p:GoMigrateControl) ON(p.id)", "CREATE INDEX ordinary FOR(p:gomigrate_state) ON(p.id)",
		"CREATE (n:PrivateNode {secret:'private-payload'})", "CALL apoc.load.json('private-payload')", "CALL { RETURN 1 } IN TRANSACTIONS", "USE other " + indexCypher, "CYPHER 5 " + indexCypher,
		"CREATE INDEX `odd name` FOR(p:Person) ON(p.id)", "CREATE INDEX `name``escaped` FOR(p:Person) ON(p.id)", indexCypher + " /* unterminated", indexCypher + "`", indexCypher + "\x00",
	} {
		if err := ValidateCatalog(migrationFS(input, "")); !errors.Is(err, migrate.ErrInvalidArgument) || strings.Contains(err.Error(), "private-payload") {
			t.Fatalf("unsupported Cypher accepted or leaked input: err=%v", err)
		}
	}
	if err := ValidateCatalog(migrationFS(indexCypher, "DROP INDEX person_email; DROP INDEX other")); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("multiple Down accepted: %v", err)
	}
}

func TestCatalogRejectsFilenameAliasesAndSourceContamination(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files fstest.MapFS
		want  error
	}{
		{"canonical alias same description", fstest.MapFS{"01_person.up.cypher": {Data: []byte(indexCypher)}, "1_person.up.cypher": {Data: []byte(indexCypher)}}, migrate.ErrDuplicateVersion},
		{"zero aliases", fstest.MapFS{"0_person.up.cypher": {Data: []byte(indexCypher)}, "00.0_person.up.cypher": {Data: []byte(indexCypher)}}, migrate.ErrDuplicateVersion},
		{"conflicting pair name", fstest.MapFS{"1_person.up.cypher": {Data: []byte(indexCypher)}, "1_other.down.cypher": {Data: []byte("DROP INDEX person_email")}}, migrate.ErrDuplicateVersion},
		{"direction aliases", fstest.MapFS{"1_person.up.cypher": {Data: []byte(indexCypher)}, "1_person.UP.CYPHER": {Data: []byte(indexCypher)}}, migrate.ErrDuplicateVersion},
		{"missing Up", fstest.MapFS{"1_person.down.cypher": {Data: []byte("DROP INDEX person_email")}}, migrate.ErrMissingUp},
		{"combined filename", fstest.MapFS{"1_person.cypher": {Data: []byte(indexCypher)}}, migrate.ErrBadFileName},
		{"blank description", fstest.MapFS{"1___.up.cypher": {Data: []byte(indexCypher)}}, migrate.ErrBadFileName},
		{"SQL", fstest.MapFS{"1_old.sql": {Data: []byte("private-payload")}}, migrate.ErrInvalidArgument},
		{"JSON", fstest.MapFS{"1_old.up.json": {Data: []byte("private-payload")}}, migrate.ErrInvalidArgument},
		{"CQL", fstest.MapFS{"1_events.up.cql": {Data: []byte("private-payload")}}, migrate.ErrInvalidArgument},
		{"symlink", fstest.MapFS{"1_person.up.cypher": {Data: []byte(indexCypher), Mode: fs.ModeSymlink}}, migrate.ErrInvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalog, err := ParseCatalog(tc.files)
			if !errors.Is(err, tc.want) || catalog != nil || strings.Contains(err.Error(), "private-payload") {
				t.Fatalf("invalid catalog=%+v err=%v", catalog, err)
			}
		})
	}
	if err := ValidateCatalog(nil); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("nil filesystem=%v", err)
	}
	if c, err := ParseCatalog(fstest.MapFS{}); err != nil || len(c.Migrations()) != 0 {
		t.Fatalf("empty catalog=%+v %v", c, err)
	}
}

func TestCatalogBoundsFilesStatementsAndProperties(t *testing.T) {
	if err := ValidateCatalog(migrationFS(strings.Repeat(" ", maxFileBytes)+indexCypher, "")); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("oversized file=%v", err)
	}
	properties := make([]string, 17)
	for i := range properties {
		properties[i] = fmt.Sprintf("p.p%d", i)
	}
	statement := "CREATE INDEX person FOR(p:Person) ON(" + strings.Join(properties, ",") + ")"
	if err := ValidateCatalog(migrationFS(statement, "")); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("too many properties=%v", err)
	}
	files := make(fstest.MapFS, maxCatalogFiles+1)
	for i := range maxCatalogFiles + 1 {
		files[fmt.Sprintf("%d_person.up.cypher", i)] = &fstest.MapFile{Data: []byte(indexCypher)}
	}
	if err := ValidateCatalog(files); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("too many files=%v", err)
	}
}

func TestCatalogRejectsUnicodeFoldAliasesAndCRHiddenCommands(t *testing.T) {
	for _, input := range []string{
		"CREATE INDEX K FOR(p:Person) ON(p.id)",
		"CREATE INDEX ordinary FOR(p:K) ON(p.id)",
		"CREATE INDEX ordinary FOR(p:Person) ON(p.ſ)",
		"CREATE INDEX `K` FOR(p:Person) ON(p.id)",
		"CREATE INDEX ordinary FOR(p:`ſ`) ON(p.id)",
		"CREATE CONSTRAINT ordinary FOR(p:Person) REQUIRE p.K IS UNIQUE",
		indexCypher + " // comment\rDROP INDEX another",
		indexCypher + "; // comment\rDROP INDEX another",
	} {
		if err := ValidateCatalog(migrationFS(input, "")); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatalf("non-ASCII alias or hidden command accepted: %v", err)
		}
	}
	for _, newline := range []string{"\r", "\r\n", "\n"} {
		catalog, err := ParseCatalog(migrationFS("// comment"+newline+indexCypher+"; // final", ""))
		if err != nil {
			t.Fatal(err)
		}
		statement, err := catalog.Statement("1", migrate.Up)
		if err != nil || statement.Cypher != "CREATE RANGE INDEX `person_email` FOR (n:`Person`) ON (n.`email`)" {
			t.Fatalf("line-ending changed canonical output: %+v %v", statement, err)
		}
	}
}

func TestCatalogPunctuationSeparatesKeywordsButWordsRequireWhitespace(t *testing.T) {
	for _, input := range []string{
		"CREATE INDEX person FOR(p:Person)ON(p.id)",
		"CREATE CONSTRAINT person FOR(p:Person)REQUIRE(p.id)IS UNIQUE",
		"CREATE CONSTRAINT person FOR(p:Person)REQUIRE p.id IS UNIQUE",
	} {
		if err := ValidateCatalog(migrationFS(input, "")); err != nil {
			t.Fatalf("valid punctuation boundary rejected: %v", err)
		}
	}
	for _, input := range []string{
		"CREATEINDEX person FOR(p:Person) ON(p.id)",
		"CREATE INDEX personFOR(p:Person)ON(p.id)",
		"CREATE CONSTRAINT person FOR(p:Person)REQUIREp.id IS UNIQUE",
		"CREATE CONSTRAINT person FOR(p:Person)REQUIRE p.idIS UNIQUE",
		"CREATE CONSTRAINT person FOR(p:Person)REQUIRE p.id ISUNIQUE",
	} {
		if err := ValidateCatalog(migrationFS(input, "")); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatalf("concatenated word tokens accepted: %v", err)
		}
	}
}

func TestRetainedSchemaIdentifiersOwnCompactStorage(t *testing.T) {
	// retainedIdentifier is the production retention boundary for names, labels
	// and properties. A short match must not pin the source-sized string.
	backing := strings.Repeat(" ", maxFileBytes/2) + "`Person`" + strings.Repeat(" ", maxFileBytes/2)
	view := backing[maxFileBytes/2 : maxFileBytes/2+len("`Person`")]
	retained := retainedIdentifier(view)
	start := uintptr(unsafe.Pointer(unsafe.StringData(backing)))
	end := start + uintptr(len(backing))
	address := uintptr(unsafe.Pointer(unsafe.StringData(retained)))
	if retained != "Person" || address >= start && address < end {
		t.Fatal("retained identifier still aliases the large source allocation")
	}
}

func TestParseCatalogClosesEachMigrationOnceAndPreservesCloseErrors(t *testing.T) {
	for _, failure := range []error{nil, errors.New("fixture close failed")} {
		filesystem := &countedCatalogFS{FS: migrationFS(indexCypher, ""), closeError: failure}
		catalog, err := ParseCatalog(filesystem)
		if !errors.Is(err, failure) || (failure != nil && catalog != nil) || filesystem.closes != 1 {
			t.Fatalf("close outcome: catalog=%+v error=%v closes=%d", catalog, err, filesystem.closes)
		}
	}
}

type countedCatalogFS struct {
	fs.FS
	closes     int
	closeError error
}

func (f *countedCatalogFS) Open(name string) (fs.File, error) {
	file, err := f.FS.Open(name)
	if err != nil || !strings.HasSuffix(name, ".cypher") {
		return file, err
	}
	return &countedCatalogFile{File: file, owner: f}, nil
}

type countedCatalogFile struct {
	fs.File
	owner *countedCatalogFS
}

func (f *countedCatalogFile) Close() error {
	f.owner.closes++
	return errors.Join(f.File.Close(), f.owner.closeError)
}

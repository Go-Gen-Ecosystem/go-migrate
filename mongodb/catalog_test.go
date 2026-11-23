// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package mongodb_test

import (
	"bytes"
	"errors"
	"io/fs"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/mongodb"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func catalogFiles(files map[string]string) fstest.MapFS {
	result := make(fstest.MapFS, len(files))
	for name, data := range files {
		result[name] = &fstest.MapFile{Data: []byte(data)}
	}
	return result
}

func openCatalog(t *testing.T, files map[string]string) *mongodb.Catalog {
	t.Helper()
	catalog, err := mongodb.OpenCatalog(catalogFiles(files))
	if err != nil {
		t.Fatal(err)
	}
	return catalog
}

func keys(t *testing.T, doc bson.Raw) []string {
	t.Helper()
	elements, err := doc.Elements()
	if err != nil {
		t.Fatal(err)
	}
	result := make([]string, len(elements))
	for i, element := range elements {
		result[i] = element.Key()
	}
	return result
}

func TestExtendedJSONPreviewRoundTripsOrderedBSON(t *testing.T) {
	const body = `[{"createIndexes":"items","indexes":[{"name":"compound","key":{"z":1,"a":-1}}]},{"insert":"items","documents":[{"x":{"$numberLong":"9007199254740993"}}]}]`
	c := openCatalog(t, map[string]string{"1_index.up.json": body})
	preview, err := c.ExtendedJSON("1", migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	actual, err := c.Commands("1", migrate.Up)
	if err != nil || len(actual) != len(preview) {
		t.Fatalf("preview has %d commands, catalog has %d, err=%v", len(preview), len(actual), err)
	}
	for i, text := range preview {
		var got bson.Raw
		if err := bson.UnmarshalExtJSON([]byte(text), true, &got); err != nil || !bytes.Equal(got, actual[i]) {
			t.Fatalf("command %d changed BSON order or type in preview: err=%v", i+1, err)
		}
	}
}

func TestCatalogPreservesOrderedTypedCommandsAndNumericVersions(t *testing.T) {
	const up = `[
{"insert":"items","documents":[{"_id":{"$oid":"507f1f77bcf86cd799439011"},"counter":{"$numberLong":"9007199254740993"},"small":{"$numberInt":"2"},"money":{"$numberDecimal":"1.2300"},"when":{"$date":{"$numberLong":"1700000000000"}},"data":{"$binary":{"base64":"AQID","subType":"80"}},"rx":{"$regularExpression":{"pattern":"^x","options":"i"}},"stamp":{"$timestamp":{"t":3,"i":7}},"nothing":null}],"ordered":true},
{"update":"items","updates":[{"q":{"kind":"selected","_id":{"$oid":"507f1f77bcf86cd799439011"}},"u":{"$set":{"counter":{"$numberLong":"9007199254740994"}}},"multi":false}]},
{"delete":"items","deletes":[{"q":{"kind":"delete-only","marker":{"$oid":"507f1f77bcf86cd799439011"}},"limit":1}]},
{"createIndexes":"items","indexes":[{"key":{"second":1,"first":-1},"name":"ordered_compound","unique":true}]}]`
	catalog := openCatalog(t, map[string]string{
		"nested/0001_seed_items.up.json":   up,
		"nested/0001_seed_items.down.json": `[{"delete":"items","deletes":[{"q":{"_id":{"$oid":"507f1f77bcf86cd799439011"}},"limit":1}]}]`,
		"1.02_later.up.json":               `[{"create":"later"}]`,
		"10_last.up.json":                  `[{"create":"last"}]`,
		"README.md":                        "documentation",
		".hidden/bad.sql":                  "ignored",
	})
	metadata := catalog.Migrations()
	versions := make([]string, len(metadata))
	for i, m := range metadata {
		versions[i] = m.Version
	}
	if !reflect.DeepEqual(versions, []string{"1", "1.2", "10"}) {
		t.Fatalf("numeric versions=%v", versions)
	}
	if metadata[0].Description != "seed items" || !metadata[0].Reversible || metadata[0].UpFile != "nested/0001_seed_items.up.json" || metadata[0].DownFile != "nested/0001_seed_items.down.json" || len(metadata[0].Checksum) != 64 {
		t.Fatalf("metadata=%+v", metadata[0])
	}
	commands, err := catalog.Commands("001.0", migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	if len(commands) != 4 || !reflect.DeepEqual(keys(t, commands[0]), []string{"insert", "documents", "ordered"}) {
		t.Fatal("command/field order changed")
	}
	values, err := commands[0].Lookup("documents").Array().Values()
	if err != nil {
		t.Fatal(err)
	}
	document := values[0].Document()
	for name, want := range map[string]bson.Type{"_id": bson.TypeObjectID, "counter": bson.TypeInt64, "small": bson.TypeInt32, "money": bson.TypeDecimal128, "when": bson.TypeDateTime, "data": bson.TypeBinary, "rx": bson.TypeRegex, "stamp": bson.TypeTimestamp, "nothing": bson.TypeNull} {
		if got := document.Lookup(name).Type; got != want {
			t.Fatalf("%s type=%v want%v", name, got, want)
		}
	}
	if document.Lookup("counter").Int64() != 9007199254740993 {
		t.Fatal("64-bit integer precision changed")
	}
	updates, _ := commands[1].Lookup("updates").Array().Values()
	query := updates[0].Document().Lookup("q").Document()
	if !reflect.DeepEqual(keys(t, query), []string{"kind", "_id"}) || query.Lookup("kind").StringValue() != "selected" || query.Lookup("_id").Type != bson.TypeObjectID {
		t.Fatal("update selector was reconstructed or flattened")
	}
	deletes, _ := commands[2].Lookup("deletes").Array().Values()
	query = deletes[0].Document().Lookup("q").Document()
	if query.Lookup("kind").StringValue() != "delete-only" || query.Lookup("marker").Type != bson.TypeObjectID {
		t.Fatal("delete selector was replaced or flattened")
	}
	indexes, _ := commands[3].Lookup("indexes").Array().Values()
	if !reflect.DeepEqual(keys(t, indexes[0].Document().Lookup("key").Document()), []string{"second", "first"}) {
		t.Fatal("compound index field order changed")
	}
	if down, err := catalog.Commands("1", migrate.Down); err != nil || len(down) != 1 {
		t.Fatalf("Down=%v err=%v", down, err)
	}
}

func TestCatalogCopiesMetadataInputAndCommandBytes(t *testing.T) {
	files := catalogFiles(map[string]string{"1_insert.up.json": `[{"insert":"items","documents":[{"value":1}]}]`})
	catalog, err := mongodb.OpenCatalog(files)
	if err != nil {
		t.Fatal(err)
	}
	metadata := catalog.Migrations()
	checksum := metadata[0].Checksum
	metadata[0].Version = "mutated"
	metadata[0].Checksum = "changed"
	first, err := catalog.Commands("1", migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	original := bytes.Clone(first[0])
	first[0][4] ^= 1
	first[0] = bson.Raw{0}
	for i := range files["1_insert.up.json"].Data {
		files["1_insert.up.json"].Data[i] = 'x'
	}
	next, err := catalog.Commands("1", migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	if len(next) != 1 || !bytes.Equal(next[0], original) || catalog.Migrations()[0].Version != "1" || catalog.Migrations()[0].Checksum != checksum {
		t.Fatal("caller mutations changed catalog")
	}
}

func TestCatalogChecksumUsesOnlyOrderedTypedUpBSON(t *testing.T) {
	checksum := func(up, down string) string {
		t.Helper()
		files := map[string]string{"1_change.up.json": up}
		if down != "" {
			files["1_change.down.json"] = down
		}
		return openCatalog(t, files).Migrations()[0].Checksum
	}
	base := `[{"insert":"items","documents":[{"a":1,"b":2}]}]`
	want := checksum(base, `[{"delete":"items","deletes":[{"q":{"a":1},"limit":1}]}]`)
	if got := checksum("\n [ { \"insert\" : \"items\", \"documents\" : [ { \"a\" : {\"$numberInt\":\"1\"}, \"b\" : 2 } ] } ] \n", `[{"delete":"items","deletes":[{"q":{"a":2},"limit":1}]}]`); got != want {
		t.Fatal("whitespace, equivalent int32 spelling or Down-only edit changed checksum")
	}
	for _, changed := range []string{
		`[{"insert":"items","documents":[{"a":3,"b":2}]}]`,
		`[{"insert":"items","documents":[{"b":2,"a":1}]}]`,
		`[{"insert":"items","documents":[{"a":{"$numberLong":"1"},"b":2}]}]`,
	} {
		if checksum(changed, "") == want {
			t.Fatal("Up value/type/field order did not affect checksum")
		}
	}
	first := `{"create":"first"}`
	second := `{"create":"second"}`
	if checksum("["+first+","+second+"]", "") == checksum("["+second+","+first+"]", "") {
		t.Fatal("command order did not affect checksum")
	}
}

func TestCatalogRejectsAmbiguousVersionsAndMixedSources(t *testing.T) {
	command := `[{"create":"items"}]`
	for name, files := range map[string]map[string]string{
		"SQL contamination":        {"1_one.up.json": command, "2_two.sql": "SELECT 1;"},
		"unversioned JSON":         {"settings.json": command},
		"invalid version":          {"1.x_bad.up.json": command},
		"repeatable":               {"R__refresh.up.json": command},
		"missing direction":        {"1_bad.json": command},
		"empty description":        {"1___.up.json": command},
		"canonical duplicate":      {"001_one.up.json": command, "1.0_one.up.json": command},
		"conflicting pair":         {"1_one.up.json": command, "1_other.down.json": command},
		"pair different directory": {"a/1_one.up.json": command, "b/1_one.down.json": command},
		"Down only":                {"1_one.down.json": command},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := mongodb.OpenCatalog(catalogFiles(files)); err == nil {
				t.Fatal("invalid/mixed source accepted")
			}
		})
	}
	if _, err := mongodb.OpenCatalog(nil); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("nil FS error=%v", err)
	}
	catalog, err := mongodb.OpenCatalog(fstest.MapFS{})
	if err != nil || len(catalog.Migrations()) != 0 {
		t.Fatalf("empty catalog: %v", err)
	}
	if _, err := mongodb.OpenCatalog(fstest.MapFS{"1_link.up.json": {Mode: fs.ModeSymlink, Data: []byte("secret")}}); err == nil {
		t.Fatal("symlink migration accepted")
	}
}

func TestCatalogRejectsBadJSONWithoutDocumentLeak(t *testing.T) {
	const secret = "sensitive-document-value"
	for name, body := range map[string]string{
		"empty": "", "array empty": "[]", "object": `{"create":"items"}`, "null": "null", "shell": `db.items.insertOne({secret:"` + secret + `"})`,
		"trailing":          `[{"create":"items"}] ` + secret,
		"primitive command": `["` + secret + `"]`,
		"top duplicate":     `[{"insert":"items","insert":"` + secret + `","documents":[{}]}]`,
		"nested duplicate":  `[{"insert":"items","documents":[{"x":"` + secret + `","x":1}]}]`,
		"escaped duplicate": `[{"insert":"items","documents":[{"x":"` + secret + `","\u0078":1}]}]`,
		"wrapper duplicate": `[{"insert":"items","documents":[{"x":{"$numberLong":"` + secret + `","$numberLong":"1"}}]}]`,
		"bad Extended JSON": `[{"insert":"items","documents":[{"x":{"$numberLong":"` + secret + `"}}]}]`,
		"partial second":    `[{"create":"items"},{"insert":"items","documents":[{"secret":"` + secret + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := mongodb.OpenCatalog(catalogFiles(map[string]string{"1_bad.up.json": body}))
			if err == nil || !strings.Contains(err.Error(), "1_bad.up.json: command ") || strings.Contains(err.Error(), secret) {
				t.Fatalf("error missing location or leaked document: %v", err)
			}
		})
	}
	_, err := mongodb.OpenCatalog(catalogFiles(map[string]string{"1_second.up.json": `[{"create":"items"},{"delete":"items","deletes":[{"limit":1}]}]`}))
	if err == nil || !strings.Contains(err.Error(), "command 2:") {
		t.Fatalf("command index=%v", err)
	}
}

func TestCatalogRejectsRunnerOwnedAndMalformedWriteCommands(t *testing.T) {
	for name, command := range map[string]string{
		"unknown command":                `{"dropDatabase":1}`,
		"command not first":              `{"documents":[{}],"insert":"items"}`,
		"write concern":                  `{"insert":"items","documents":[{}],"writeConcern":{"w":0}}`,
		"session":                        `{"insert":"items","documents":[{}],"lsid":{"id":"secret"}}`,
		"transaction":                    `{"create":"items","autocommit":false}`,
		"transaction number":             `{"create":"items","txnNumber":{"$numberLong":"1"}}`,
		"database":                       `{"create":"items","$db":"admin"}`,
		"protected history":              `{"create":"gomigrate_history"}`,
		"protected lock":                 `{"delete":"GOMIGRATE_lock","deletes":[{"q":{},"limit":0}]}`,
		"system collection":              `{"create":"system.users"}`,
		"missing insert documents":       `{"insert":"items"}`,
		"empty insert documents":         `{"insert":"items","documents":[]}`,
		"non document insert":            `{"insert":"items","documents":[1]}`,
		"missing delete q":               `{"delete":"items","deletes":[{"limit":0}]}`,
		"typo delete query":              `{"delete":"items","deletes":[{"query":{"kind":"selected"},"limit":0}]}`,
		"null delete q":                  `{"delete":"items","deletes":[{"q":null,"limit":0}]}`,
		"missing limit":                  `{"delete":"items","deletes":[{"q":{"kind":"selected"}}]}`,
		"double limit":                   `{"delete":"items","deletes":[{"q":{},"limit":{"$numberDouble":"0.0"}}]}`,
		"invalid limit":                  `{"delete":"items","deletes":[{"q":{},"limit":2}]}`,
		"missing update q":               `{"update":"items","updates":[{"u":{"$set":{"x":1}}}]}`,
		"missing update u":               `{"update":"items","updates":[{"q":{}}]}`,
		"mixed update":                   `{"update":"items","updates":[{"q":{},"u":{"$set":{"x":1},"replacement":2}}]}`,
		"invalid multi":                  `{"update":"items","updates":[{"q":{},"u":{},"multi":"true"}]}`,
		"unsupported pipeline stage":     `{"update":"items","updates":[{"q":{},"u":[{"$out":"other"}]}]}`,
		"nontransactional capped create": `{"create":"items","capped":true,"size":100}`,
		"empty index key":                `{"createIndexes":"items","indexes":[{"key":{},"name":"x"}]}`,
		"missing index name":             `{"createIndexes":"items","indexes":[{"key":{"x":1}}]}`,
		"invalid unique":                 `{"createIndexes":"items","indexes":[{"key":{"x":1},"name":"x","unique":1}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := mongodb.OpenCatalog(catalogFiles(map[string]string{"1_bad.up.json": "[" + command + "]"})); err == nil {
				t.Fatal("invalid command accepted")
			}
		})
	}
}

func TestCatalogAcceptsExplicitNativeWriteSemantics(t *testing.T) {
	for _, command := range []string{
		`{"delete":"items","deletes":[{"q":{},"limit":0}]}`,
		`{"delete":"items","deletes":[{"q":{"kind":"selected"},"limit":{"$numberLong":"1"},"hint":{"kind":1}}]}`,
		`{"update":"items","updates":[{"q":{},"u":{"replacement":1},"upsert":false,"multi":false}]}`,
		`{"update":"items","updates":[{"q":{},"u":[{"$set":{"x":1}},{"$unset":"old"}]}]}`,
		`{"create":"items","validator":{"age":{"$gte":0}},"validationLevel":"strict","validationAction":"error"}`,
		`{"createIndexes":"items","indexes":[{"key":{"expires":1},"name":"ttl","expireAfterSeconds":3600,"sparse":true}]}`,
		`{"insert":"items","documents":[{"writeConcern":"user data","lsid":"user data"}],"ordered":false}`,
	} {
		catalog := openCatalog(t, map[string]string{"1_valid.up.json": "[" + command + "]"})
		if commands, err := catalog.Commands("1", migrate.Up); err != nil || len(commands) != 1 {
			t.Fatalf("valid native command unavailable: %v", err)
		}
	}
}

func TestCatalogCommandsErrorsAndResourceLimits(t *testing.T) {
	catalog := openCatalog(t, map[string]string{"1_create.up.json": `[{"create":"items"}]`})
	for _, tc := range []struct {
		version string
		dir     migrate.Direction
		want    error
	}{{"1", migrate.Down, migrate.ErrIrreversible}, {"2", migrate.Up, migrate.ErrVersionNotFound}, {"main", migrate.Up, migrate.ErrInvalidVersion}, {"1", migrate.Direction(42), migrate.ErrInvalidArgument}} {
		if _, err := catalog.Commands(tc.version, tc.dir); !errors.Is(err, tc.want) {
			t.Fatalf("Commands error=%v want%v", err, tc.want)
		}
	}
	deep := `[{"insert":"items","documents":[{"x":` + strings.Repeat(`{"x":`, 101) + `0` + strings.Repeat(`}`, 101) + `}]}]`
	if _, err := mongodb.OpenCatalog(catalogFiles(map[string]string{"1_deep.up.json": deep})); err == nil {
		t.Fatal("JSON depth cap not enforced")
	}
	many := `[` + strings.Repeat(`{"create":"items"},`, 10000) + `{"create":"items"}]`
	if _, err := mongodb.OpenCatalog(catalogFiles(map[string]string{"1_many.up.json": many})); err == nil {
		t.Fatal("per-file command cap not enforced")
	}
}

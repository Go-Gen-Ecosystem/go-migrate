// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cassandra

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/cqlrunner"
)

func tableFixture(t *testing.T) (*fixtureMetadata, targetSnapshot, Statement) {
	t.Helper()
	f := topologyFixture(t)
	st, err := compileStatement([]byte(`CREATE TABLE "Events" ("Tenant" uuid, "Bucket" int, "At" timestamp, "Seq" bigint, "Value" text, PRIMARY KEY (("Tenant","Bucket"),"At","Seq"))`))
	if err != nil {
		t.Fatal(err)
	}
	for _, node := range f.nodes {
		f.data[node.ID][tableMetadataQuery] = []map[string]any{{"table_name": st.Name, "id": evidenceUUID(t, metadataTable), "flags": []string{"compound"}, "default_time_to_live": int32(0), "gc_grace_seconds": int32(864000), "cdc": false, "extensions": map[string][]byte{}, "comment": ""}}
		f.data[node.ID][columnMetadataQuery] = []map[string]any{
			{"column_name": "Value", "kind": "regular", "position": int32(-1), "type": "text", "clustering_order": "none"},
			{"column_name": "Seq", "kind": "clustering", "position": int32(1), "type": "bigint", "clustering_order": "asc"},
			{"column_name": "Tenant", "kind": "partition_key", "position": int32(0), "type": "uuid", "clustering_order": "none"},
			{"column_name": "At", "kind": "clustering", "position": int32(0), "type": "timestamp", "clustering_order": "asc"},
			{"column_name": "Bucket", "kind": "partition_key", "position": int32(1), "type": "int", "clustering_order": "none"},
		}
		f.data[node.ID][tableDescribeQuery("app", st.Name)] = tableDescriptorFixture(st, metadataTable)
	}
	target, err := readTargetFrom(t.Context(), f, "app")
	if err != nil {
		t.Fatal(err)
	}
	return f, target, st
}

func tableDescriptorFixture(st Statement, id string) []map[string]any {
	create := strings.Replace(st.CQL, "CREATE TABLE ", "CREATE TABLE \"app\".", 1)
	create += " WITH ID = " + id
	if len(st.ClusteringKey) != 0 {
		order := make([]string, 0, len(st.ClusteringKey))
		for _, name := range st.ClusteringKey {
			order = append(order, quote(name)+" ASC")
		}
		create += " AND CLUSTERING ORDER BY (" + strings.Join(order, ", ") + ")"
	}
	create += " AND cdc = false AND comment = '' AND default_time_to_live = 0 AND extensions = {} AND gc_grace_seconds = 864000;"
	return []map[string]any{{"keyspace_name": "app", "type": "table", "name": quote(st.Name), "create_statement": create}}
}

func TestTableEvidenceBindsUUIDAndExactNativeSchema(t *testing.T) {
	f, target, st := tableFixture(t)
	before, err := inspectTableFrom(t.Context(), f, target, st.Name, false)
	if err != nil || before.ID != metadataTable || before.Fingerprint == "" || !before.matches(st) {
		t.Fatalf("invalid schema proof=%+v error=%v", before, err)
	}
	changed := st
	changed.PartitionKey = []string{"Bucket", "Tenant"}
	if before.matches(changed) {
		t.Fatal("partition key order was ignored")
	}
	changed = st
	changed.ClusteringKey = []string{"Seq", "At"}
	if before.matches(changed) {
		t.Fatal("clustering order was ignored")
	}
	for _, node := range f.nodes {
		f.data[node.ID][tableMetadataQuery][0]["id"] = evidenceUUID(t, "30000000-0000-4000-8000-000000000002")
		f.data[node.ID][tableDescribeQuery("app", st.Name)] = tableDescriptorFixture(st, "30000000-0000-4000-8000-000000000002")
	}
	after, err := inspectTableFrom(t.Context(), f, target, st.Name, false)
	if err != nil || before.Fingerprint == after.Fingerprint || before.ID == after.ID || !after.matches(st) {
		t.Fatalf("physical ownership was conflated with shape: %+v error=%v", after, err)
	}
	f.data[metadataNodeA][columnMetadataQuery][0]["column_name"] = "changed"
	if before.Columns[0].Name != "At" {
		t.Fatal("schema evidence retained driver metadata alias")
	}
}

func TestTableEvidenceDistinguishesAbsenceFromUnavailability(t *testing.T) {
	f, target, st := tableFixture(t)
	for _, node := range f.nodes {
		delete(f.data[node.ID], tableMetadataQuery)
		delete(f.data[node.ID], columnMetadataQuery)
		delete(f.data[node.ID], tableDescribeQuery("app", st.Name))
	}
	absent, err := inspectTableFrom(t.Context(), f, target, st.Name, false)
	if err != nil || absent.ID != "" || absent.Fingerprint == "" || absent.matches(st) {
		t.Fatalf("table absence not proved: %+v %v", absent, err)
	}
	f.err = errors.New("private-driver-message")
	if _, err := inspectTableFrom(t.Context(), f, target, st.Name, false); err == nil || strings.Contains(err.Error(), "private-driver-message") {
		t.Fatalf("unavailable metadata became absence/leaked: %v", err)
	}
}

func TestTableEvidenceRejectsDependenciesDriftAndUnsupportedSchema(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*fixtureMetadata)
	}{
		{"secondary index", func(f *fixtureMetadata) {
			f.data[metadataNodeA][indexMetadataQuery] = []map[string]any{{"index_name": "foreign"}}
		}},
		{"trigger", func(f *fixtureMetadata) {
			f.data[metadataNodeA][triggerMetadataQuery] = []map[string]any{{"trigger_name": "foreign"}}
		}},
		{"view", func(f *fixtureMetadata) {
			f.data[metadataNodeA][viewMetadataQuery] = []map[string]any{{"view_name": "foreign", "base_table_name": "Events"}}
		}},
		{"UUID disagreement", func(f *fixtureMetadata) {
			f.data[metadataNodeA][tableMetadataQuery][0]["id"] = evidenceUUID(t, "30000000-0000-4000-8000-000000000002")
		}},
		{"missing member table", func(f *fixtureMetadata) {
			delete(f.data[metadataNodeA], tableMetadataQuery)
			delete(f.data[metadataNodeA], columnMetadataQuery)
		}},
		{"orphan columns", func(f *fixtureMetadata) { delete(f.data[metadataNodeA], tableMetadataQuery) }},
		{"TTL", func(f *fixtureMetadata) {
			f.data[metadataNodeA][tableMetadataQuery][0]["default_time_to_live"] = int32(60)
		}},
		{"CDC", func(f *fixtureMetadata) { f.data[metadataNodeA][tableMetadataQuery][0]["cdc"] = true }},
		{"gc grace", func(f *fixtureMetadata) { f.data[metadataNodeA][tableMetadataQuery][0]["gc_grace_seconds"] = int32(0) }},
		{"extensions", func(f *fixtureMetadata) {
			f.data[metadataNodeA][tableMetadataQuery][0]["extensions"] = map[string][]byte{"foreign": {1}}
		}},
		{"dense flags", func(f *fixtureMetadata) {
			f.data[metadataNodeA][tableMetadataQuery][0]["flags"] = []string{"compound", "dense"}
		}},
		{"static column", func(f *fixtureMetadata) { f.data[metadataNodeA][columnMetadataQuery][0]["kind"] = "static" }},
		{"DESC clustering", func(f *fixtureMetadata) { f.data[metadataNodeA][columnMetadataQuery][1]["clustering_order"] = "desc" }},
		{"key position gap", func(f *fixtureMetadata) { f.data[metadataNodeA][columnMetadataQuery][4]["position"] = int32(2) }},
		{"collection", func(f *fixtureMetadata) { f.data[metadataNodeA][columnMetadataQuery][0]["type"] = "list<text>" }},
		{"duplicate column", func(f *fixtureMetadata) {
			f.data[metadataNodeA][columnMetadataQuery] = append(f.data[metadataNodeA][columnMetadataQuery], f.data[metadataNodeA][columnMetadataQuery][0])
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, target, st := tableFixture(t)
			tc.change(f)
			if _, err := inspectTableFrom(t.Context(), f, target, st.Name, false); err == nil {
				t.Fatal("unsafe schema evidence certified")
			}
		})
	}
}

func TestTableObservationRejectsStaleOrOmittedTarget(t *testing.T) {
	f, target, st := tableFixture(t)
	replaceMetadataField(f, localMetadataQuery, "schema_version", evidenceUUID(t, metadataChangedSchema))
	replaceMetadataField(f, peerMetadataQuery, "schema_version", evidenceUUID(t, metadataChangedSchema))
	if _, err := inspectTableFrom(t.Context(), f, target, st.Name, false); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("stale schema sample certified: %v", err)
	}
	current, err := readTargetFrom(t.Context(), f, "app")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inspectTableFrom(t.Context(), f, current, st.Name, false); err != nil {
		t.Fatal(err)
	}
	current.Nodes = current.Nodes[:1]
	if _, err := inspectTableFrom(t.Context(), f, current, st.Name, false); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("omitted target member certified: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := inspectTableFrom(ctx, f, target, st.Name, false); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestQualifiedDDLUsesOnlyCanonicalChosenKeyspaceAndID(t *testing.T) {
	_, _, st := tableFixture(t)
	qualified, err := cqlrunner.QualifiedDDL("MixedSpace", toCompiled(st), metadataTable)
	if err != nil || !strings.HasPrefix(qualified, `CREATE TABLE "MixedSpace"."Events" (`) || !strings.HasSuffix(qualified, " WITH ID = "+metadataTable) || strings.Contains(qualified, "USE ") {
		t.Fatalf("unsafe qualifiedCREATE: %s %v", qualified, err)
	}
	down, err := compileStatement([]byte(`DROP TABLE "Events"`))
	if err != nil {
		t.Fatal(err)
	}
	if actual, err := cqlrunner.QualifiedDDL("MixedSpace", toCompiled(down), ""); err != nil || actual != `DROP TABLE "MixedSpace"."Events"` {
		t.Fatalf("wrong qualifiedDROP=%s %v", actual, err)
	}
	for _, tc := range []struct {
		keyspace  string
		statement Statement
		id        string
	}{
		{"system", st, metadataTable}, {"unsafe.keyspace", st, metadataTable}, {"app", st, ""}, {"app", down, metadataTable},
	} {
		if _, err := cqlrunner.QualifiedDDL(tc.keyspace, toCompiled(tc.statement), tc.id); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatalf("unsafe DDL input accepted: %v", err)
		}
	}
	mutated := st
	mutated.Columns = slices.Clone(st.Columns)
	mutated.Columns[0].Type = "text"
	if _, err := cqlrunner.QualifiedDDL("app", toCompiled(mutated), metadataTable); err == nil {
		t.Fatal("modified typed schema bypassed canonical text check")
	}
	if _, _, err := inspectJournalTable(t.Context(), nil, "app"); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
}

func TestCounterEvidenceMatchesOnlyAdmittedCounterShape(t *testing.T) {
	f, target, _ := tableFixture(t)
	st, err := compileStatement([]byte(`CREATE TABLE "Events" (id uuid PRIMARY KEY, total counter)`))
	if err != nil {
		t.Fatal(err)
	}
	for _, node := range f.nodes {
		f.data[node.ID][tableMetadataQuery][0]["flags"] = []string{"counter", "compound"}
		f.data[node.ID][columnMetadataQuery] = []map[string]any{
			{"column_name": "id", "type": "uuid", "kind": "partition_key", "position": int32(0), "clustering_order": "none"},
			{"column_name": "total", "type": "counter", "kind": "regular", "position": int32(-1), "clustering_order": "none"},
		}
		f.data[node.ID][tableDescribeQuery("app", st.Name)] = tableDescriptorFixture(st, metadataTable)
	}
	obj, err := inspectTableFrom(t.Context(), f, target, st.Name, false)
	if err != nil || !obj.matches(st) || !reflect.DeepEqual(obj.Flags, []string{"compound", "counter"}) {
		t.Fatalf("supported counter shape rejected: %+v %v", obj, err)
	}
}

func TestTableEvidenceRequiresRuntimeShapeAndIdentity(t *testing.T) {
	for _, scenario := range []string{"missing", "UUID", "column", "key order", "TTL", "comment decoy", "dependencies", "trailing statement", "permission", "timeout"} {
		t.Run(scenario, func(t *testing.T) {
			f, target, st := tableFixture(t)
			query := tableDescribeQuery("app", st.Name)
			// Both replicas retain identical persisted metadata and schema UUID;
			// even identical live descriptors must agree with that physical shape.
			for _, node := range f.nodes {
				row := f.data[node.ID][query][0]
				text := row["create_statement"].(string)
				switch scenario {
				case "missing":
					delete(f.data[node.ID], query)
				case "UUID":
					row["create_statement"] = strings.Replace(text, metadataTable, metadataChangedSchema, 1)
				case "column":
					row["create_statement"] = strings.Replace(text, `"Value" text`, `"Value" bigint`, 1)
				case "key order":
					row["create_statement"] = strings.Replace(text, `("Tenant", "Bucket")`, `("Bucket", "Tenant")`, 1)
				case "TTL":
					row["create_statement"] = strings.Replace(text, "default_time_to_live = 0", "default_time_to_live = 7", 1)
				case "comment decoy":
					row["create_statement"] = strings.Replace(strings.Replace(text, " WITH ID = "+metadataTable, " WITH ID = "+metadataChangedSchema, 1), "comment = ''", "comment = 'WITH ID = "+metadataTable+" AND default_time_to_live = 0'", 1)
				case "dependencies":
					f.data[node.ID][query] = append(f.data[node.ID][query], map[string]any{"type": "index"})
				case "trailing statement":
					row["create_statement"] = text + " DROP TABLE app.Events;"
				case "permission", "timeout":
					if f.queryErrors == nil {
						f.queryErrors = map[string]map[string]error{}
					}
					cause := errors.New("private authentication details")
					if scenario == "timeout" {
						cause = context.DeadlineExceeded
					}
					f.queryErrors[node.ID] = map[string]error{query: cause}
				}
			}
			if _, err := inspectTableFrom(t.Context(), f, target, st.Name, false); !errors.Is(err, ErrEvidence) || strings.Contains(err.Error(), "private") {
				t.Fatalf("runtime mismatch certified: %v", err)
			}
		})
	}
}

type descriptorRequestError struct {
	code    int
	message string
}

func (e descriptorRequestError) Code() int       { return e.code }
func (e descriptorRequestError) Message() string { return e.message }
func (e descriptorRequestError) Error() string   { return e.message }

func TestRuntimeAbsenceRequiresExactNativeMissingTable(t *testing.T) {
	query := tableDescribeQuery("app", "Events")
	message := "Table 'Events' not found in keyspace 'app'"
	for _, tc := range []struct {
		code    int
		message string
		want    bool
	}{
		{gocql.ErrCodeInvalid, message, true},
		{gocql.ErrCodeUnauthorized, message, false},
		{gocql.ErrCodeSyntax, message, false},
		{gocql.ErrCodeInvalid, "'app' not found in keyspaces", false},
		{gocql.ErrCodeInvalid, "Table 'other' not found in keyspace 'app'", false},
		{gocql.ErrCodeInvalid, message + " private suffix", false},
	} {
		if got := missingDescribedTable(query, descriptorRequestError{tc.code, tc.message}); got != tc.want {
			t.Fatalf("missing classification=%v want=%v", got, tc.want)
		}
	}
	if missingDescribedTable(query, errors.New(message)) || missingDescribedTable("SELECT x FROM app.Events", descriptorRequestError{gocql.ErrCodeInvalid, message}) {
		t.Fatal("untyped or unrelated error proved absence")
	}
	f, target, st := tableFixture(t)
	for _, node := range f.nodes {
		delete(f.data[node.ID], tableMetadataQuery)
		delete(f.data[node.ID], columnMetadataQuery)
	}
	if _, err := inspectTableFrom(t.Context(), f, target, st.Name, false); !errors.Is(err, ErrEvidence) {
		t.Fatalf("raw absence overrode live presence: %v", err)
	}
}

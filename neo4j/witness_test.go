// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package neo4j

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	bolt "github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

const previousWitness = "0123456789abcdef0123456789abcdef"
const nextWitness = "fedcba9876543210fedcba9876543210"

type witnessFixture struct {
	indexes, constraints map[string][]*bolt.Record
	executed             []string
	reads                int
	readErr, execErr     error
	failExec             int
	afterExec            func(int)
}

func newWitnessFixture() *witnessFixture {
	f := &witnessFixture{indexes: make(map[string][]*bolt.Record), constraints: make(map[string][]*bolt.Record)}
	f.indexes[witnessPrefix+previousWitness] = []*bolt.Record{indexRecord(witnessPrefix+previousWitness, witnessLabel, []string{"w_" + previousWitness}, nil)}
	return f
}

func (f *witnessFixture) rows(ctx context.Context, query string, params map[string]any) ([]*bolt.Record, error) {
	f.reads++
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f.readErr != nil {
		return nil, f.readErr
	}
	name, _ := params["name"].(string)
	switch query {
	case indexEvidence:
		return f.indexes[name], nil
	case constraintEvidence:
		return f.constraints[name], nil
	default:
		return nil, errors.New("unexpected evidence query")
	}
}

func (f *witnessFixture) exec(ctx context.Context, query string, _ map[string]any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.executed = append(f.executed, query)
	if f.afterExec != nil {
		f.afterExec(len(f.executed))
	}
	if len(f.executed) == f.failExec {
		return f.execErr
	}
	return nil
}

func indexRecord(name, label string, properties []string, owner any) *bolt.Record {
	return &bolt.Record{
		Keys:   []string{"id", "name", "type", "entityType", "labelsOrTypes", "properties", "indexProvider", "state", "owningConstraint"},
		Values: []any{int64(12), name, "RANGE", "NODE", []any{label}, stringValues(properties), "range-1.0", "ONLINE", owner},
	}
}

func constraintRecord(name, label string, properties []string) *bolt.Record {
	return &bolt.Record{
		Keys:   []string{"id", "name", "type", "entityType", "labelsOrTypes", "properties", "ownedIndex"},
		Values: []any{int64(13), name, "UNIQUENESS", "NODE", []any{label}, stringValues(properties), name},
	}
}

func stringValues(values []string) []any {
	out := make([]any, len(values))
	for i, value := range values {
		out[i] = value
	}
	return out
}

func setEvidence(row *bolt.Record, key string, value any) {
	row.Values[slices.Index(row.Keys, key)] = value
}

func witnessStatement(t *testing.T, cypher string) Statement {
	t.Helper()
	st, err := compileStatement([]byte(cypher))
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestWitnessSchemaProofAndPhysicalFingerprint(t *testing.T) {
	f := newWitnessFixture()
	st := witnessStatement(t, "CREATE RANGE INDEX app FOR (n:Person) ON (n.last, n.first)")
	obj, err := inspectStatement(t.Context(), f, st)
	if err != nil || obj.Exists || validateSchemaBefore(st, obj) != nil {
		t.Fatalf("create absence proof=%+v error=%v", obj, err)
	}
	f.indexes[st.Name] = []*bolt.Record{indexRecord(st.Name, st.Label, st.Properties, nil)}
	obj, err = inspectStatement(t.Context(), f, st)
	if err != nil || validateSchemaAfter(st, obj) != nil || validateSchemaBefore(st, obj) == nil {
		t.Fatalf("range proof=%+v error=%v", obj, err)
	}
	for _, mutate := range []func(*schemaObject){
		func(o *schemaObject) { o.ID++ },
		func(o *schemaObject) { o.Properties = []string{"first", "last"} },
		func(o *schemaObject) { o.State = "POPULATING" },
	} {
		changed := obj
		mutate(&changed)
		if schemaFingerprint(changed) == schemaFingerprint(obj) {
			t.Fatal("approval fingerprint omitted physical identity, order or state")
		}
	}
	setEvidence(f.indexes[st.Name][0], "properties", []any{"mutated"})
	if !slices.Equal(obj.Properties, []string{"last", "first"}) {
		t.Fatal("observed schema aliases driver record")
	}
	st = witnessStatement(t, "CREATE CONSTRAINT unique_person FOR (n:Person) REQUIRE (n.last,n.first) IS UNIQUE")
	f.indexes[st.Name] = []*bolt.Record{indexRecord(st.Name, st.Label, st.Properties, st.Name)}
	f.constraints[st.Name] = []*bolt.Record{constraintRecord(st.Name, st.Label, st.Properties)}
	obj, err = inspectStatement(t.Context(), f, st)
	if err != nil || obj.ID != 13 || obj.BackingID != 12 || obj.OwnedIndex != st.Name || validateSchemaAfter(st, obj) != nil {
		t.Fatalf("constraint ownership proof=%+v error=%v", obj, err)
	}
	changed := obj
	changed.BackingID++
	if schemaFingerprint(obj) == schemaFingerprint(changed) {
		t.Fatal("fingerprint omitted backing physical identity")
	}
}

func TestWitnessRejectsForeignAndMalformedSchemaEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*witnessFixture, *bolt.Record)
	}{
		{"lookup", func(_ *witnessFixture, r *bolt.Record) { setEvidence(r, "type", "LOOKUP") }},
		{"relationship", func(_ *witnessFixture, r *bolt.Record) { setEvidence(r, "entityType", "RELATIONSHIP") }},
		{"protected label", func(_ *witnessFixture, r *bolt.Record) { setEvidence(r, "labelsOrTypes", []any{witnessLabel}) }},
		{"invalid label", func(_ *witnessFixture, r *bolt.Record) { setEvidence(r, "labelsOrTypes", []any{"private-payload`"}) }},
		{"duplicate properties", func(_ *witnessFixture, r *bolt.Record) { setEvidence(r, "properties", []any{"id", "id"}) }},
		{"wrong provider", func(_ *witnessFixture, r *bolt.Record) { setEvidence(r, "indexProvider", "private-payload") }},
		{"wrong state", func(_ *witnessFixture, r *bolt.Record) { setEvidence(r, "state", "private-payload") }},
		{"wrong id type", func(_ *witnessFixture, r *bolt.Record) { setEvidence(r, "id", "12") }},
		{"negative id", func(_ *witnessFixture, r *bolt.Record) { setEvidence(r, "id", int64(-1)) }},
		{"wrong name", func(_ *witnessFixture, r *bolt.Record) { setEvidence(r, "name", "different") }},
		{"orphan backing", func(_ *witnessFixture, r *bolt.Record) { setEvidence(r, "owningConstraint", "foreign") }},
		{"duplicate index rows", func(f *witnessFixture, r *bolt.Record) { f.indexes["app"] = []*bolt.Record{r, r} }},
		{"nil record", func(f *witnessFixture, _ *bolt.Record) { f.indexes["app"] = []*bolt.Record{nil} }},
		{"truncated record", func(_ *witnessFixture, r *bolt.Record) { r.Values = nil }},
		{"duplicate id field", func(_ *witnessFixture, r *bolt.Record) {
			r.Keys = append(r.Keys, "id")
			r.Values = append(r.Values, int64(77))
		}},
		{"constraint without backing", func(f *witnessFixture, _ *bolt.Record) {
			delete(f.indexes, "app")
			f.constraints["app"] = []*bolt.Record{constraintRecord("app", "Person", []string{"id"})}
		}},
		{"nonunique constraint", func(f *witnessFixture, r *bolt.Record) {
			setEvidence(r, "owningConstraint", "app")
			c := constraintRecord("app", "Person", []string{"id"})
			setEvidence(c, "type", "NODE_KEY")
			f.constraints["app"] = []*bolt.Record{c}
		}},
		{"mismatched backing properties", func(f *witnessFixture, r *bolt.Record) {
			setEvidence(r, "owningConstraint", "app")
			f.constraints["app"] = []*bolt.Record{constraintRecord("app", "Person", []string{"other"})}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWitnessFixture()
			r := indexRecord("app", "Person", []string{"id"}, nil)
			f.indexes["app"] = []*bolt.Record{r}
			tc.change(f, r)
			_, err := inspectStatement(t.Context(), f, Statement{Kind: DropIndex, Name: "app"})
			if !errors.Is(err, migrate.ErrInvalidArgument) || strings.Contains(err.Error(), "private-payload") {
				t.Fatalf("unsafe evidence accepted/leaked: %v", err)
			}
		})
	}
}

func TestWitnessApplicationCompletionRequiresOnlineAndCorrectKind(t *testing.T) {
	f := newWitnessFixture()
	st := witnessStatement(t, "CREATE RANGE INDEX app FOR (n:Person) ON (n.id)")
	f.indexes[st.Name] = []*bolt.Record{indexRecord(st.Name, st.Label, st.Properties, nil)}
	for _, state := range []string{"POPULATING", "FAILED"} {
		setEvidence(f.indexes[st.Name][0], "state", state)
		obj, err := inspectStatement(t.Context(), f, st)
		if err != nil || validateSchemaAfter(st, obj) == nil || validateSchemaBefore(Statement{Kind: DropIndex, Name: st.Name}, obj) == nil {
			t.Fatalf("inactive schema certified=%+v error=%v", obj, err)
		}
	}
	setEvidence(f.indexes[st.Name][0], "state", "ONLINE")
	obj, err := inspectStatement(t.Context(), f, st)
	if err != nil || validateSchemaBefore(Statement{Kind: DropConstraint, Name: st.Name}, obj) == nil || validateSchemaAfter(Statement{Kind: DropIndex, Name: st.Name}, obj) == nil {
		t.Fatalf("wrong kind or unremoved schema accepted=%v", err)
	}
	delete(f.indexes, st.Name)
	obj, err = inspectStatement(t.Context(), f, st)
	if err != nil || validateSchemaAfter(Statement{Kind: DropIndex, Name: st.Name}, obj) != nil {
		t.Fatalf("clean DROP absence rejected=%v", err)
	}
}

func TestMoveWitnessDispatchesOneAtomicSchemaSequence(t *testing.T) {
	for _, command := range []string{
		"CREATE RANGE INDEX app FOR (n:Person) ON (n.id)",
		"CREATE CONSTRAINT app FOR (n:Person) REQUIRE n.id IS UNIQUE",
		"DROP INDEX app", "DROP CONSTRAINT app",
	} {
		t.Run(command, func(t *testing.T) {
			f := newWitnessFixture()
			st := witnessStatement(t, command)
			if st.Kind == DropIndex || st.Kind == DropConstraint {
				var owner any
				if st.Kind == DropConstraint {
					owner = st.Name
					f.constraints[st.Name] = []*bolt.Record{constraintRecord(st.Name, "Person", []string{"id"})}
				}
				f.indexes[st.Name] = []*bolt.Record{indexRecord(st.Name, "Person", []string{"id"}, owner)}
			}
			before, err := inspectStatement(t.Context(), f, st)
			if err != nil {
				t.Fatal(err)
			}
			if err := moveWitness(t.Context(), f, previousWitness, nextWitness, st, schemaFingerprint(before)); err != nil {
				t.Fatal(err)
			}
			want := []string{"DROP INDEX " + quoteIdentifier(witnessPrefix+previousWitness), witnessCreate(nextWitness), st.Cypher}
			if !reflect.DeepEqual(f.executed, want) {
				t.Fatalf("unexpected schema dispatch: %v", f.executed)
			}
		})
	}
}

func TestMoveWitnessFailsClosedWithoutReplay(t *testing.T) {
	st := witnessStatement(t, "DROP INDEX app")
	for _, tc := range []struct {
		name        string
		change      func(*witnessFixture)
		wantWrites  int
		planChanged bool
	}{
		{"missing predecessor", func(f *witnessFixture) { delete(f.indexes, witnessPrefix+previousWitness) }, 0, false},
		{"foreign predecessor", func(f *witnessFixture) {
			setEvidence(f.indexes[witnessPrefix+previousWitness][0], "properties", []any{"wrong"})
		}, 0, false},
		{"existing successor", func(f *witnessFixture) {
			f.indexes[witnessPrefix+nextWitness] = []*bolt.Record{indexRecord(witnessPrefix+nextWitness, witnessLabel, []string{"w_" + nextWitness}, nil)}
		}, 0, false},
		{"replaced before guard", func(f *witnessFixture) { setEvidence(f.indexes["app"][0], "id", int64(42)) }, 0, true},
		{"replaced during guard", func(f *witnessFixture) {
			f.afterExec = func(n int) {
				if n == 2 {
					setEvidence(f.indexes["app"][0], "id", int64(42))
				}
			}
		}, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWitnessFixture()
			f.indexes["app"] = []*bolt.Record{indexRecord("app", "Person", []string{"id"}, nil)}
			before, err := inspectStatement(t.Context(), f, st)
			if err != nil {
				t.Fatal(err)
			}
			tc.change(f)
			err = moveWitness(t.Context(), f, previousWitness, nextWitness, st, schemaFingerprint(before))
			if err == nil || len(f.executed) != tc.wantWrites || tc.planChanged && !errors.Is(err, migrate.ErrPlanChanged) {
				t.Fatalf("unsafe dispatch error=%v writes=%v", err, f.executed)
			}
		})
	}
	for step := 1; step <= 3; step++ {
		f := newWitnessFixture()
		f.indexes["app"] = []*bolt.Record{indexRecord("app", "Person", []string{"id"}, nil)}
		before, err := inspectStatement(t.Context(), f, st)
		if err != nil {
			t.Fatal(err)
		}
		f.failExec, f.execErr = step, context.DeadlineExceeded
		if err := moveWitness(t.Context(), f, previousWitness, nextWitness, st, schemaFingerprint(before)); !errors.Is(err, context.DeadlineExceeded) || len(f.executed) != step {
			t.Fatalf("failed statement replayed: step=%d writes=%v error=%v", step, f.executed, err)
		}
	}
}

func TestWitnessTokenBootstrapAndCancellation(t *testing.T) {
	for _, token := range []string{"", strings.Repeat("A", 32), previousWitness + "`", strings.Repeat("0", 31)} {
		f := newWitnessFixture()
		if err := bootstrapGenesis(t.Context(), f, token, nextWitness); err == nil || f.reads != 0 || len(f.executed) != 0 {
			t.Fatalf("unsafe witness token reached graph: %v", err)
		}
	}
	f := newWitnessFixture()
	if err := bootstrapGenesis(t.Context(), f, previousWitness, nextWitness); err != nil || !reflect.DeepEqual(f.executed, []string{markerCreate(genesisPrefix, "g_", previousWitness), witnessCreate(nextWitness)}) {
		t.Fatalf("bootstrap sequence=%v error=%v", f.executed, err)
	}
	if err := bootstrapGenesis(t.Context(), f, nextWitness, previousWitness); err == nil {
		t.Fatal("bootstrap accepted an existing witness")
	}
	setEvidence(f.indexes[witnessPrefix+previousWitness][0], "state", "POPULATING")
	if exists, err := inspectWitness(t.Context(), f, previousWitness); err != nil || !exists {
		t.Fatalf("committed populating marker lost: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	f = newWitnessFixture()
	if _, err := inspectWitness(ctx, f, previousWitness); !errors.Is(err, context.Canceled) || f.reads != 0 {
		t.Fatalf("witness cancellation lost: %v", err)
	}
	f.readErr = context.DeadlineExceeded
	if _, err := inspectWitness(t.Context(), f, previousWitness); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("evidence error lost: %v", err)
	}
}

func TestWitnessPermanentGenesisBlocksConsumedPredecessorRecreation(t *testing.T) {
	identity := strings.Repeat("a", 32)
	for _, tc := range []struct {
		name    string
		prepare func(*witnessFixture)
	}{
		{"consumed predecessor", func(f *witnessFixture) {
			delete(f.indexes, witnessPrefix+previousWitness)
			f.indexes[genesisName(identity)] = []*bolt.Record{indexRecord(genesisName(identity), witnessLabel, []string{"g_" + identity}, nil)}
		}},
		{"failed genesis", func(f *witnessFixture) {
			r := indexRecord(genesisName(identity), witnessLabel, []string{"g_" + identity}, nil)
			setEvidence(r, "state", "FAILED")
			f.indexes[genesisName(identity)] = []*bolt.Record{r}
		}},
		{"foreign genesis shape", func(f *witnessFixture) {
			f.indexes[genesisName(identity)] = []*bolt.Record{indexRecord(genesisName(identity), witnessLabel, []string{"wrong"}, nil)}
		}},
		{"preexisting initial witness", func(_ *witnessFixture) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWitnessFixture()
			tc.prepare(f)
			if err := bootstrapGenesis(t.Context(), f, identity, previousWitness); err == nil || len(f.executed) != 0 {
				t.Fatalf("bootstrap recreated consumed/foreign marker: writes=%v error=%v", f.executed, err)
			}
		})
	}
	for step := 1; step <= 2; step++ {
		f := newWitnessFixture()
		delete(f.indexes, witnessPrefix+previousWitness)
		f.failExec, f.execErr = step, context.DeadlineExceeded
		err := bootstrapGenesis(t.Context(), f, identity, previousWitness)
		if !errors.Is(err, context.DeadlineExceeded) || len(f.executed) != step {
			t.Fatalf("bootstrap retried or continued after failed strict CREATE: writes=%v error=%v", f.executed, err)
		}
		for _, query := range f.executed {
			if strings.Contains(query, "IF NOT EXISTS") {
				t.Fatal("genesis bootstrap lost its strict collision fence")
			}
		}
	}
}

func TestWitnessFailedMarkerBlocksInspectionAndDispatch(t *testing.T) {
	f := newWitnessFixture()
	setEvidence(f.indexes[witnessPrefix+previousWitness][0], "state", "FAILED")
	if exists, err := inspectWitness(t.Context(), f, previousWitness); exists || !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("FAILED marker certified as usable: exists=%v error=%v", exists, err)
	}
	st := witnessStatement(t, "CREATE RANGE INDEX app FOR (n:Person) ON (n.id)")
	if err := moveWitness(t.Context(), f, previousWitness, nextWitness, st, schemaFingerprint(schemaObject{})); err == nil || len(f.executed) != 0 {
		t.Fatalf("FAILED predecessor dispatched schema: writes=%v error=%v", f.executed, err)
	}
}

func TestWitnessOnlyDispatchesCanonicalKeywordText(t *testing.T) {
	st := witnessStatement(t, "CREATE CONSTRAINT app FOR (n:Person) REQUIRE n.id IS UNIQUE")
	for _, text := range []string{
		"create constraint app for (n:Person) require n.id is unique",
		"// comentário 中文\nCrEaTe /* índice λ */ CoNsTrAiNt app FoR (n:Person) ReQuIrE n.id Is UnIqUe; // τέλος",
	} {
		compiled := witnessStatement(t, text)
		if compiled.Cypher != st.Cypher {
			t.Fatalf("keyword case or Unicode comment changed canonical statement: %s", compiled.Cypher)
		}
		f := newWitnessFixture()
		if err := moveWitness(t.Context(), f, previousWitness, nextWitness, compiled, schemaFingerprint(schemaObject{})); err != nil || len(f.executed) != 3 || f.executed[2] != st.Cypher {
			t.Fatalf("canonical schema dispatch failed: writes=%v error=%v", f.executed, err)
		}
	}
	for _, text := range []string{"CREATE CONſTRAINT app FOR (n:Person) REQUIRE n.id IS UNIQUE", string([]byte{0xff})} {
		if _, err := compileStatement([]byte(text)); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatalf("unsupported executable text accepted: %v", err)
		}
		f := newWitnessFixture()
		st.Cypher = text
		if err := moveWitness(t.Context(), f, previousWitness, nextWitness, st, schemaFingerprint(schemaObject{})); err == nil || len(f.executed) != 0 || f.reads != 0 {
			t.Fatalf("noncanonical statement reached graph: writes=%v error=%v", f.executed, err)
		}
	}
}

func TestCancellationTokenIsDeterministicAndDisjoint(t *testing.T) {
	token := cancellationToken(previousWitness, nextWitness)
	if token != "c847ba59486683d702cb91a6063af1329" || !markerToken.MatchString(token) || witnessToken.MatchString(token) {
		t.Fatalf("invalid cancellation token: %s", token)
	}
	if cancellationToken(previousWitness, nextWitness) != token || cancellationToken(nextWitness, previousWitness) == token || cancellationToken(strings.Repeat("a", 32), nextWitness) == token {
		t.Fatal("cancellation token omitted identity, claim or deterministic domain binding")
	}
	for _, invalid := range []string{"", token, strings.ToUpper(previousWitness), previousWitness + "`"} {
		if cancellationToken(invalid, nextWitness) != "" || cancellationToken(previousWitness, invalid) != "" {
			t.Fatal("invalid identity/claim token accepted")
		}
	}
}

func TestCancelWitnessNeverExecutesApplicationDDL(t *testing.T) {
	for _, command := range []string{
		"CREATE RANGE INDEX app FOR (n:Person) ON (n.id)",
		"CREATE CONSTRAINT app FOR (n:Person) REQUIRE n.id IS UNIQUE",
		"DROP INDEX app", "DROP CONSTRAINT app",
	} {
		t.Run(command, func(t *testing.T) {
			f := newWitnessFixture()
			st := witnessStatement(t, command)
			if st.Kind == DropIndex || st.Kind == DropConstraint {
				var owner any
				if st.Kind == DropConstraint {
					owner = st.Name
					f.constraints[st.Name] = []*bolt.Record{constraintRecord(st.Name, "Person", []string{"id"})}
				}
				f.indexes[st.Name] = []*bolt.Record{indexRecord(st.Name, "Person", []string{"id"}, owner)}
			}
			before, err := inspectStatement(t.Context(), f, st)
			if err != nil {
				t.Fatal(err)
			}
			canceled := cancellationToken(strings.Repeat("a", 32), nextWitness)
			err = cancelWitness(t.Context(), f, previousWitness, nextWitness, canceled, st, schemaFingerprint(before))
			want := []string{"DROP INDEX " + quoteIdentifier(witnessPrefix+previousWitness), witnessCreate(canceled)}
			if err != nil || !reflect.DeepEqual(f.executed, want) {
				t.Fatalf("cancellation issued application DDL or wrong fence: writes=%v error=%v", f.executed, err)
			}
		})
	}
}

func TestCanceledWitnessCanFenceLaterDispatch(t *testing.T) {
	f := newWitnessFixture()
	canceled := cancellationToken(previousWitness, nextWitness)
	delete(f.indexes, witnessPrefix+previousWitness)
	f.indexes[witnessPrefix+canceled] = []*bolt.Record{indexRecord(witnessPrefix+canceled, witnessLabel, []string{"w_" + canceled}, nil)}
	if exists, err := inspectWitness(t.Context(), f, canceled); !exists || err != nil {
		t.Fatalf("canceled marker cannot be inspected: %v", err)
	}
	if _, err := inspectGenesis(t.Context(), f, canceled); err == nil {
		t.Fatal("cancellation marker accepted as control identity")
	}
	st := witnessStatement(t, "CREATE RANGE INDEX app FOR (n:Person) ON (n.id)")
	if err := moveWitness(t.Context(), f, canceled, nextWitness, st, schemaFingerprint(schemaObject{})); err != nil || len(f.executed) != 3 || f.executed[0] != "DROP INDEX "+quoteIdentifier(witnessPrefix+canceled) {
		t.Fatalf("later dispatch cannot consume canceled marker: writes=%v error=%v", f.executed, err)
	}
	f.executed = nil
	secondCancel := cancellationToken(strings.Repeat("a", 32), nextWitness)
	if err := cancelWitness(t.Context(), f, canceled, nextWitness, secondCancel, st, schemaFingerprint(schemaObject{})); err != nil || len(f.executed) != 2 {
		t.Fatalf("later cancellation cannot consume canceled marker: writes=%v error=%v", f.executed, err)
	}
}

func TestCancelWitnessRejectsStaleOrSuccessfulClaims(t *testing.T) {
	st := witnessStatement(t, "DROP INDEX app")
	canceled := cancellationToken(strings.Repeat("a", 32), nextWitness)
	for _, tc := range []struct {
		name       string
		change     func(*witnessFixture)
		wantWrites int
	}{
		{"original already succeeded", func(f *witnessFixture) {
			f.indexes[witnessPrefix+nextWitness] = []*bolt.Record{indexRecord(witnessPrefix+nextWitness, witnessLabel, []string{"w_" + nextWitness}, nil)}
		}, 0},
		{"cancellation already exists", func(f *witnessFixture) {
			f.indexes[witnessPrefix+canceled] = []*bolt.Record{indexRecord(witnessPrefix+canceled, witnessLabel, []string{"w_" + canceled}, nil)}
		}, 0},
		{"predecessor missing", func(f *witnessFixture) { delete(f.indexes, witnessPrefix+previousWitness) }, 0},
		{"changed before lock", func(f *witnessFixture) { setEvidence(f.indexes["app"][0], "id", int64(42)) }, 0},
		{"changed after lock", func(f *witnessFixture) {
			f.afterExec = func(n int) {
				if n == 2 {
					setEvidence(f.indexes["app"][0], "id", int64(42))
				}
			}
		}, 2},
		{"success observed after lock", func(f *witnessFixture) {
			f.afterExec = func(n int) {
				if n == 2 {
					f.indexes[witnessPrefix+nextWitness] = []*bolt.Record{indexRecord(witnessPrefix+nextWitness, witnessLabel, []string{"w_" + nextWitness}, nil)}
				}
			}
		}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWitnessFixture()
			f.indexes["app"] = []*bolt.Record{indexRecord("app", "Person", []string{"id"}, nil)}
			before, err := inspectStatement(t.Context(), f, st)
			if err != nil {
				t.Fatal(err)
			}
			tc.change(f)
			err = cancelWitness(t.Context(), f, previousWitness, nextWitness, canceled, st, schemaFingerprint(before))
			if err == nil || len(f.executed) != tc.wantWrites || slices.Contains(f.executed, st.Cypher) {
				t.Fatalf("unsafe cancellation: writes=%v error=%v", f.executed, err)
			}
		})
	}
	for step := 1; step <= 2; step++ {
		f := newWitnessFixture()
		f.indexes["app"] = []*bolt.Record{indexRecord("app", "Person", []string{"id"}, nil)}
		before, err := inspectStatement(t.Context(), f, st)
		if err != nil {
			t.Fatal(err)
		}
		f.failExec, f.execErr = step, context.DeadlineExceeded
		if err := cancelWitness(t.Context(), f, previousWitness, nextWitness, canceled, st, schemaFingerprint(before)); !errors.Is(err, context.DeadlineExceeded) || len(f.executed) != step {
			t.Fatalf("failed fence retried or app DDL ran: writes=%v error=%v", f.executed, err)
		}
	}
}

func TestCancelWitnessRejectsInvalidTokensBeforeGraphIO(t *testing.T) {
	st := witnessStatement(t, "CREATE RANGE INDEX app FOR (n:Person) ON (n.id)")
	canceled := cancellationToken(previousWitness, nextWitness)
	for _, tokens := range [][3]string{
		{"invalid", nextWitness, canceled}, {previousWitness, canceled, canceled},
		{previousWitness, nextWitness, previousWitness}, {previousWitness, nextWitness, strings.ToUpper(canceled)},
		{nextWitness, nextWitness, canceled},
	} {
		f := newWitnessFixture()
		err := cancelWitness(t.Context(), f, tokens[0], tokens[1], tokens[2], st, schemaFingerprint(schemaObject{}))
		if err == nil || f.reads != 0 || len(f.executed) != 0 {
			t.Fatalf("invalid cancellation tokens reached graph: error=%v", err)
		}
	}
}

// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package neo4j_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/testfixture"
	native "github.com/go-gen-ecosystem/go-migrate/neo4j"
)

type nativeCatalogClient struct {
	client              *http.Client
	url, user, password string
}

type nativeCatalogResponse struct {
	Results []struct {
		Columns []string `json:"columns"`
		Data    []struct {
			Row []json.RawMessage `json:"row"`
		} `json:"data"`
	} `json:"results"`
	Errors []struct {
		Code string `json:"code"`
	} `json:"errors"`
}

func nativeCatalogFixture(t *testing.T) nativeCatalogClient {
	t.Helper()
	configured := os.Getenv("GOMIGRATE_TEST_NEO4J_HTTP")
	if configured == "" {
		t.Skip("owned local Neo4j Community fixture not configured")
	}
	if os.Getenv("GOMIGRATE_TEST_NEO4J_DISPOSABLE") != "1" {
		t.Fatal("explicit disposable Neo4j fixture opt-in required")
	}
	u, err := url.Parse(configured)
	if err != nil || u.Scheme != "http" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" && u.Path != "/" {
		t.Fatal("Neo4j catalog fixture requires an explicit local HTTP endpoint")
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil || !ip.IsLoopback() || u.Port() == "" {
		t.Fatal("Neo4j catalog fixture refuses non-loopback destinations")
	}
	lockContext, lockCancel := context.WithTimeout(t.Context(), 2*time.Minute)
	release, err := testfixture.AcquireNeo4j(lockContext, configured)
	lockCancel()
	if err != nil {
		t.Fatal(err)
	}
	// Register before all clients/schema cleanup so fixture ownership is held
	// until every later cleanup has finished, including failure/cancellation.
	t.Cleanup(func() {
		if err := release(); err != nil {
			t.Error(err)
		}
	})
	address := u.Host
	transport := &http.Transport{DialContext: func(ctx context.Context, network, destination string) (net.Conn, error) {
		if destination != address {
			return nil, errors.New("fixture refuses unexpected destination")
		}
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, destination)
	}}
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	t.Cleanup(client.CloseIdleConnections)
	user := os.Getenv("GOMIGRATE_TEST_NEO4J_USER")
	if user == "" {
		user = "neo4j"
	}
	password := os.Getenv("GOMIGRATE_TEST_NEO4J_PASSWORD")
	if password == "" {
		t.Fatal("local Neo4j fixture password must be explicitly supplied")
	}
	u.Path = "/db/neo4j/tx/commit"
	f := nativeCatalogClient{client: client, url: u.String(), user: user, password: password}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	rows, err := f.query(ctx, "CALL dbms.components() YIELD versions,edition RETURN versions,edition", nil)
	if err != nil || len(rows) != 1 {
		t.Fatal("read native Neo4j fixture identity failed")
	}
	var versions []string
	var edition string
	if json.Unmarshal(rows[0]["versions"], &versions) != nil || json.Unmarshal(rows[0]["edition"], &edition) != nil || len(versions) == 0 || !strings.HasPrefix(versions[0], "5.26.") || edition != "community" {
		t.Fatal("native catalog proof requires a registered Neo4j Community 5.26.x fixture")
	}
	t.Logf("actual native catalog fixture: Neo4j Community %s", versions[0])
	return f
}

func (f nativeCatalogClient) query(ctx context.Context, statement string, parameters map[string]any) ([]map[string]json.RawMessage, error) {
	if parameters == nil {
		parameters = map[string]any{}
	}
	body, err := json.Marshal(map[string]any{"statements": []any{map[string]any{"statement": statement, "parameters": parameters}}})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.url, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("build local fixture request failed")
	}
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(f.user, f.password)
	response, err := f.client.Do(req)
	if err != nil {
		return nil, errors.New("local fixture request failed")
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("local fixture returned HTTP %d", response.StatusCode)
	}
	var result nativeCatalogResponse
	if err := json.NewDecoder(io.LimitReader(response.Body, 2<<20)).Decode(&result); err != nil {
		return nil, errors.New("decode local fixture response failed")
	}
	if len(result.Errors) != 0 {
		return nil, fmt.Errorf("local fixture rejected catalog statement: %s", result.Errors[0].Code)
	}
	if len(result.Results) != 1 {
		return nil, errors.New("local fixture returned an unexpected result count")
	}
	rows := make([]map[string]json.RawMessage, 0, len(result.Results[0].Data))
	for _, data := range result.Results[0].Data {
		if len(data.Row) != len(result.Results[0].Columns) {
			return nil, errors.New("local fixture returned mismatched columns")
		}
		row := make(map[string]json.RawMessage, len(data.Row))
		for i, column := range result.Results[0].Columns {
			row[column] = data.Row[i]
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func nativeCatalogString(t *testing.T, row map[string]json.RawMessage, key string) string {
	t.Helper()
	var value string
	if err := json.Unmarshal(row[key], &value); err != nil {
		t.Fatalf("native metadata %s is not a string", key)
	}
	return value
}

func nativeCatalogStrings(t *testing.T, row map[string]json.RawMessage, key string) []string {
	t.Helper()
	var value []string
	if err := json.Unmarshal(row[key], &value); err != nil {
		t.Fatalf("native metadata %s is not a string array", key)
	}
	return value
}

func nativeCatalogNames(t *testing.T, f nativeCatalogClient, command string) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	rows, err := f.query(ctx, command+" YIELD name RETURN name ORDER BY name", nil)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		names = append(names, nativeCatalogString(t, row, "name"))
	}
	return names
}

// This exercises typed catalog Cypher directly on Community schema metadata.
// It is not a Go migration-runner, approval, locking or durable-history proof.
func TestNativeNeo4jCommunityCatalogSchemaGrammar(t *testing.T) {
	f := nativeCatalogFixture(t)
	t.Log("Native Community catalog grammar/typed metadata smoke only; no Go migration execution, history, approval or lock claims")
	var salt [12]byte
	if _, err := rand.Read(salt[:]); err != nil {
		t.Fatal(err)
	}
	token := hex.EncodeToString(salt[:])
	index, constraint, label := "gmcatalog_range_"+token, "gmcatalog_unique_"+token, "GMCatalogPerson_"+token
	beforeIndexes, beforeConstraints := nativeCatalogNames(t, f, "SHOW INDEXES"), nativeCatalogNames(t, f, "SHOW CONSTRAINTS")
	if slices.Contains(beforeIndexes, index) || slices.Contains(beforeIndexes, constraint) || slices.Contains(beforeConstraints, constraint) {
		t.Fatal("cannot establish fresh owned schema object names")
	}
	t.Logf("project=go-migrate; owner=%s; run=%s; owned range_index=%s unique_constraint=%s label=%s; termination=test cleanup; drop only these preflight-absent named objects", t.Name(), token, index, constraint, label)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		for _, statement := range []string{"DROP CONSTRAINT `" + constraint + "` IF EXISTS", "DROP INDEX `" + index + "` IF EXISTS"} {
			if _, err := f.query(ctx, statement, nil); err != nil {
				t.Errorf("cleanup exclusively owned Neo4j schema object failed: %v", err)
			}
		}
		for _, command := range []string{"SHOW INDEXES", "SHOW CONSTRAINTS"} {
			rows, err := f.query(ctx, command+" YIELD name WHERE name IN $names RETURN name", map[string]any{"names": []string{index, constraint}})
			if err != nil || len(rows) != 0 {
				t.Error("owned Neo4j schema cleanup was not confirmed")
			}
		}
	})
	files := fstest.MapFS{
		"nested/001_person_name.up.cypher":   {Data: []byte(fmt.Sprintf("CREATE RANGE INDEX %s FOR (person:%s) ON (person.lastName,person.firstName)", index, label))},
		"nested/001_person_name.down.cypher": {Data: []byte("DROP INDEX " + index)},
		"002_person_id.up.cypher":            {Data: []byte(fmt.Sprintf("CREATE CONSTRAINT %s FOR (person:%s) REQUIRE person.id IS UNIQUE", constraint, label))},
		"002_person_id.down.cypher":          {Data: []byte("DROP CONSTRAINT " + constraint)},
	}
	catalog, err := native.ParseCatalog(files)
	if err != nil {
		t.Fatal(err)
	}
	metadata := catalog.Migrations()
	if len(metadata) != 2 || metadata[0].Version != "1" || metadata[1].Version != "2" {
		t.Fatal("public native catalog lost ordered versions")
	}
	for i, version := range []string{"1", "2"} {
		statement, err := catalog.Statement(version, migrate.Up)
		if err != nil {
			t.Fatal(err)
		}
		wantKind, wantName, wantProperties := native.CreateRangeIndex, index, []string{"lastName", "firstName"}
		if i == 1 {
			wantKind, wantName, wantProperties = native.CreateUniqueConstraint, constraint, []string{"id"}
		}
		checksum := sha256.Sum256([]byte(statement.Cypher))
		if statement.Kind != wantKind || statement.Name != wantName || statement.Label != label || !slices.Equal(statement.Properties, wantProperties) || metadata[i].Checksum != hex.EncodeToString(checksum[:]) || !metadata[i].Reversible {
			t.Fatal("public native catalog statement lost typed identity, property order or checksum")
		}
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		_, err = f.query(ctx, statement.Cypher, nil)
		cancel()
		if err != nil {
			t.Fatalf("real Community rejected public canonical Cypher: %v", err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		rows, err := f.query(ctx, "SHOW INDEXES YIELD name,state,type,entityType,labelsOrTypes,properties,owningConstraint WHERE name IN $names RETURN name,state,type,entityType,labelsOrTypes,properties,owningConstraint ORDER BY name", map[string]any{"names": []string{index, constraint}})
		if err != nil {
			t.Fatal(err)
		}
		online := len(rows) == 2
		for _, row := range rows {
			name := nativeCatalogString(t, row, "name")
			props := []string{"lastName", "firstName"}
			if name == constraint {
				props = []string{"id"}
			}
			if nativeCatalogString(t, row, "state") != "ONLINE" {
				online = false
				continue
			}
			if nativeCatalogString(t, row, "type") != "RANGE" || nativeCatalogString(t, row, "entityType") != "NODE" || !slices.Equal(nativeCatalogStrings(t, row, "labelsOrTypes"), []string{label}) || !slices.Equal(nativeCatalogStrings(t, row, "properties"), props) {
				t.Fatal("actual Neo4j index metadata differs from public typed catalog")
			}
			if name == constraint && nativeCatalogString(t, row, "owningConstraint") != constraint {
				t.Fatal("unique constraint did not own its expected backing index")
			}
		}
		if online {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("owned native catalog indexes did not reach ONLINE")
		case <-ticker.C:
		}
	}
	rows, err := f.query(ctx, "SHOW CONSTRAINTS YIELD name,type,entityType,labelsOrTypes,properties,ownedIndex WHERE name=$name RETURN name,type,entityType,labelsOrTypes,properties,ownedIndex", map[string]any{"name": constraint})
	if err != nil || len(rows) != 1 {
		t.Fatal("native unique constraint metadata missing")
	}
	row := rows[0]
	if nativeCatalogString(t, row, "type") != "UNIQUENESS" || nativeCatalogString(t, row, "entityType") != "NODE" || !slices.Equal(nativeCatalogStrings(t, row, "labelsOrTypes"), []string{label}) || !slices.Equal(nativeCatalogStrings(t, row, "properties"), []string{"id"}) || nativeCatalogString(t, row, "ownedIndex") != constraint {
		t.Fatal("actual unique constraint metadata differs from public typed catalog")
	}
	for _, version := range []string{"2", "1"} {
		statement, err := catalog.Statement(version, migrate.Down)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.query(ctx, statement.Cypher, nil); err != nil {
			t.Fatalf("real Community rejected canonical Down Cypher: %v", err)
		}
	}
	if !slices.Equal(beforeIndexes, nativeCatalogNames(t, f, "SHOW INDEXES")) || !slices.Equal(beforeConstraints, nativeCatalogNames(t, f, "SHOW CONSTRAINTS")) {
		t.Fatal("canonical Down changed objects outside the two owned schema declarations")
	}
}

// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package neo4j

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	bolt "github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

// Schema identities are captured before approval. Index state participates in
// the fingerprint; an approved drop must still target the same online object.
type schemaObject struct {
	Exists     bool
	ID         int64
	Name       string
	Type       string
	EntityType string
	Label      string
	Properties []string
	Provider   string
	State      string
	OwnedIndex string
	BackingID  int64
}

const (
	witnessPrefix      = "gomigrate_witness_"
	genesisPrefix      = "gomigrate_genesis_"
	witnessLabel       = "GoMigrateControl"
	indexEvidence      = "SHOW INDEXES YIELD id, name, type, entityType, labelsOrTypes, properties, indexProvider, state, owningConstraint WHERE name = $name RETURN id, name, type, entityType, labelsOrTypes, properties, indexProvider, state, owningConstraint LIMIT 2"
	constraintEvidence = "SHOW CONSTRAINTS YIELD id, name, type, entityType, labelsOrTypes, properties, ownedIndex WHERE name = $name RETURN id, name, type, entityType, labelsOrTypes, properties, ownedIndex LIMIT 2"
)

var (
	witnessToken      = regexp.MustCompile(`^[0-9a-f]{32}$`)
	markerToken       = regexp.MustCompile(`^(?:[0-9a-f]{32}|c[0-9a-f]{32})$`)
	cancelMarkerToken = regexp.MustCompile(`^c[0-9a-f]{32}$`)
	objectIdentifier  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	objectFingerprint = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// The permanent genesis marker and the initial rotating marker must commit
// together. A delayed initializer cannot recreate a consumed predecessor: its
// strict genesis CREATE collides even after that rotating marker has gone.
func bootstrapGenesis(ctx context.Context, tx graphTx, identity, witness string) error {
	if err := witnessInputs(ctx, tx, identity); err != nil {
		return err
	}
	if !witnessToken.MatchString(witness) || identity == witness {
		return schemaEvidenceError()
	}
	genesis, err := inspectGenesis(ctx, tx, identity)
	if err != nil {
		return err
	}
	initial, err := inspectWitness(ctx, tx, witness)
	if err != nil {
		return err
	}
	if genesis || initial {
		return schemaEvidenceError()
	}
	if err := tx.exec(ctx, markerCreate(genesisPrefix, "g_", identity), nil); err != nil {
		return err
	}
	return tx.exec(ctx, witnessCreate(witness), nil)
}

// The caller must commit this explicit schema transaction exactly once. Any
// failure must roll it back; no compensating DDL or automatic replay is safe.
func moveWitness(ctx context.Context, tx graphTx, previous, next string, st Statement, expectedFingerprint string) error {
	if err := fenceWitness(ctx, tx, previous, next, "", st, expectedFingerprint); err != nil {
		return err
	}
	return tx.exec(ctx, st.Cypher, nil)
}

// Cancellation consumes the same predecessor as dispatch, without issuing any
// application DDL. The journal binds cancellation to identity and claim token.
func cancelWitness(ctx context.Context, tx graphTx, previous, success, cancellation string, st Statement, expectedFingerprint string) error {
	if !witnessToken.MatchString(success) || !cancelMarkerToken.MatchString(cancellation) {
		return schemaEvidenceError()
	}
	return fenceWitness(ctx, tx, previous, cancellation, success, st, expectedFingerprint)
}

func cancellationToken(identity, claimToken string) string {
	if !witnessToken.MatchString(identity) || !witnessToken.MatchString(claimToken) {
		return ""
	}
	digest := sha256.Sum256([]byte("go-migrate/neo4j/cancellation/v1\x00" + identity + "\x00" + claimToken))
	return "c" + hex.EncodeToString(digest[:16])
}

func fenceWitness(ctx context.Context, tx graphTx, previous, next, forbiddenSuccess string, st Statement, expectedFingerprint string) error {
	if err := markerInputs(ctx, tx, previous); err != nil {
		return err
	}
	validNext := witnessToken.MatchString(next) && forbiddenSuccess == "" || cancelMarkerToken.MatchString(next) && witnessToken.MatchString(forbiddenSuccess)
	if !validNext || previous == next || previous == forbiddenSuccess || !objectFingerprint.MatchString(expectedFingerprint) {
		return schemaEvidenceError()
	}
	compiled, err := compileStatement([]byte(st.Cypher))
	if err != nil || !sameStatement(compiled, st) {
		return schemaEvidenceError()
	}
	oldExists, err := inspectWitness(ctx, tx, previous)
	if err != nil {
		return err
	}
	if !oldExists {
		return schemaEvidenceError()
	}
	nextExists, err := inspectWitness(ctx, tx, next)
	if err != nil {
		return err
	}
	if nextExists {
		return schemaEvidenceError()
	}
	if err := requireSuccessAbsent(ctx, tx, forbiddenSuccess); err != nil {
		return err
	}
	if err := verifyApprovedSchema(ctx, tx, st, expectedFingerprint); err != nil {
		return err
	}
	if err := tx.exec(ctx, "DROP INDEX "+quoteIdentifier(witnessPrefix+previous), nil); err != nil {
		return err
	}
	if err := tx.exec(ctx, witnessCreate(next), nil); err != nil {
		return err
	}
	// Recheck after acquiring the predecessor's schema write lock. Independent
	// DBA schema changes must still be serialized externally with migrations.
	if err := verifyApprovedSchema(ctx, tx, st, expectedFingerprint); err != nil {
		return err
	}
	return requireSuccessAbsent(ctx, tx, forbiddenSuccess)
}

func requireSuccessAbsent(ctx context.Context, tx graphTx, success string) error {
	if success == "" {
		return nil
	}
	exists, err := inspectWitness(ctx, tx, success)
	if err != nil {
		return err
	}
	if exists {
		return schemaEvidenceError()
	}
	return nil
}

func verifyApprovedSchema(ctx context.Context, tx graphTx, st Statement, expected string) error {
	before, err := inspectStatement(ctx, tx, st)
	if err != nil {
		return err
	}
	if schemaFingerprint(before) != expected {
		return fmt.Errorf("Neo4j schema changed after approval: %w", migrate.ErrPlanChanged)
	}
	return validateSchemaBefore(st, before)
}

func witnessInputs(ctx context.Context, tx graphTx, token string) error {
	if ctx == nil || tx == nil || !witnessToken.MatchString(token) {
		return schemaEvidenceError()
	}
	return ctx.Err()
}

func markerInputs(ctx context.Context, tx graphTx, token string) error {
	if ctx == nil || tx == nil || !markerToken.MatchString(token) {
		return schemaEvidenceError()
	}
	return ctx.Err()
}

func witnessCreate(token string) string {
	return markerCreate(witnessPrefix, "w_", token)
}

func inspectWitness(ctx context.Context, tx graphTx, token string) (bool, error) {
	return inspectTokenMarker(ctx, tx, token, witnessPrefix, "w_")
}

func inspectGenesis(ctx context.Context, tx graphTx, identity string) (bool, error) {
	if err := witnessInputs(ctx, tx, identity); err != nil {
		return false, err
	}
	return inspectTokenMarker(ctx, tx, identity, genesisPrefix, "g_")
}

func genesisName(identity string) string { return genesisPrefix + identity }

func markerCreate(prefix, propertyPrefix, token string) string {
	return "CREATE RANGE INDEX " + quoteIdentifier(prefix+token) + " FOR (n:" + quoteIdentifier(witnessLabel) + ") ON (n." + quoteIdentifier(propertyPrefix+token) + ")"
}

func inspectTokenMarker(ctx context.Context, tx graphTx, token, prefix, propertyPrefix string) (bool, error) {
	if err := markerInputs(ctx, tx, token); err != nil {
		return false, err
	}
	obj, err := inspectNamedSchema(ctx, tx, prefix+token, true)
	if err != nil || !obj.Exists {
		return false, err
	}
	if obj.Type != "RANGE" || obj.Label != witnessLabel || !slices.Equal(obj.Properties, []string{propertyPrefix + token}) || obj.OwnedIndex != "" || obj.State == "FAILED" {
		return false, schemaEvidenceError()
	}
	// POPULATING is usable as a schema-only fence: strict DROP still serializes
	// contenders, and a fresh observation proves the committed transition. It
	// does not certify application completion, which separately requires ONLINE.
	// FAILED is never usable and leaves recovery blocked without redispatch.
	return true, nil
}

func inspectStatement(ctx context.Context, tx graphTx, st Statement) (schemaObject, error) {
	if ctx == nil || tx == nil || !objectIdentifier.MatchString(st.Name) || protectedName(st.Name) {
		return schemaObject{}, schemaEvidenceError()
	}
	if err := ctx.Err(); err != nil {
		return schemaObject{}, err
	}
	switch st.Kind {
	case CreateRangeIndex, CreateUniqueConstraint, DropIndex, DropConstraint:
		return inspectNamedSchema(ctx, tx, st.Name, false)
	default:
		return schemaObject{}, schemaEvidenceError()
	}
}

func readNamedSchema(ctx context.Context, tx graphTx, name string) ([]*bolt.Record, []*bolt.Record, error) {
	indexes, err := tx.rows(ctx, indexEvidence, map[string]any{"name": name})
	if err != nil {
		return nil, nil, err
	}
	constraints, err := tx.rows(ctx, constraintEvidence, map[string]any{"name": name})
	if err != nil {
		return nil, nil, err
	}
	return indexes, constraints, nil
}

func inspectNamedSchema(ctx context.Context, tx graphTx, name string, control bool) (schemaObject, error) {
	indexes, constraints, err := readNamedSchema(ctx, tx, name)
	if err != nil {
		return schemaObject{}, err
	}
	return namedSchemaEvidence(indexes, constraints, name, control)
}

func namedSchemaEvidence(indexes, constraints []*bolt.Record, name string, control bool) (schemaObject, error) {
	if len(indexes) > 1 || len(constraints) > 1 {
		return schemaObject{}, schemaEvidenceError()
	}
	if len(indexes) == 0 && len(constraints) == 0 {
		return schemaObject{}, nil
	}
	if len(indexes) != 1 {
		return schemaObject{}, schemaEvidenceError()
	}
	idx, owner, err := readIndex(indexes[0], name, control)
	if err != nil {
		return schemaObject{}, err
	}
	if len(constraints) == 0 {
		if owner != "" {
			return schemaObject{}, schemaEvidenceError()
		}
		return idx, nil
	}
	con, owned, err := readConstraint(constraints[0], name, control)
	if err != nil || owner != name || owned != name || idx.Label != con.Label || !slices.Equal(idx.Properties, con.Properties) {
		return schemaObject{}, schemaEvidenceError()
	}
	con.Provider, con.State, con.BackingID, con.OwnedIndex = idx.Provider, idx.State, idx.ID, owned
	return con, nil
}

func readIndex(row *bolt.Record, name string, control bool) (schemaObject, string, error) {
	obj, err := readSchemaCore(row, name, control)
	if err != nil {
		return schemaObject{}, "", err
	}
	provider, ok := schemaString(row, "indexProvider")
	state, stateOK := schemaString(row, "state")
	owner, ownerOK := schemaOptionalString(row, "owningConstraint")
	if obj.Type != "RANGE" || !ok || provider != "range-1.0" || !stateOK || (state != "ONLINE" && state != "POPULATING" && state != "FAILED") || !ownerOK {
		return schemaObject{}, "", schemaEvidenceError()
	}
	obj.Provider, obj.State = provider, state
	return obj, owner, nil
}

func readConstraint(row *bolt.Record, name string, control bool) (schemaObject, string, error) {
	obj, err := readSchemaCore(row, name, control)
	if err != nil {
		return schemaObject{}, "", err
	}
	owned, ok := schemaOptionalString(row, "ownedIndex")
	if !ok || obj.Type != "UNIQUENESS" {
		return schemaObject{}, "", schemaEvidenceError()
	}
	return obj, owned, nil
}

func readSchemaCore(row *bolt.Record, name string, control bool) (schemaObject, error) {
	if row == nil {
		return schemaObject{}, schemaEvidenceError()
	}
	idValue, idOK := schemaValue(row, "id")
	id, idType := idValue.(int64)
	actualName, nameOK := schemaString(row, "name")
	kind, kindOK := schemaString(row, "type")
	entity, entityOK := schemaString(row, "entityType")
	labels, labelsOK := schemaStrings(row, "labelsOrTypes")
	properties, propertiesOK := schemaStrings(row, "properties")
	if !idOK || !idType || id < 0 || !nameOK || actualName != name || !kindOK || !entityOK || entity != "NODE" || !labelsOK || len(labels) != 1 || !propertiesOK || len(properties) == 0 || len(properties) > 16 {
		return schemaObject{}, schemaEvidenceError()
	}
	if !control && (protectedName(actualName) || protectedName(labels[0])) {
		return schemaObject{}, schemaEvidenceError()
	}
	return schemaObject{Exists: true, ID: id, Name: actualName, Type: kind, EntityType: entity, Label: labels[0], Properties: properties}, nil
}

func schemaString(row *bolt.Record, key string) (string, bool) {
	value, found := schemaValue(row, key)
	text, ok := value.(string)
	return text, found && ok && len(text) > 0 && len(text) <= 128
}

func schemaOptionalString(row *bolt.Record, key string) (string, bool) {
	value, found := schemaValue(row, key)
	if !found {
		return "", false
	}
	if value == nil {
		return "", true
	}
	text, ok := value.(string)
	return text, ok && objectIdentifier.MatchString(text)
}

func schemaStrings(row *bolt.Record, key string) ([]string, bool) {
	value, found := schemaValue(row, key)
	if !found {
		return nil, false
	}
	var out []string
	switch values := value.(type) {
	case []any:
		if len(values) > 16 {
			return nil, false
		}
		for _, v := range values {
			s, ok := v.(string)
			if !ok || !objectIdentifier.MatchString(s) || slices.Contains(out, s) {
				return nil, false
			}
			out = append(out, s)
		}
	case []string:
		if len(values) > 16 {
			return nil, false
		}
		for _, s := range values {
			if !objectIdentifier.MatchString(s) || slices.Contains(out, s) {
				return nil, false
			}
			out = append(out, s)
		}
	default:
		return nil, false
	}
	return out, true
}

func schemaValue(row *bolt.Record, key string) (any, bool) {
	if row == nil || len(row.Keys) != len(row.Values) {
		return nil, false
	}
	var value any
	found := false
	for i, candidate := range row.Keys {
		if candidate != key {
			continue
		}
		if found {
			return nil, false
		}
		value, found = row.Values[i], true
	}
	return value, found
}

func schemaFingerprint(obj schemaObject) string {
	data, _ := json.Marshal(obj) // This closed scalar/slice structure cannot fail.
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func validateSchemaBefore(st Statement, obj schemaObject) error {
	if obj.Exists && !supportedApplicationObject(st.Name, obj) {
		return schemaEvidenceError()
	}
	switch st.Kind {
	case CreateRangeIndex, CreateUniqueConstraint:
		if !obj.Exists {
			return nil
		}
	case DropIndex:
		if obj.Exists && obj.Name == st.Name && obj.Type == "RANGE" && obj.OwnedIndex == "" && obj.State == "ONLINE" {
			return nil
		}
	case DropConstraint:
		if obj.Exists && obj.Name == st.Name && obj.Type == "UNIQUENESS" && obj.OwnedIndex == st.Name && obj.State == "ONLINE" {
			return nil
		}
	}
	return schemaEvidenceError()
}

func validateSchemaAfter(st Statement, obj schemaObject) error {
	if st.Kind == DropIndex || st.Kind == DropConstraint {
		if !obj.Exists {
			return nil
		}
		return schemaEvidenceError()
	}
	if !obj.Exists || !supportedApplicationObject(st.Name, obj) || obj.Label != st.Label || !slices.Equal(obj.Properties, st.Properties) {
		return schemaEvidenceError()
	}
	if st.Kind == CreateRangeIndex && obj.Type == "RANGE" && obj.OwnedIndex == "" || st.Kind == CreateUniqueConstraint && obj.Type == "UNIQUENESS" && obj.OwnedIndex == st.Name {
		return nil
	}
	return schemaEvidenceError()
}

func supportedApplicationObject(name string, obj schemaObject) bool {
	if obj.ID < 0 || obj.Name != name || !objectIdentifier.MatchString(name) || protectedName(name) || obj.EntityType != "NODE" || !objectIdentifier.MatchString(obj.Label) || protectedName(obj.Label) || obj.Provider != "range-1.0" || obj.State != "ONLINE" || len(obj.Properties) == 0 || len(obj.Properties) > 16 {
		return false
	}
	for i, property := range obj.Properties {
		if !objectIdentifier.MatchString(property) || slices.Contains(obj.Properties[:i], property) {
			return false
		}
	}
	return obj.Type == "RANGE" && obj.OwnedIndex == "" || obj.Type == "UNIQUENESS" && obj.OwnedIndex == obj.Name && obj.BackingID >= 0
}

func schemaEvidenceError() error {
	return fmt.Errorf("Neo4j schema evidence is absent, unsupported or inconsistent: %w", migrate.ErrInvalidArgument)
}

// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package firebird

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"slices"
	"strconv"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/fieldhash"
)

// ErrEvidence identifies missing, unsupported or inconsistent physical metadata.
var ErrEvidence = errors.New("the Firebird physical table evidence is unavailable or unsupported")

type targetState struct{ Identity string }

type objectState struct {
	Exists             bool
	Incarnation, Shape string
	name, primary      string
	columns            []Column
	simple             bool
}

func (o objectState) matchesCreate(s Statement) bool {
	return o.Exists && o.simple && s.isCreate && s.definition().Valid(statementProfile) &&
		o.name == s.Table && o.primary == s.PrimaryKey && slices.Equal(o.columns, s.Columns)
}

const targetQuery = `SELECT
 RDB$GET_CONTEXT('SYSTEM','DB_GUID'), RDB$GET_CONTEXT('SYSTEM','DB_FILE_ID'),
 RDB$GET_CONTEXT('SYSTEM','DB_NAME'), RDB$GET_CONTEXT('SYSTEM','ENGINE_VERSION'),
 (SELECT MON$SQL_DIALECT FROM MON$DATABASE),
 (SELECT TRIM(c.RDB$CHARACTER_SET_NAME) FROM MON$ATTACHMENTS a
  JOIN RDB$CHARACTER_SETS c ON c.RDB$CHARACTER_SET_ID=a.MON$CHARACTER_SET_ID
  WHERE a.MON$ATTACHMENT_ID=CURRENT_CONNECTION)
 FROM RDB$DATABASE`

func readTarget(ctx context.Context, tx *sql.Tx) (targetState, error) {
	if ctx == nil || tx == nil {
		return targetState{}, migrate.ErrInvalidArgument
	}
	var guid, fileID, name, engine, charset sql.NullString
	var dialect sql.NullInt64
	if err := tx.QueryRowContext(ctx, targetQuery).Scan(&guid, &fileID, &name, &engine, &dialect, &charset); err != nil {
		return targetState{}, databaseError(ctx, err)
	}
	g := strings.ToLower(guid.String)
	if len(g) == 38 && g[0] == '{' && g[37] == '}' {
		g = g[1:37]
	}
	if !guid.Valid || !evidenceUUID(g) || g == "00000000-0000-0000-0000-000000000000" || !fileID.Valid || len(fileID.String) != 32 || !evidenceHex(fileID.String) || fileID.String == strings.Repeat("0", 32) ||
		!name.Valid || len(name.String) == 0 || len(name.String) > 255 || strings.IndexByte(name.String, 0) >= 0 ||
		!engine.Valid || !evidenceEngine(engine.String) || !dialect.Valid || dialect.Int64 != 3 ||
		!charset.Valid || charset.String != "UTF8" {
		return targetState{}, migrate.ErrApprovalTarget
	}
	// File-local record witnesses are deliberately bound to the physical file,
	// not a DSN or database alias. Patch-version changes do not change identity.
	return targetState{Identity: fieldhash.Sum("firebird/target/v1", g, strings.ToLower(fileID.String), name.String, "5", "3", charset.String)}, nil
}

func evidenceEngine(s string) bool {
	parts := strings.Split(s, ".")
	if len(parts) < 2 || len(parts) > 4 || parts[0] != "5" {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
		for i := range len(part) {
			if part[i] < '0' || part[i] > '9' {
				return false
			}
		}
	}
	return true
}

func evidenceUUID(s string) bool {
	return len(s) == 36 && len(strings.ReplaceAll(s, "-", "")) == 32 && s[8] == '-' && s[13] == '-' && s[18] == '-' && s[23] == '-' &&
		evidenceHex(strings.ReplaceAll(s, "-", ""))
}

func evidenceHex(s string) bool {
	_, err := hex.DecodeString(s)
	return s != "" && err == nil
}

const objectQuery = `SELECT FIRST 2 RDB$DB_KEY, RDB$RECORD_VERSION,
 COALESCE(RDB$SYSTEM_FLAG,0), COALESCE(RDB$RELATION_TYPE,0),
 CASE WHEN RDB$VIEW_BLR IS NULL THEN 0 ELSE 1 END, RDB$EXTERNAL_FILE, TRIM(RDB$OWNER_NAME), COALESCE(RDB$SQL_SECURITY,FALSE)
 FROM RDB$RELATIONS WHERE RDB$RELATION_NAME=?`

// Transient relation/field/index IDs and data-dependent index selectivity are
// excluded. Definitions, ownership, dependencies and executable expressions
// participate; large source/BLR blobs are hashed by the server, never fetched.
var objectQueries = []struct {
	sql   string
	max   int
	width int
}{
	{`SELECT FIRST 257 TRIM(r.RDB$FIELD_NAME), r.RDB$FIELD_POSITION,
 f.RDB$FIELD_TYPE, COALESCE(f.RDB$FIELD_SUB_TYPE,0), COALESCE(f.RDB$FIELD_SCALE,0), f.RDB$FIELD_LENGTH,
 COALESCE(r.RDB$NULL_FLAG,0), TRIM(r.RDB$FIELD_SOURCE), COALESCE(f.RDB$SYSTEM_FLAG,0),
 COALESCE(r.RDB$UPDATE_FLAG,1), r.RDB$IDENTITY_TYPE, TRIM(r.RDB$GENERATOR_NAME),
 COALESCE(r.RDB$COLLATION_ID,0), COALESCE(f.RDB$COLLATION_ID,0), f.RDB$CHARACTER_SET_ID,
 f.RDB$DIMENSIONS, COALESCE(f.RDB$NULL_FLAG,0), f.RDB$FIELD_PRECISION,
 CRYPT_HASH(r.RDB$DEFAULT_VALUE USING SHA256), CRYPT_HASH(r.RDB$DEFAULT_SOURCE USING SHA256),
 CRYPT_HASH(f.RDB$DEFAULT_VALUE USING SHA256), CRYPT_HASH(f.RDB$DEFAULT_SOURCE USING SHA256),
 CRYPT_HASH(f.RDB$COMPUTED_BLR USING SHA256), CRYPT_HASH(f.RDB$COMPUTED_SOURCE USING SHA256),
 CRYPT_HASH(f.RDB$VALIDATION_BLR USING SHA256), CRYPT_HASH(f.RDB$VALIDATION_SOURCE USING SHA256)
 FROM RDB$RELATION_FIELDS r LEFT JOIN RDB$FIELDS f ON f.RDB$FIELD_NAME=r.RDB$FIELD_SOURCE
 WHERE r.RDB$RELATION_NAME=? ORDER BY r.RDB$FIELD_POSITION, r.RDB$FIELD_NAME`, 256, 26},
	{`SELECT FIRST 1025 TRIM(c.RDB$CONSTRAINT_TYPE), TRIM(c.RDB$CONSTRAINT_NAME), TRIM(c.RDB$INDEX_NAME),
 TRIM(c.RDB$DEFERRABLE), TRIM(c.RDB$INITIALLY_DEFERRED),
 TRIM(s.RDB$FIELD_NAME), s.RDB$FIELD_POSITION, TRIM(k.RDB$TRIGGER_NAME)
 FROM RDB$RELATION_CONSTRAINTS c
 LEFT JOIN RDB$INDEX_SEGMENTS s ON s.RDB$INDEX_NAME=c.RDB$INDEX_NAME
 LEFT JOIN RDB$CHECK_CONSTRAINTS k ON k.RDB$CONSTRAINT_NAME=c.RDB$CONSTRAINT_NAME
 WHERE c.RDB$RELATION_NAME=? ORDER BY c.RDB$CONSTRAINT_NAME,s.RDB$FIELD_POSITION,k.RDB$TRIGGER_NAME`, 1024, 8},
	{`SELECT FIRST 1025 TRIM(RDB$INDEX_NAME), COALESCE(RDB$UNIQUE_FLAG,0),
 COALESCE(RDB$INDEX_INACTIVE,0), COALESCE(RDB$INDEX_TYPE,0), TRIM(RDB$FOREIGN_KEY), RDB$SEGMENT_COUNT,
 COALESCE(RDB$SYSTEM_FLAG,0), CRYPT_HASH(RDB$EXPRESSION_BLR USING SHA256),
 CRYPT_HASH(RDB$EXPRESSION_SOURCE USING SHA256), CRYPT_HASH(RDB$CONDITION_BLR USING SHA256),
 CRYPT_HASH(RDB$CONDITION_SOURCE USING SHA256)
 FROM RDB$INDICES WHERE RDB$RELATION_NAME=? ORDER BY RDB$INDEX_NAME`, 1024, 11},
	{`SELECT FIRST 1025 TRIM(RDB$TRIGGER_NAME), RDB$TRIGGER_TYPE, RDB$TRIGGER_SEQUENCE,
 COALESCE(RDB$TRIGGER_INACTIVE,0), COALESCE(RDB$SYSTEM_FLAG,0), RDB$VALID_BLR,
 CRYPT_HASH(RDB$TRIGGER_BLR USING SHA256), CRYPT_HASH(RDB$TRIGGER_SOURCE USING SHA256),
 TRIM(RDB$ENGINE_NAME), RDB$ENTRYPOINT, COALESCE(RDB$SQL_SECURITY,FALSE)
 FROM RDB$TRIGGERS WHERE RDB$RELATION_NAME=? ORDER BY RDB$TRIGGER_NAME`, 1024, 11},
	{`SELECT FIRST 1025 TRIM(RDB$DEPENDENT_NAME), RDB$DEPENDENT_TYPE, TRIM(RDB$FIELD_NAME), TRIM(RDB$PACKAGE_NAME)
 FROM RDB$DEPENDENCIES WHERE RDB$DEPENDED_ON_NAME=? AND RDB$DEPENDED_ON_TYPE=0
 ORDER BY RDB$DEPENDENT_NAME,RDB$DEPENDENT_TYPE,RDB$FIELD_NAME,RDB$PACKAGE_NAME`, 1024, 4},
	{`SELECT FIRST 1025 TRIM(f.RDB$CONSTRAINT_NAME), TRIM(f.RDB$MATCH_OPTION), TRIM(f.RDB$UPDATE_RULE),
 TRIM(f.RDB$DELETE_RULE), TRIM(c.RDB$RELATION_NAME)
 FROM RDB$REF_CONSTRAINTS f JOIN RDB$RELATION_CONSTRAINTS p ON p.RDB$CONSTRAINT_NAME=f.RDB$CONST_NAME_UQ
 JOIN RDB$RELATION_CONSTRAINTS c ON c.RDB$CONSTRAINT_NAME=f.RDB$CONSTRAINT_NAME
 WHERE p.RDB$RELATION_NAME=? ORDER BY f.RDB$CONSTRAINT_NAME`, 1024, 5},
}

func readObject(ctx context.Context, tx *sql.Tx, name string) (objectState, error) {
	if ctx == nil || tx == nil || !statementIdentifier(name) {
		return objectState{}, migrate.ErrInvalidArgument
	}
	header, err := evidenceRows(ctx, tx, objectQuery, name, 1, 8)
	if err != nil || len(header) == 0 {
		return objectState{}, err
	}
	r := header[0]
	key, keyOK := r[0].([]byte)
	version, versionOK := r[1].(int64)
	if !keyOK || len(key) != 8 || slices.Equal(key, make([]byte, 8)) || !versionOK || version <= 0 ||
		r[2] != int64(0) || r[3] != int64(0) || r[4] != int64(0) || r[5] != nil {
		return objectState{}, ErrEvidence
	}
	out := objectState{Exists: true, name: name, Incarnation: fieldhash.Sum("firebird/incarnation/v1", strconv.FormatInt(version, 10), string(key))}
	parts := []string{"firebird/shape/v1", name}
	var metadata [6][][]any
	for i, query := range objectQueries {
		metadata[i], err = evidenceRows(ctx, tx, query.sql, name, query.max, query.width)
		if err != nil {
			return objectState{}, err
		}
	}
	// Ownership and SQL SECURITY are material; physical row witnesses are not shape.
	parts, err = evidenceFrames(parts, r[6:])
	if err != nil {
		return objectState{}, err
	}
	for i, rows := range metadata {
		parts = append(parts, strconv.Itoa(i), strconv.Itoa(len(rows)))
		for _, row := range rows {
			fields, err := evidenceFrames(nil, row)
			if err != nil {
				return objectState{}, err
			}
			parts = append(parts, fieldhash.Sum(fields...))
		}
	}
	if len(metadata[0]) == 0 {
		return objectState{}, ErrEvidence
	}
	out.Shape = fieldhash.Sum(parts...)
	out.simple = out.normalize(metadata)
	return out, nil
}

func evidenceRows(ctx context.Context, tx *sql.Tx, query, name string, max, width int) ([][]any, error) {
	rows, err := tx.QueryContext(ctx, query, name)
	if err != nil {
		return nil, databaseError(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	if err != nil {
		return nil, databaseError(ctx, err)
	}
	if len(columns) != width {
		return nil, ErrEvidence
	}
	var result [][]any
	pointers := make([]any, len(columns))
	for rows.Next() {
		if len(result) == max {
			return nil, ErrEvidence
		}
		values := make([]any, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			return nil, databaseError(ctx, err)
		}
		result = append(result, values)
	}
	if err := rows.Err(); err != nil {
		return nil, databaseError(ctx, err)
	}
	if err := rows.Close(); err != nil {
		return nil, databaseError(ctx, err)
	}
	return result, nil
}

func evidenceFrames(fields []string, row []any) ([]string, error) {
	for _, value := range row {
		switch v := value.(type) {
		case nil:
			fields = append(fields, "null")
		case int64:
			fields = append(fields, "integer", strconv.FormatInt(v, 10))
		case bool:
			fields = append(fields, "boolean", strconv.FormatBool(v))
		case string:
			if len(v) > 1024 {
				return nil, ErrEvidence
			}
			fields = append(fields, "text", v)
		case []byte:
			if len(v) > 1024 {
				return nil, ErrEvidence
			}
			fields = append(fields, "bytes", string(v))
		default:
			return nil, ErrEvidence
		}
	}
	return fields, nil
}

func (o *objectState) normalize(m [6][][]any) bool {
	for i, r := range m[0] {
		name, ok := r[0].(string)
		if !ok || !statementIdentifier(name) || r[1] != int64(i) || r[3] != int64(0) || r[4] != int64(0) ||
			r[8] != int64(0) || !evidenceGeneratedDomain(r[7]) || r[9] != int64(1) || r[10] != nil || r[11] != nil ||
			r[12] != int64(0) || r[13] != int64(0) || r[14] != nil || r[15] != nil || r[16] != int64(0) {
			return false
		}
		for _, value := range r[18:] {
			if value != nil {
				return false
			}
		}
		typ, length := evidenceType(r[2])
		if typ == "" || r[5] != length || r[6] != int64(0) && r[6] != int64(1) {
			return false
		}
		o.columns = append(o.columns, Column{Name: name, Type: typ, NotNull: r[6] == int64(1) || r[16] == int64(1)})
	}
	index := ""
	nonnull := make(map[string]bool, len(o.columns))
	for _, r := range m[1] {
		if r[3] != "NO" || r[4] != "NO" {
			return false
		}
		switch r[0] {
		case "PRIMARY KEY":
			if o.primary != "" || r[6] != int64(0) {
				return false
			}
			o.primary, _ = r[5].(string)
			index, _ = r[2].(string)
		case "NOT NULL":
			name, ok := r[7].(string)
			if !ok || nonnull[name] {
				return false
			}
			nonnull[name] = true
		default:
			return false
		}
	}
	for _, column := range o.columns {
		if nonnull[column.Name] != column.NotNull {
			return false
		}
		delete(nonnull, column.Name)
	}
	if len(nonnull) != 0 {
		return false
	}
	if o.primary == "" || index == "" || len(m[2]) != 1 || len(m[3])+len(m[4])+len(m[5]) != 0 {
		return false
	}
	r := m[2][0]
	return r[0] == index && r[1] == int64(1) && r[2] == int64(0) && r[3] == int64(0) && r[4] == nil &&
		r[5] == int64(1) && r[6] == int64(0) && r[7] == nil && r[8] == nil && r[9] == nil && r[10] == nil
}

// Stock Firebird 5 creates scalar field domains as RDB$<digits> with flag 0.
// Flag 0 alone also describes user domains and is not sufficient evidence.
func evidenceGeneratedDomain(value any) bool {
	name, ok := value.(string)
	if !ok || !strings.HasPrefix(name, "RDB$") || len(name) <= 4 || len(name) > 63 {
		return false
	}
	for i := 4; i < len(name); i++ {
		if name[i] < '0' || name[i] > '9' {
			return false
		}
	}
	return true
}

func evidenceType(value any) (string, int64) {
	switch value {
	case int64(7):
		return "SMALLINT", 2
	case int64(8):
		return "INTEGER", 4
	case int64(16):
		return "BIGINT", 8
	case int64(23):
		return "BOOLEAN", 1
	case int64(12):
		return "DATE", 4
	case int64(13):
		return "TIME", 4
	case int64(35):
		return "TIMESTAMP", 8
	default:
		return "", 0
	}
}

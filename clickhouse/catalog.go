// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package clickhouse

import (
	"fmt"
	"io/fs"
	"regexp"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/script"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
)

type migrationFile struct {
	version, checksum, up, down, description, source string
}

var chLexical = script.Lexical{Backticks: true, HashComments: true, BackslashEscapes: true}

// The initial execution profile admits table metadata with synchronous,
// observable effects. Keep literals, expressions, SQL-level SETTINGS and
// other engines out of this grammar until their recovery semantics are tested.
const identifier = "(?:[A-Za-z_][A-Za-z0-9_]{0,127}|`[A-Za-z_][A-Za-z0-9_]{0,127}`)"
const tableTarget = "(?:(" + identifier + ")\\s*\\.\\s*)?(" + identifier + ")"
const optionalClusterTable = tableTarget + "(?:\\s+ON\\s+CLUSTER\\s+(" + identifier + "))?"
const scalarType = "(?:U?Int(?:8|16|32|64|128|256)|Float(?:32|64)|String|UUID|Bool|Date(?:32)?|DateTime|IPv[46])"
const columnType = "(?:" + scalarType + "|Nullable\\(\\s*" + scalarType + "\\s*\\)|LowCardinality\\(\\s*String\\s*\\)|DateTime64\\(\\s*[0-9]\\s*\\))"
const column = identifier + "\\s+" + columnType
const orderKey = "(?:" + identifier + "|tuple\\(\\s*\\)|\\(\\s*" + identifier + "(?:\\s*,\\s*" + identifier + ")*\\s*\\))"
const createDefinition = "(\\(\\s*" + column + "(?:\\s*,\\s*" + column + ")*\\s*\\)\\s+ENGINE\\s*=\\s*MergeTree(?:\\s*\\(\\s*\\))?\\s+ORDER\\s+BY\\s+" + orderKey + ")"

var (
	createTable = regexp.MustCompile("(?is)^CREATE\\s+TABLE\\s+" + optionalClusterTable + "\\s*" + createDefinition + "$")
	dropTable   = regexp.MustCompile("(?is)^DROP\\s+TABLE\\s+" + optionalClusterTable + "(\\s+SYNC)?$")
)

func loadCatalog(fsys fs.FS, database, cluster string) ([]migrationFile, error) {
	return loadCatalogTarget(fsys, database, cluster, false)
}

// ValidateCatalog checks the same restricted distributed table DDL grammar as
// NewRunner without opening a database. Database and cluster selectors may be
// empty; explicit declarations then establish a consistent catalog scope.
// Configured selectors must match every declaration. Unqualified tables remain
// valid when no database was selected; execution still requires that selection.
func ValidateCatalog(fsys fs.FS, database, cluster string) error {
	_, err := loadCatalogTarget(fsys, database, cluster, true)
	return err
}

// ValidateCloudCatalog checks a restricted native ClickHouse Cloud DDL catalog
// without opening a connection. Statements omit ON CLUSTER and CREATE explicitly
// uses MergeTree. An optional database selector must agree with every explicit
// qualifier; otherwise qualified declarations establish one consistent scope.
// Unqualified tables are accepted offline. This does not certify Cloud execution,
// Shared Catalog propagation, SharedMergeTree behavior or migration coordination.
func ValidateCloudCatalog(fsys fs.FS, database string) error {
	_, err := loadCloudCatalog(fsys, database)
	return err
}

func loadCloudCatalog(fsys fs.FS, database string) ([]migrationFile, error) {
	return loadCatalogScope(fsys, ddlScope{database: database, infer: true, cloud: true})
}

type ddlScope struct {
	database, cluster string
	infer             bool
	cloud             bool
}

func loadCatalogTarget(fsys fs.FS, database, cluster string, infer bool) ([]migrationFile, error) {
	return loadCatalogScope(fsys, ddlScope{database: database, cluster: cluster, infer: infer})
}

func loadCatalogScope(fsys fs.FS, target ddlScope) ([]migrationFile, error) {
	if fsys == nil || (!target.infer && (target.database == "" || (!target.cloud && target.cluster == ""))) ||
		(target.database != "" && (!clusterName.MatchString(target.database) || strings.EqualFold(target.database, "system") || strings.EqualFold(target.database, "information_schema"))) ||
		(target.cluster != "" && !clusterName.MatchString(target.cluster)) {
		return nil, migrate.ErrInvalidArgument
	}
	set, err := source.LoadAll(fsys, chLexical)
	if err != nil {
		return nil, err
	}
	if len(set.Callbacks) != 0 {
		return nil, fmt.Errorf("ClickHouse execution does not support callbacks: %w", migrate.ErrInvalidArgument)
	}
	files := make([]migrationFile, 0, len(set.Files))
	for _, f := range set.Files {
		if f.Repeatable || len(f.Version) > 128 || f.Script.NoTx || !f.Script.Meta.Empty() {
			return nil, fmt.Errorf("ClickHouse version %s requires a versioned migration without directives: %w", f.Version, migrate.ErrInvalidArgument)
		}
		up, err := target.compile(f.Script.Up)
		if err != nil {
			return nil, fmt.Errorf("ClickHouse version %s up: %w", f.Version, err)
		}
		var down string
		if !f.Script.Down.Empty(chLexical) {
			down, err = target.compile(f.Script.Down)
			if err != nil {
				return nil, fmt.Errorf("ClickHouse version %s down: %w", f.Version, err)
			}
		}
		files = append(files, migrationFile{version: f.Version, checksum: f.Checksum, up: up, down: down, description: f.Description, source: f.Name})
	}
	return files, nil
}

func (target *ddlScope) compile(section script.Section) (string, error) {
	profile := "distributed"
	if target.cloud {
		profile = "Cloud"
	}
	statements := section.Statements(chLexical)
	if len(statements) != 1 {
		return "", fmt.Errorf("expected one %s table DDL statement: %w", profile, migrate.ErrInvalidArgument)
	}
	sql := strings.TrimSpace(script.Code(statements[0], chLexical))
	verb, m := "CREATE", createTable.FindStringSubmatch(sql)
	if m == nil {
		verb, m = "DROP", dropTable.FindStringSubmatch(sql)
	}
	if m == nil {
		return "", fmt.Errorf("unsupported %s table definition: %w", profile, migrate.ErrInvalidArgument)
	}
	qualifier, table, destination := strings.Trim(m[1], "`"), strings.Trim(m[2], "`"), strings.Trim(m[3], "`")
	if target.cloud == (destination != "") {
		return "", fmt.Errorf("ON CLUSTER does not match the %s DDL profile: %w", profile, migrate.ErrInvalidArgument)
	}
	if target.infer {
		if target.database == "" {
			target.database = qualifier
		}
		if target.cluster == "" {
			target.cluster = destination
		}
	}
	if (qualifier != "" && qualifier != target.database) || destination != target.cluster || strings.EqualFold(table, "gomigrate_history") ||
		strings.EqualFold(qualifier, "system") || strings.EqualFold(qualifier, "information_schema") {
		return "", fmt.Errorf("ClickHouse DDL targets another database, cluster or the control table: %w", migrate.ErrInvalidArgument)
	}
	// Qualify the database at dispatch: workers may have different defaults.
	qualified := "`" + table + "`"
	if target.database != "" {
		qualified = "`" + target.database + "`." + qualified
	}
	query := fmt.Sprintf("%s TABLE %s", verb, qualified)
	if destination != "" {
		query += fmt.Sprintf(" ON CLUSTER `%s`", destination)
	}
	if tail := strings.TrimSpace(m[4]); tail != "" {
		query += " " + tail
	}
	return query, nil
}

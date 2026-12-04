<!--
@author Admilson B. F. Cossa
-->
<p align="center">
  <img src="assets/go-migrate-logo.svg" alt="go-migrate's folded turquoise swift" width="140" height="140">
</p>

# go-migrate

Run database migrations from a standalone CLI, embed the runner in a Go application,
or give an MCP client a one-use grant for a reviewed plan. Choose a database below
to see which migrations it accepts and a working example.

[![Latest release](https://img.shields.io/github/v/release/Go-Gen-Ecosystem/go-migrate?label=release)](https://github.com/Go-Gen-Ecosystem/go-migrate/releases/latest)
[![Integration statement coverage](https://img.shields.io/badge/dynamic/json?url=https%3A%2F%2Fapi.github.com%2Frepos%2FGo-Gen-Ecosystem%2Fgo-migrate%2Fcommits%2Fmain%2Fcheck-runs%3Fcheck_name%3Dstatement-coverage&query=%24.check_runs%5B0%5D.output.title&label=coverage)](https://github.com/Go-Gen-Ecosystem/go-migrate/actions/workflows/ci.yml?query=branch%3Amain)
[![Go Reference](https://pkg.go.dev/badge/github.com/go-gen-ecosystem/go-migrate.svg)](https://pkg.go.dev/github.com/go-gen-ecosystem/go-migrate)

```bash
go install github.com/go-gen-ecosystem/go-migrate/cmd/gomigrate@latest
```

## Database support in v1.2.0

Select a driver with `--driver`. Each example directory is a separate migration catalog.
PostgreSQL, MySQL/MariaDB, SQLite (including SQLCipher), SQL Server, Oracle and
Db2 share the [SQL migration format](#sql-migrations), including repeatables,
callbacks and versioned Up/Down scripts. The other adapters define which
statements each migration can contain.

| Database | CLI driver | What you can migrate | Example catalog | v1.2.0 verification |
| --- | --- | --- | --- | --- |
| [PostgreSQL](#postgresql-driver-compatibility) | `postgres`, `postgresql`, `pgx` | SQL scripts using pgx v5 in the CLI. Go callers can also supply a pgx v4 pool. | [SQL](examples/migrations) | Native CI and disposable failover |
| MySQL / MariaDB | `mysql`, `mariadb` | SQL scripts. DDL can commit implicitly. | [SQL](examples/migrations) | MySQL 8.4 CI |
| [SQLite](#sqlite-driver-selection) | `sqlite`, `sqlite3` | SQL scripts with the pure-Go driver. The optional `sqlite3-cgo` driver requires a CGO build. | [SQL](examples/migrations) | Native CI |
| [SQL Server](#sql-server) | `sqlserver`, `mssql` | T-SQL batches with `GO` separators. | [T-SQL](examples/sqlserver) | SQL Server 2022 CI |
| [Oracle Database](#oracle-database) | `oracle`, `oracledb` | SQL and PL/SQL with explicit statement blocks. | [Oracle SQL](examples/oracle) | Oracle 26ai Free CI |
| [IBM Db2 LUW](#ibm-db2-luw) | `db2`, `db2luw` | SQL and SQL PL with explicit statement blocks. | [Db2 SQL](examples/db2) | Db2 Community Edition CI |
| [MongoDB](#mongodb-replica-set-migrations) | `mongodb` | Ordered JSON command arrays in a replica-set transaction. | [JSON](examples/mongodb) | Replica-set CI |
| [ClickHouse with Keeper](#run-a-versioned-table-migration-with-keeper) | `clickhouse` | One MergeTree table CREATE or DROP with `ON CLUSTER` per step. | [Distributed DDL](examples/clickhouse) | Self-managed cluster CI |
| [ClickHouse Cloud](#clickhouse-cloud) | `clickhouse-cloud` | Experimental Shared database runner. One table CREATE per plan. Automatic rollback is unavailable. | [Cloud DDL](examples/clickhouse-cloud) | Managed test pending |
| [Neo4j](#neo4j-schema-catalogs) | `neo4j` | Named node range indexes and node property uniqueness constraints. | [Cypher](examples/neo4j) | Disposable CI |
| [Apache Cassandra](#apache-cassandra-cql-catalogs) | `cassandra` | CQL table CREATE and DROP in a single-datacenter keyspace. | [CQL](examples/cql) | Disposable CI |
| [ScyllaDB](#scylladb-62-vnode-table-migrations) | `scylladb` | CQL table CREATE and DROP in a vnode keyspace. | [CQL](examples/cql) | Vnode CI |
| [CockroachDB](#cockroachdb-table-catalogs) | `cockroachdb` | Versioned tables with a single-column primary key and explicit scalar types. | [CockroachDB SQL](examples/cockroachdb) | Disposable CI |
| [YugabyteDB YSQL](#yugabytedb-ysql-table-catalogs) | `yugabytedb` | Versioned tables with a single-column primary key and default key distribution. | [Table DDL](examples/table) | Disposable CI |
| [CrateDB](#cratedb-table-catalogs) | `cratedb` | Single-node table migrations with a single-column primary key. | [Table DDL](examples/table) | Single-node CI |
| [Firebird](#firebird) | `firebird` | One table change per transaction on Firebird 5, SQL dialect 3, UTF8. | [Table DDL](examples/table) | Firebird 5 CI |
| [rqlite](#rqlite-table-migrations) | `rqlite` | Tables with an integer or text primary key. Automatic rollback requires marked ownership at installation. | [Table DDL](examples/table) | Disposable CI |
| [QL](#ql-file-databases) | `ql` | Local format 1 files. A table change and its history receipt commit together. | [QL](examples/ql) | Format 1 CI |
| [SQLCipher](#encrypted-sqlite-files-with-sqlcipher) | `sqlcipher` | SQLite migrations on encrypted files. Execution requires a custom CGO build linked to SQLCipher. | [SQL](examples/migrations) | SQLCipher build CI |
| [Amazon Redshift](#amazon-redshift) | `redshift` | Offline SQL risk lint and an experimental runner for paired scalar table CREATE and DROP. | [Redshift SQL](examples/redshift) | Managed test pending |
| [Google Cloud Spanner](#google-cloud-spanner-table-catalogs-and-ddl-operations) | `spanner` | One GoogleSQL table per plan. The ownership mode selected at installation determines rollback eligibility. | [GoogleSQL](examples/spanner) | Emulator passed, managed test pending |

The release commit passed six native database jobs and thirteen disposable adapter jobs.
The PostgreSQL failover job exercised lost and unsent commits on its own primary and
replica. [Native CI](https://github.com/Go-Gen-Ecosystem/go-migrate/actions/runs/47165618934) · [Adapter CI](https://github.com/Go-Gen-Ecosystem/go-migrate/actions/runs/47165618462) · [Failover CI](https://github.com/Go-Gen-Ecosystem/go-migrate/actions/runs/47165558068)

From the repository root, try an example with the standalone CLI. These commands read
local files and work without database credentials. To review and apply a migration
to a disposable SQLite file, follow the [example walkthrough](examples/README.md).

```sh
gomigrate --driver sqlite --dir examples/migrations lint
gomigrate --driver mongodb --dir examples/mongodb lint
gomigrate --driver cassandra --dir examples/cql lint
```

## Migration sources

The general SQL runner loads one source per catalog. Native profiles such as
MongoDB and Cassandra use a local `--dir` for CLI execution. In Go, their
catalog APIs accept an `fs.FS`.

| Source | CLI | Go API |
| --- | --- | --- |
| Local directory | `--dir` | `WithFS(os.DirFS(dir))` |
| [Go filesystem, including embedded SQL](#library) | Go library only | `WithFS` with `fs.FS` or `embed.FS` |
| [HTTPS files with a trusted SHA-256 manifest](#load-sql-from-a-remote-release) | Go library only | `WithRemoteSource` |
| [GitHub.com / GitHub Enterprise Server](#load-a-directory-from-github) | `--github-source` / `--github-enterprise-source` | `WithGitHubSource` |
| [GitLab.com / self-managed GitLab](#load-a-directory-from-gitlab) | `--gitlab-source` | `WithGitLabSource` |
| [Bitbucket Cloud](#load-a-directory-from-bitbucket-cloud) | `--bitbucket-source` | `WithBitbucketSource` |
| [Bitbucket Data Center](#load-a-directory-from-bitbucket-data-center) | `--bitbucket-dc-source` | `WithBitbucketDataCenterSource` |
| [Amazon S3](#load-a-release-from-amazon-s3) | `--s3-source` | `WithS3Source` |
| [Google Cloud Storage](#load-a-release-from-google-cloud-storage) | `--gcs-source` | `WithGCSSource` |
| [Go-Bindata](#load-sql-embedded-by-go-bindata) / [pkger](#load-sql-embedded-by-pkger) | Go library only | `WithGoBindata` / `WithPkger` |

Git sources take a full commit SHA. S3 pins the manifest digest. GCS also pins
object generations. To include Go functions in the SQL version sequence, register
them in your application with `WithGoMigrations`.

## Why go-migrate

This historical comparison uses three pinned releases. For the current release's
source options, see [Migration sources](#migration-sources). A dash means we found
no built-in equivalent in the version shown.

| Capability | go-migrate v1.0.1 | golang-migrate v4.20.1 | goose v3.30.1 |
|---|---|---|---|
| Versioned SQL migrations | Yes | Yes | Yes |
| SQL and registered Go functions in one version sequence | Library or custom binary | — | Library or custom binary |
| Apply missing versions out of order | Opt-in | — | Opt-in |
| Substitution inside SQL | Configured placeholders | — | Opt-in `ENVSUB` |
| Read migrations directly from Amazon S3 in the stock CLI | — | Yes | — |
| SQLite without CGO on Linux amd64 | Stock build | Custom build with the `sqlite` driver | Stock build |
| Detect edits to applied versioned Up SQL by checksum | Yes | — | — |
| Repeat SQL when its checksum changes | Yes | — | Unversioned mode reruns files without a checksum check |
| Migration selection | Contexts, labels, preconditions and rollback tags | Target version or step count | Provider can exclude versions or filenames |
| Named SQL callbacks around an Up run | Yes | — | — |
| Require a reviewed SQL plan bound to the database and schema | `--expect-plan` | — | — |
| Offline SQL risk linting | Rules vary by dialect | — | `validate` checks migration structure |
| Cross-process locking | Engine-specific, including a file lock for disk-backed SQLite | Native locks on PostgreSQL, MySQL and SQL Server. SQLite guard is per driver instance | Opt-in provider locks, including PostgreSQL and MySQL |
| Automation | CLI JSON results, error codes and bundled MCP server | Typed library errors and logger interface | Typed provider results, partial errors and structured logging |

For transactional SQL migrations on PostgreSQL, SQLite and SQL Server, go-migrate and goose can commit the change and its history row in the same transaction. golang-migrate records a dirty version, executes the migration, then marks the version clean separately. Its `force V` command lets an operator set the version and clear dirty state after checking the database. [go-migrate execution](https://github.com/Go-Gen-Ecosystem/go-migrate/blob/v1.0.1/apply.go) · [golang-migrate execution and recovery](https://github.com/golang-migrate/migrate/blob/v4.20.1/migrate.go) · [goose transactional SQL](https://github.com/pressly/goose/blob/v3.30.1/migration_sql.go)

Packaging and feature comparisons use the tagged source and build configuration. [golang-migrate release drivers](https://github.com/golang-migrate/migrate/blob/v4.20.1/Makefile) · [goose SQL annotations](https://github.com/pressly/goose/blob/v3.30.1/README.md) · [goose SQLite driver](https://github.com/pressly/goose/blob/v3.30.1/cmd/goose/driver_sqlite3.go) · [goose release build](https://github.com/pressly/goose/blob/v3.30.1/.goreleaser.yaml)

### SQLite allocations per 100 migrations

Each operation constructs a library runner and applies 100 migrations to a fresh SQLite database. Each migration creates a table and inserts one row. All three use the same SQL bodies and pure-Go driver (`modernc.org/sqlite v1.62.0`), with WAL and `synchronous=OFF`. The table shows medians of six samples per configuration on Linux/amd64, Go 1.26.11, Intel Core Ultra 9 285HX. B/op is cumulative Go heap allocation per batch. [Benchmark source](https://github.com/Go-Gen-Ecosystem/go-migrate/blob/v1.0.1/benchmarks/compare/compare_test.go)

| Library configuration | Allocated per batch | Allocations per batch |
|---|---:|---:|
| go-migrate v1.0.1, default | 727.8 KiB | 10,873.5 |
| golang-migrate v4.20.1, default | 10.66 MiB | 9,420 |
| goose v3.30.1, default | 1.14 MiB | 8,547 |
| golang-migrate v4.20.1, 4 KiB buffer | 892.2 KiB | 9,361 |

At defaults, go-migrate allocated the fewest bytes and goose made the fewest allocations. The golang-migrate result was sensitive to its 100,000-byte buffer per migration. The fourth row changes only that setting. Larger SQL files, remote sources and durable storage are different workloads. [golang-migrate buffer implementation](https://github.com/golang-migrate/migrate/blob/v4.20.1/migration.go)

<details>
<summary>Samples and reproduction</summary>

Each column lists bytes allocated per batch for the six samples, in execution order.

| Sample | go-migrate | golang-migrate | goose | golang-migrate, 4 KiB |
|---|---:|---:|---:|---:|
| 1 | 754,551 | 11,181,571 | 1,194,601 | 918,816 |
| 2 | 744,524 | 11,180,188 | 1,194,292 | 911,948 |
| 3 | 747,631 | 11,182,817 | 1,194,418 | 913,354 |
| 4 | 742,457 | 11,181,530 | 1,194,792 | 916,509 |
| 5 | 743,558 | 11,180,337 | 1,194,205 | 913,784 |
| 6 | 745,914 | 11,180,937 | 1,194,240 | 912,850 |

Start in a disposable checkout of `v1.0.1`. Go 1.26.11 needs to refresh the tagged benchmark module's `go.mod` and `go.sum`, which is why the command uses `-mod=mod`.

```bash
cd benchmarks/compare
GOWORK=off CGO_ENABLED=0 GOTOOLCHAIN=go1.26.11 go test -mod=mod -run '^$' -bench '^BenchmarkUp100_' -benchmem -count=6 .
```

For the fourth row, add these lines at the start of `BenchmarkUp100_GolangMigrate` in that checkout and repeat the command with `-bench '^BenchmarkUp100_GolangMigrate$'`.

```go
old := gm.DefaultBufferSize
gm.DefaultBufferSize = 4096
defer func() { gm.DefaultBufferSize = old }()
```

</details>

## Quick start

```bash
gomigrate init                       # .gomigrate.yaml + migrations/
gomigrate create add_users           # migrations/20261116120000_add_users.sql
gomigrate lint                       # risky SQL? (no database needed)
gomigrate up --sql                   # dry run: the exact SQL that would run, and its plan ID
gomigrate up --expect-plan <id>      # apply exactly the reviewed plan, or fail with plan_changed
gomigrate status                     # table; -o json for scripts
gomigrate down                       # roll back the last one (--steps, --to, --to-tag, --all)
```

```sql
-- +migrate Up
CREATE TABLE users (id INTEGER PRIMARY KEY, email VARCHAR(255) NOT NULL UNIQUE);

-- +migrate Down
DROP TABLE users;
```

## Library

```go
//go:embed migrations
var migrations embed.FS

dir, _ := fs.Sub(migrations, "migrations")
m, err := migrate.New(db, "postgres", migrate.WithFS(dir)) // malformed files fail here, not mid-run
if err != nil {
	return err
}
_, err = m.Up(ctx)
```

- **Migrator methods:**
  - apply and roll back: `Up`, `UpTo`, `Down(ctx, migrate.DownTarget{Steps: 1})` (or `To: "3"`, or `Tag: "v1"`), `Redo`;
  - read-only: `Plan`, `PlanDown`, `PlanRepair`, `PlanID`, `Statements`, `Callbacks`, `Status`, `Validate`, `Lint`, `Migrations`;
  - history administration: `Repair(ctx, migrate.RepairTarget{Migration: "3", Action: migrate.RepairClearFailed})`, `MarkApplied`, `Baseline`, `Tag`. To accept deliberate checksum drift, use `migrate.RepairAcceptChecksum` for that version. Bare `Repair(ctx)` returns `ErrInvalidArgument` and changes nothing.
- **Approved plans:** `m.Up(ctx, migrate.ExpectPlan(id))` runs only if the plan, computed again under the lock, still has the ID that was reviewed; otherwise it fails with `ErrPlanChanged` and runs nothing.
- **Options:**
  - `WithFS`, `WithRemoteSource`, `WithGoMigrations`, `WithTable`, `WithLockWait`;
  - `WithLogger` ([halolog](https://github.com/go-gen-ecosystem/halolog));
  - `WithPlaceholders`, `WithContexts`, `WithLabels`, `WithBaselineOnMigrate`;
  - `WithAllowOutOfOrder`, `WithAllowMissing`, `WithHooks`, `WithInstalledBy`.
- **Without a database:** `migrate.Lint(dialect, opts...)` analyzes migrations with no connection.
- **Errors:** every error works with `errors.Is`, and `migrate.ErrorCodes(err)` gives stable codes.
- **Concurrency:** a `Migrator` is immutable after `New` and safe for concurrent use.

### Load SQL from a remote release

For SQL stored separately from the application, pass a trusted release manifest
and an HTTPS directory to `New`. Each entry pins the exact file bytes, including
line endings. This example loads one migration from the v1.1.1 commit.

```go
src := migrate.RemoteSource{
	BaseURL: "https://raw.githubusercontent.com/go-gen-ecosystem/go-migrate/6bae73ca46e1ec56eaa215d22fd4306072960cdf/examples/migrations/",
	Files: []migrate.RemoteFile{{
		Path:   "0001_create_users.sql",
		Size:   320,
		SHA256: "52409cedfba58e3c1bfd89c700dcd75d834e46e9a8a33fdf30fa5bc385878154",
	}},
}
m, err := migrate.New(db, "postgres", migrate.WithRemoteSource(ctx, src))
if err != nil {
	return err
}
_, err = m.Up(ctx)
```

Supply the manifest with the application or through a trusted release channel.
`Concurrency` defaults to 4 concurrent downloads. `MaxBytes` defaults to
64 MiB across all declared SQL bodies. A failed download, size check, or hash
check aborts construction. Once built, the migrator plans and executes from
memory in the same order as a local catalog.

### Load a directory from GitHub

`--github-source` reads SQL directly from a GitHub.com repository. Supply the
owner, repository, full 40-character commit SHA and an optional directory.
For example, lint the SQLite migrations from the commit used for v1.1.1:

```bash
gomigrate lint --driver sqlite --github-source 'Go-Gen-Ecosystem/go-migrate@6bae73ca46e1ec56eaa215d22fd4306072960cdf:examples/migrations'
```

The library accepts the same source through `WithGitHubSource(ctx, GitHubSource{Owner: owner, Repository: repo, Commit: sha, Dir: dir})`.
Choose the commit through your release process. The reader discovers SQL files
in its Git tree and verifies each download against the size and Git blob ID
before parsing it. If GitHub truncates the recursive repository tree, loading
stops, even when the selected directory is small. For a private repository,
use a fine-grained token with **Contents: read** on that repository. Set
`GOMIGRATE_GITHUB_TOKEN` for the CLI or `GitHubSource.Token` for the library.

For GitHub Enterprise Server, set `GOMIGRATE_GHES_URL` to the HTTPS URL of
your instance and use `--github-enterprise-source`. The CLI appends `/api/v3`
and reads the instance token from `GOMIGRATE_GHES_TOKEN`. For example:

```sh
gomigrate lint --driver postgres --github-enterprise-source "payments/schema@${RELEASE_COMMIT}:migrations"
```

In Go, set `GitHubSource.EnterpriseURL` and supply the matching token in
`GitHubSource.Token`. For a private certificate authority, configure the
system trust store or provide a trusted `GitHubSource.Client`.

### Load a release from Amazon S3

Store a JSON manifest alongside the SQL objects in a private bucket. Each
entry supplies a path relative to the manifest's directory, the byte length
and the SHA-256 digest. For example, the v1.1.1 users migration has this entry:

```json
[{"path":"0001_create_users.sql","size":320,"sha256":"52409cedfba58e3c1bfd89c700dcd75d834e46e9a8a33fdf30fa5bc385878154"}]
```

Pin the SHA-256 of the **manifest bytes**, including its final newline if
present, in your deployment configuration. The CLI accepts the bucket, object
key and that digest as one argument:

```sh
gomigrate lint --driver postgres --s3-source "s3://my-release-bucket/releases/v1/manifest.json#${MANIFEST_SHA256}"
```

The AWS SDK uses the workload's region and credential chain. Grant
`s3:GetObject` on the manifest and the referenced SQL objects. The loader
fetches those keys directly and verifies every digest before building the
catalog. In Go, use `WithS3Source(ctx, S3Source{Bucket: bucket, ManifestKey: key, ManifestSHA256: digest})`.

### Load a directory from GitLab

In a GitLab CI job, pin the source to the commit being built:

```sh
gomigrate lint --driver postgres --gitlab-source "${CI_PROJECT_PATH}@${CI_COMMIT_SHA}:migrations"
```

The CLI defaults to GitLab.com. Repository discovery uses keyset pagination,
available in GitLab 17.1 and later. On a self-managed instance, set
`GOMIGRATE_GITLAB_URL` to its HTTPS base URL. For private projects, supply a
read-only API token through `GOMIGRATE_GITLAB_TOKEN` for that instance.
The Go entry point is `WithGitLabSource(ctx, GitLabSource{Project: project, Commit: sha, Dir: dir})`.
The loader reads the repository tree at the specified commit and checks the
downloaded SQL against the Git blob IDs.

### Load a release from Google Cloud Storage

Store the manifest and its SQL files in the same bucket. Pin the manifest in
your deployment configuration by its object generation and SHA-256 digest.
Each manifest entry also identifies the generation of its SQL object. Write
the generation as a quoted decimal string to preserve all its digits in JSON.

```json
[{"path":"0001_create_users.sql","size":320,"sha256":"52409cedfba58e3c1bfd89c700dcd75d834e46e9a8a33fdf30fa5bc385878154","generation":"1700000000000001"}]
```

```sh
gomigrate lint --driver postgres --gcs-source "gs://my-release-bucket/releases/v1/manifest.json?generation=${MANIFEST_GENERATION}#${MANIFEST_SHA256}"
```

The CLI uses Google Application Default Credentials. The workload needs
`storage.objects.get` for the manifest and its SQL objects. Keep the pinned
generations available for as long as deployments need to load the release.
In Go, use `WithGCSSource(ctx, GCSSource{Bucket: bucket, ManifestKey: key, ManifestGeneration: generation, ManifestSHA256: digest})`.

### Load a directory from Bitbucket Cloud

Pin the repository to the full commit SHA. In Bitbucket Pipelines, use the
commit and repository identifiers supplied to the build:

```sh
gomigrate lint --driver postgres --bitbucket-source "${BITBUCKET_REPO_FULL_NAME}@${BITBUCKET_COMMIT}:migrations"
```

For private repositories, set `GOMIGRATE_BITBUCKET_TOKEN` to a repository
access token with repository read permission or an API token scoped to
`read:repository:bitbucket`. In Go, use `WithBitbucketSource(ctx, BitbucketSource{Workspace: workspace, Repository: repo, Commit: sha, Dir: dir, Token: token})`.
The loader checks the commit and file sizes reported by Bitbucket Cloud and
reads each file from that commit. The authenticated Bitbucket API supplies the
binding between a repository path and its contents. Git LFS files that require
a redirect and repository links are rejected during loading.

### Load a directory from Bitbucket Data Center

Set `GOMIGRATE_BITBUCKET_DC_URL` to the HTTPS installation root, including
any installation path. For a private repository, set
`GOMIGRATE_BITBUCKET_DC_TOKEN` to a token with repository read access.

```sh
gomigrate lint --driver postgres --bitbucket-dc-source "PAY/payments@${COMMIT_SHA}:db/migrations"
```

The Go equivalent is `WithBitbucketDataCenterSource(ctx, BitbucketDataCenterSource{BaseURL: instance, Project: "PAY", Repository: "payments", Commit: sha, Dir: "db/migrations", Token: token})`.
Use a full 40-digit commit SHA. The loader checks the Git archive's PAX
commit identifier and reads SQL only after validating the entire archive.
The configured server supplies the archive bytes. Git's `export-ignore`
and `export-subst` attributes affect those bytes, and submodule contents
are absent. Installations that omit the PAX commit identifier return an
error. [Bitbucket archive API](https://docs.atlassian.com/bitbucket-server/rest/7.17.0/bitbucket-rest.html#:~:text=Streams%20an%20archive) · [Git archive format](https://git-scm.com/docs/git-archive)

### Load SQL embedded by Go-Bindata

Pass the functions from your generated Go package and the asset directory to
`New`. The migrator reads only the SQL below that directory, including nested
migrations and callbacks.

```go
m, err := migrate.New(db, "postgres",
    migrate.WithGoBindata("migrations", assets.AssetNames, assets.Asset),
)
```

### Load SQL embedded by pkger

Include the migration directory when generating the application’s assets.
Pass `pkger.Walk` and `pkger.Open` so the migrator can discover and read the
SQL in that directory through the application's pkger implementation.

```go
pkger.Include("/migrations")
m, err := migrate.New(db, "postgres", migrate.WithPkger("/migrations", pkger.Walk, pkger.Open))
```

## Migration files

### MongoDB replica-set migrations

`gomigrate lint --driver mongodb --dir migrations` validates a local catalog
offline. Each `VERSION_description.up.json` file contains an ordered JSON
array of MongoDB commands. A matching `.down.json` file supplies the reverse
operation. BSON field order is significant, including the first key that names
the command. Use MongoDB Extended JSON when a value needs a specific BSON type.

For example, `1_seed.up.json` can contain:

```json
[{"insert":"accounts","documents":[{"_id":"fixture-account","active":true}]}]
```

Its `1_seed.down.json` can target that document explicitly:

```json
[{"delete":"accounts","deletes":[{"q":{"_id":"fixture-account"},"limit":1}]}]
```

In Go, pass the catalog and a database from the official MongoDB Go driver to
`mongodb.NewRunner`. Call `Initialize(ctx)` once to establish the target's
migration history. A preview reads that history and returns an ID bound to the
replica set, database, current history and commands.

For review, call `runner.Plan(ctx, request)`. For each selected version,
`catalog.Commands(version, plan.Direction)` returns its ordered BSON commands.
Store the approved ID outside the migration process. The deployment step takes
that ID as input and rechecks it against the live target under the write lock.

Reserve `gomigrate_history` exclusively for the runner. Deleting it also
deletes the evidence of applied versions. Restore the history and reconcile
application data before resuming migrations after such a loss.

```go
func applyRelease(ctx context.Context, runner *mongodb.Runner, approvedPlanID string) error {
    request := mongodb.Request{Direction: migrate.Up, Target: "1"}
    _, err := runner.Execute(ctx, request, approvedPlanID)
    return err
}
```

The runner executes the selected batch and its history changes in one MongoDB
transaction. A failure in the second migration also rolls back the first.
Choose a smaller target if the batch exceeds the server's transaction lifetime.
Set a deadline on the operation context. The driver can retry the commit
request for the same transaction when the reply is lost. After an unknown
commit result, reconnect to the primary, inspect the effects
and generate a fresh plan. Bootstrap inspects the history collection and its
indexes. The runner needs permission to read the replica set configuration
(`replSetGetConfig`), manage its history and run the selected application
commands. This Go API targets replica sets that expose
`replSetGetConfig`. MongoDB excludes Atlas M0 and Flex clusters from that
command. The CLI and MCP `lint` commands can validate the files offline.
[MongoDB command availability](https://www.mongodb.com/docs/manual/reference/command/replSetGetConfig/)

Set `GOMIGRATE_DSN` to a MongoDB URI with an explicit target database.
Bootstrap the history once, then review the commands and plan ID for each run.
Each element of the JSON preview's `commands` array is a canonical Extended
JSON string so that consumers preserve BSON field order.

```sh
gomigrate bootstrap
gomigrate up --dry-run --output json
gomigrate up --expect-plan "$APPROVED_UP_PLAN_ID"
gomigrate down --dry-run --output json
gomigrate down --expect-plan "$APPROVED_DOWN_PLAN_ID"
```

For an agent, start `gomigrate mcp --approve-apply "$APPROVED_UP_PLAN_ID"`
after review. The existing one-use grant limits execution to the approved
operation and target. The operator runs `bootstrap` directly. MongoDB supports
`insert`, `update`, `delete`, `create` and `createIndexes` within the server's
transaction restrictions.

### SQL migrations

| File | Meaning |
|---|---|
| `001_users.sql`, `V1.2__index.sql` | Versioned SQL with `-- +migrate Up` and `Down` markers. Also accepts goose `Up`, `Down`, `StatementBegin`, `StatementEnd` and `NO TRANSACTION` annotations. |
| `2024…_seed.up.sql` + `.down.sql` | versioned pair (golang-migrate layout) |
| `R__views.sql` | repeatable: re-applied whenever it changes, and after rollbacks |
| `beforeMigrate.sql`, `afterEachMigrate__x.sql`, … | SQL callbacks (Flyway names) |

Directives:

```sql
-- +migrate Up notransaction                   -- e.g. CREATE INDEX CONCURRENTLY
-- +migrate Context dev,test                   -- run only with --context dev or test
-- +migrate Labels billing                     -- run only with --label billing
-- +migrate DBMS postgres                      -- run only on PostgreSQL
-- +migrate RunAlways                          -- repeatable: run on every up
-- +migrate Precondition onFail=MARK_RAN expect=0 SELECT COUNT(*) FROM information_schema.tables WHERE table_name = 'legacy'
-- +migrate Lint ignore=drop-table             -- accept a reviewed lint finding
-- +migrate StatementBegin / StatementEnd      -- keep a block as one statement
```

Supporting rules:

- **Placeholders:** `${name}` is replaced from `--placeholder name=value` or the `placeholders:` config. Built-ins are `${migrate:dialect}`, `${migrate:table}` and `${migrate:user}`.
- **Versions** compare numerically: `9 < 10`, `1.9 < 1.10`, `001 == 1 == 1.0`.
- **SQL checksums** cover the Up section. They normalize line endings, a leading BOM and insignificant whitespace outside literals, and preserve statement-block boundaries.
- **Preconditions:** `HALT` fails the run, `MARK_RAN` records the migration without running it, and `CONTINUE` leaves it pending. Plans flag such migrations as `conditional`.
- **Callbacks** appear in `--sql` plans (they run even when nothing is pending), are covered by the plan ID and are linted.

## Inspect a ClickHouse distributed DDL entry

With a self-managed ClickHouse cluster backed by Keeper, the CLI can inspect
an existing `ON CLUSTER` queue entry. Supply its exact entry ID and cluster
name. The connection needs read access to `system.clusters` and
`system.distributed_ddl_queue`.

```sh
# GOMIGRATE_DSN contains a clickhouse:// URI for the inspection server.
gomigrate inspect-ddl --cluster analytics --entry query-0000000017 --output json
```

A successful exit requires a `Finished` row with exception code zero for
every host and port in the observed topology. An incomplete, failed or expired
entry yields a nonzero exit. The CLI snapshots membership at inspection time.
Go callers can use `clickhouse.SnapshotCluster` before submitting DDL and
pass that snapshot to `clickhouse.InspectDDL` afterwards. The report covers
completion of the queued DDL task. Background mutations can have their own
completion criteria. [Distributed DDL queue](https://clickhouse.com/docs/operations/system-tables/distributed_ddl_queue)

### Run a versioned table migration with Keeper

The ClickHouse runner supports one versioned `CREATE TABLE … ON CLUSTER` or
`DROP TABLE … ON CLUSTER` per direction and step. CREATE accepts ordinary
`MergeTree` tables with an explicit `ORDER BY` on column names or
`tuple()`. Supported column types include signed and unsigned integers,
`Float32`, `Float64`, `String`, `UUID`, `Bool`, `Date`, `Date32`,
`DateTime`, IPv4 and IPv6. The grammar also accepts `Nullable` of those
types, `LowCardinality(String)` and `DateTime64` with numeric precision.
The plan shows the fully qualified SQL and the table UUID for each CREATE.

Set `GOMIGRATE_DSN` to a ClickHouse native-protocol URI with an explicit
database. Select the cluster with `--cluster`, `GOMIGRATE_CLICKHOUSE_CLUSTER`
or `database.cluster` in the configuration. Both directions advance one
version per approval.

```sh
gomigrate --cluster analytics bootstrap
gomigrate --cluster analytics up --sql --output json
gomigrate --cluster analytics up --expect-plan "$APPROVED_UP_PLAN_ID"
gomigrate --cluster analytics down --sql --output json
gomigrate --cluster analytics down --expect-plan "$APPROVED_DOWN_PLAN_ID"
```

`lint --driver clickhouse` checks the local catalog without a database
connection. For MCP, an operator starts the server with
`mcp --approve-apply "$APPROVED_UP_PLAN_ID"` or the corresponding
`--approve-rollback` grant. Each grant permits one attempt for its operation
and plan. Bootstrap, claim inspection and recovery are available to operators
through the CLI.

```go
runner, err := clickhouse.NewRunner(db, "warehouse", "analytics",
    "/gomigrate/analytics/warehouse/history", migrations)
if err != nil {
    return err
}
// An operator calls runner.Initialize(ctx) when provisioning this target.
plan, err := runner.Plan(ctx, migrate.Up)
if err != nil {
    return err
}
// Keep reviewedID from the operator's review of plan.SQL and plan.ID.
if reviewedID != plan.ID {
    return migrate.ErrPlanChanged
}
_, err = runner.Execute(ctx, migrate.Up, reviewedID)
return err
```

Every member must share the KeeperMap namespace, cluster definition and
history table. Bootstrap needs permission to create that table on the cluster.
Execution needs to inspect metadata on every member, append history and submit
the selected DDL. Reserve changes to the journal definition, rows and Keeper
configuration for maintenance with migration clients stopped.

A durable claim precedes dispatch. `InspectClaim(ctx)` shows the outstanding
version, dispatch token and per-host evidence. After a lost response, `Resume(ctx)`
can finish that claim once the same queue entry reports success on every
original target. A failed, expired or missing entry keeps the database dirty.
The same holds for a process that dies after claiming a version and before
submitting it. These cases require operator investigation. Conditional
creation, callbacks, asynchronous mutations and ClickHouse Cloud fall outside
this execution profile. [KeeperMap](https://clickhouse.com/docs/reference/engines/table-engines/special/keepermap)

The CLI equivalents are `gomigrate inspect-claim` and `gomigrate resume`.
Both use the configured database and cluster. Their evidence comes from Keeper
and the DDL queue, so the original migration directory can be offline.

### ClickHouse Cloud

Use `gomigrate --driver clickhouse-cloud --dir ./migrations lint` to review
versioned table DDL for the Shared Catalog. The MCP `lint` tool uses the
same compiler. Both work without credentials. For example, a migration can
contain `CREATE TABLE analytics.events (id UInt64) ENGINE = MergeTree ORDER BY id`.
ClickHouse Cloud selects the shared table engine. The compiler rejects
`ON CLUSTER`, conflicting database qualifiers and operations on the migration
history table. Supply `database.name` to check every file against a particular
database. The CLI `create` command scaffolds local files.

The experimental Cloud runner installs one new table per approved plan.
Its CREATE statement is limited to 4 KiB of source SQL. Each completed
migration consumes two journal events, a claim and a completion. The runner
reserves space for both before dispatch.
For `--driver clickhouse-cloud`, use a `clickhouse://` URI with one
hostname-verified `*.clickhouse.cloud` native endpoint, explicit credentials
and a database. Set the URI parameters `gomigrate_service` to the operator's
service UUID and `gomigrate_generation` to a 64-digit lowercase hexadecimal
generation stored outside database backups. The runner also reads the live
Shared database UUID. The operator-supplied service UUID and the observed
database UUID are separate fields in the approval.
Restoring a database requires fencing the old writers. A change to the
external generation blocks use of the existing journal. Support for Cloud
journal rebinding remains pending.

Run `bootstrap` to create the KeeperMap journal, then review `up --sql`.
The plan contains the table UUID, ownership comment and exact CREATE statement.
Execute with `up --expect-plan ID`. A strict journal insertion grants one
runner the right to issue that CREATE. Automatic rollback is unavailable for
this profile because a name-based DROP can target a replacement table.

If the CREATE response is lost, `inspect-claim` shows the outstanding
operation. `resume` can record completion when the server's query log and
the table's UUID, marker and definition confirm that exact dispatch.
Missing or expired evidence leaves the claim unresolved. This profile requires
a passing test on a disposable managed service before production use.
[ClickHouse Cloud compatibility](https://clickhouse.com/docs/products/cloud/guides/cloud-compatibility) · [Query log on Cloud replicas](https://clickhouse.com/docs/reference/system-tables/query_log)

## Neo4j schema catalogs

Use `gomigrate --driver neo4j --dir ./migrations lint` to check versioned
Cypher files offline. A version contains one named schema change in its
`.up.cypher` file and can include the reverse change in a matching
`.down.cypher` file. For example, these two files create and remove a
uniqueness constraint on the email property of `Person` nodes.

`001_person_email.up.cypher`

```cypher
CREATE CONSTRAINT person_email_unique FOR (p:Person) REQUIRE p.email IS UNIQUE
```

`001_person_email.down.cypher`

```cypher
DROP CONSTRAINT person_email_unique
```

The compiler checks named node range indexes and node property uniqueness
constraints. Neither the CLI nor the MCP `lint` tool needs database
credentials to check a catalog.

### Apply a reviewed Cypher plan

Set `GOMIGRATE_DSN` to a Neo4j or Bolt URI with an explicit database, such
as `neo4j+s://graph.example.com/inventory`. Supply credentials through URI
userinfo or the existing `database.user` and `database.password` settings.
Alternatively, select the target with `database.name`. For `bolt+unix`,
the URI path names the socket and `database.name` selects the database.

```bash
gomigrate bootstrap
gomigrate --output json plan
gomigrate up --sql
gomigrate up --expect-plan "$REVIEWED_PLAN_ID"
```

`plan` selects the next migration. `up --sql` displays its canonical Cypher.
For rollback, preview `down --sql` and use the ID of that rollback plan.
MCP `apply` and `rollback` use the same plans and each requires a matching
operator grant for execution. Operators can run `inspect-claim`, `resume`
and `cancel-claim --token TOKEN` directly even if the catalog is unavailable.

### Execute a Neo4j schema migration in Go

Pass an official Neo4j Go driver, an explicit database and an `fs.FS` to
`neo4j.NewRunner`. The caller owns the driver. An operator calls
`Initialize(ctx)` to provision the protected history and schema objects.
`neo4j.NewJournal(driver, database)` provides bootstrap and recovery with
the same driver when the migration files are unavailable.

```go
runner, err := neo4j.NewRunner(driver, "neo4j", os.DirFS("migrations"))
if err != nil {
    return err
}
plan, err := runner.Plan(ctx, migrate.Up)
if err != nil {
    return err
}
// reviewedID comes from a review of plan.Cypher for this database.
if plan.ID != reviewedID {
    return migrate.ErrPlanChanged
}
_, err = runner.Execute(ctx, migrate.Up, reviewedID)
return err
```

Each plan covers one schema change. It binds both catalog directions, the
observed schema, the connection route and the physical database to the
approval. Changing the endpoint requires a fresh plan. The same database
retains its migration history across that change.

Bootstrap creates a unique key for the control node and a permanent index
that identifies this installation. Each migration replaces a separate,
single-use index in the same schema transaction as the reviewed Cypher.
Two transactions trying to drop the same original index cannot both commit.

Use `InspectClaim(ctx)` after an interrupted run. `Resume(ctx)` can
complete the history entry once the successor index and expected application
schema are visible. For a create, it waits for the application index to reach
`ONLINE`. If only the original index is visible, a transaction on the old
connection could still commit. To abandon that attempt, the operator calls
`CancelClaim(ctx, claim.Token)` with the token from `InspectClaim`. Cancellation
must consume the same original index and verify that the application schema
still matches the reviewed starting state. If the migration committed first,
use `Resume`. If cancellation committed first, the original transaction cannot
apply its change. A fresh plan is required to try the migration again. A
journal containing a cancellation requires a runner that understands `cancel`
events.

Run independent schema administration in a separate window and reserve the
`GoMigrateControl` label and `gomigrate_` schema names for the runner.
Transactions without a caller deadline have a one-minute timeout. The runner
stores the history in one node and rewrites its bounded snapshot on each transition. It reserves space for
completion before dispatch. The limit is 16 MiB or 100,000 events, whichever
comes first. The native fixture covers Neo4j Community
5.26 on one writer. [Neo4j transactions](https://neo4j.com/docs/go-manual/current/transactions/)

## Apache Cassandra CQL catalogs

Use `gomigrate lint --driver cassandra --dir migrations` to check versioned
CQL before connecting to Cassandra. For example, put the following statement
in `1_events.up.cql` and `DROP TABLE events;` in `1_events.down.cql`.

```cql
CREATE TABLE events (
    tenant uuid,
    occurred_at timestamp,
    body text,
    PRIMARY KEY (tenant, occurred_at)
);
```

The first key component partitions the events by tenant. The second orders
rows within a partition. Changing their order changes the migration checksum.
Each file contains one table definition or drop. Table names are local to the
target keyspace. Use `cassandra.ParseCatalog(fsys)` from Go to inspect the
compiled statements and checksums. [Cassandra data definition](https://cassandra.apache.org/doc/stable/cassandra/developing/cql/ddl.html)

### Apply a reviewed Cassandra migration

Set `GOMIGRATE_DSN` to the seed address and application keyspace, for example
`cassandras://cassandra.example.com:9042/inventory`. Credentials require TLS.
The client verifies the seed's certificate against its name and checks newly
discovered peers against their advertised IP addresses using the system trust
store. An unauthenticated local fixture can use `cassandra://127.0.0.1:9042/inventory`.
The commands below create the journal, preview the exact CQL and execute one
reviewed migration.

```sh
gomigrate bootstrap
gomigrate --output json up --sql
gomigrate up --expect-plan "$REVIEWED_UP_PLAN_ID"
```

For rollback, review `gomigrate --output json down --sql` and pass that plan's
ID to `down --expect-plan`. An MCP operator can grant one attempt with
`gomigrate mcp --approve-apply "$REVIEWED_UP_PLAN_ID"` or `--approve-rollback`
with the reviewed rollback ID. Use the CLI for `bootstrap`, `inspect-claim`
and `resume`. Each of these commands works without the migration files.

### Use the Cassandra Go API

The Go runner accepts one new table per Up migration and an optional Down
that drops that same table. Configure an Apache GoCQL v2 session with host
discovery enabled, then pass the session, keyspace name and parsed catalog to
`cassandra.NewRunner(session, keyspace, catalog)`. The execution profile covers
Apache Cassandra 5.0, one datacenter, and a durable keyspace using
`NetworkTopologyStrategy` with full replicas. The keyspace's replication
factor controls how many nodes store the journal. The runner checks each
member's local schema tables and its view of the live schema through
`DESCRIBE`, including members outside that replica set.
Each advertised native endpoint must be independently reachable from the
client. The journal stores at most 1 MiB of state and 10,000 applied versions.
A claim reserves enough space for its completion before application DDL runs.

Call `runner.Initialize(ctx)` once to provision the `gomigrate_history`
table. Review `runner.Plan(ctx, migrate.Up)` and pass the reviewed ID to
`runner.Execute(ctx, migrate.Up, reviewedID)`. The preview includes the
qualified table name and the UUID the runner asks Cassandra to assign. Each attempt
reserves the next journal revision with a lightweight transaction. Rollback
checks the UUID of the previously created table before dispatch. Reserve the
control table for the runner. Keep cluster membership, node versions and
replication settings stable during execution and recovery. Schedule independent
schema changes outside that window.

If a response is lost, inspect the durable claim with `runner.InspectClaim(ctx)`.
If peers still advertise different schema versions, inspection returns
`cassandra.ErrTopology`. Repeat the inspection after schema agreement.
`runner.Resume(ctx)` can complete its history entry after every original node
shows the expected outcome. For CREATE, each node must report the generated
UUID and the compiled schema. For DROP, each must report the table absent.
Recovery issues no application DDL and also works through
`cassandra.NewJournal(session, keyspace)` without migration files. A crash
after reservation and before dispatch can leave a pending claim that requires
operator investigation.

## ScyllaDB 6.2 vnode table migrations

Run `gomigrate lint --driver scylladb --dir migrations` to check local CQL
without database credentials. To connect, set `GOMIGRATE_DSN` to a seed and
an application keyspace, for example `scylladbs://db.example.com:9042/inventory`.
Credentials require verified TLS. An unauthenticated local cluster can use
`scylladb://127.0.0.1:9042/inventory`.

Run `gomigrate bootstrap`, then review the CQL and plan ID from
`gomigrate --output json up --sql`. Pass the reviewed ID to
`gomigrate up --expect-plan "$REVIEWED_UP_PLAN_ID"`. For MCP, an operator
starts the server with `gomigrate mcp --approve-apply "$REVIEWED_UP_PLAN_ID"`
to grant one attempt. Rollback takes its own plan and `--approve-rollback`
grant. The CLI commands `inspect-claim` and `resume` work without the catalog.

Use `scylladb.ParseCatalog` to validate versioned table definitions offline
and inspect their canonical CQL. For example, `1_events.up.cql` can contain
`CREATE TABLE events (tenant uuid, seq int, PRIMARY KEY (tenant, seq))`.
Its optional `1_events.down.cql` can contain `DROP TABLE events`.

```go
catalog, err := scylladb.ParseCatalog(os.DirFS("migrations"))
if err != nil {
    return err
}
statement, err := catalog.Statement("1", migrate.Up)
if err != nil {
    return err
}
fmt.Println(statement.CQL)
```

The compiler applies ScyllaDB's identifier rules and preserves the order of
partition and clustering keys.

Call `scylladb.InspectKeyspace(ctx, session, keyspace)` with a cluster-aware
GoCQL v2 session to inspect a live keyspace. The result reports the physical
members, replication factor and target identity. Inspection requires a durable
vnode keyspace using `NetworkTopologyStrategy` in a single datacenter.
Each member must agree on the schema and Group 0 membership. The call reads
metadata. Recreating a keyspace with the same name and replication settings
on the same unchanged cluster can produce the same target fingerprint.

`scylladb.NewRunner(session, keyspace, catalog)` supports one new table per
version and an optional matching `DROP TABLE`. Call `Initialize` once to
provision the journal. Review the CQL returned by `Plan(ctx, migrate.Up)` and
pass its `ID` to `Execute(ctx, migrate.Up, id)`. Execution reserves the change
with a lightweight transaction before sending its DDL. Schedule other schema
administration separately from the migration.

After an interrupted run, `scylladb.NewJournal(session, keyspace)` lets an
operator call `InspectClaim` and `Resume` without the original files. For a
create, recovery checks that every member sees the expected table UUID and
definition. For a drop, it checks that every member sees the table as absent.
`Resume` only finalizes the journal. If the process stopped between reservation
and dispatch, the claim stays pending for operator investigation.

## Google Cloud Spanner table catalogs and DDL operations

The native profile handles one GoogleSQL table migration per approval. Set
`GOMIGRATE_DSN` to `spanner://projects/PROJECT/instances/INSTANCE/databases/DATABASE`.
The managed endpoint uses Google Application Default Credentials. For the
local emulator, set `GOMIGRATE_SPANNER_EMULATOR_REST_ENDPOINT` to its numeric
loopback HTTP **REST** endpoint. Conformance has been exercised against the
official emulator. Managed-service conformance is pending.

```sh
gomigrate bootstrap
gomigrate up --sql
gomigrate up --expect-plan "$REVIEWED_UP_PLAN_ID"
```

To preserve the authored CREATE, use `gomigrate --preserve-ddl up --sql`
and apply it with `gomigrate --preserve-ddl up --expect-plan "$REVIEWED_UP_PLAN_ID"`.
Both previews show the ownership mode, its warning and the submitted SQL.
`status` shows whether each version is eligible for automatic rollback.
Use `down --sql` to review the rollback allowed by the recorded installation.
For MCP, start the server with the same ownership selection and grant one
attempt with `mcp --approve-apply "$REVIEWED_UP_PLAN_ID"`. Rollback uses a
separate `--approve-rollback` grant. Operators can run `inspect-claim` and
`resume` after an interrupted request.

In Go, `spanner.ParseCatalog(fsys)` reads versioned GoogleSQL migrations.
For example, `1_albums.up.sql` can contain

```sql
CREATE TABLE Albums (
  SingerId INT64 NOT NULL,
  AlbumId INT64,
  Title STRING(80)
) PRIMARY KEY (SingerId, AlbumId DESC);
```

An optional `1_albums.down.sql` contains `DROP TABLE Albums;`. Each version
creates one table in the default schema. Use the declared spelling when
referring to the table and its key columns. The checksum covers the canonical
Up SQL, including column order, lengths, nullability and key direction.
`catalog.Statement("1", migrate.Up)` returns a statement whose `SQL()`
method renders that SQL. Compiling a catalog works offline.

For execution, inspect the runner's plan. By default its `SQL` includes
a named `CHECK` on the first primary-key column. For example, the expression
`SingerId IS NULL OR SingerId IS NOT NULL` accepts every value, including NULL. The name
identifies this installation. A marked rollback checks the recorded name,
expression and table definition before submitting the approved `DROP`.
Use an exclusive schema-change window for rollback. An administrator can copy
a marker, and Spanner exposes separate requests for reading schema and
submitting DDL.

Use `spanner.ParseCatalogWithMode(fsys, spanner.PreserveDDL)` to submit the
authored CREATE, including its comments and identifier spelling. The runner
removes file statement separators for the Spanner API. Automatic rollback
stops at that version even when the next run uses the default mode. Later
versions installed with markers remain eligible for their own rollback.

Call `spanner.NewRunner(service, database, catalog)` with the full database
resource name. Run `Initialize` once to create the coordinator, inspect
`Plan(ctx, migrate.Up)`, then pass its ID to `Execute`. Before submitting DDL,
the runner records the operation ID and checks that both the pending and
completed journal records fit its 2 MiB limit. Reserve write access to
`GoMigrateControl` for the runner. If bootstrap stops after creating the
control table but before writing its first row, inspect that empty table
before attempting recovery.

After a lost response, construct a runner with a nil catalog and call
`InspectClaim`. `Resume` finalizes history only when Spanner reports that
the named operation committed and the observed schema matches. A missing
operation leaves the claim pending. SQL files are optional for recovery.

The emulator exercises these paths locally. The separate
[`TestManagedSpannerConformance`](spanner/managed_test.go) exercises
the authenticated Google endpoint, a real database creation timestamp and
named DDL operations when run against a managed instance.

When submitting `UpdateDatabaseDdl`, choose an operation ID and retain the
exact statements in order. If the response is lost, a Go caller can pass its
Spanner v1 API client, full database resource, original ID and statements to
`spanner.InspectDDL`. The call reads the named operation. `CommitTimes[i]`
identifies a committed statement even when a later statement in the batch
failed. Check `State` after a successful read. It can be `Pending`, `Failed`
or `Complete`. Missing operation evidence returns `Unknown` and an error.
Dropping and recreating a database can also make its operation names available
for reuse. A deployment must keep track of which database incarnation it used.
[Spanner database DDL operations](https://docs.cloud.google.com/spanner/docs/reference/rest/v1/projects.instances.databases/updateDdl)

## YugabyteDB YSQL table catalogs

In Go, `yugabytedb.ParseCatalog(fsys)` reads versioned pairs such as
`1_accounts.up.sql` and `1_accounts.down.sql`. The profile accepts a
local `CREATE TABLE` with scalar columns and one primary-key column, and
an optional matching `DROP TABLE`. A statement selected by version and
direction renders against an explicit application schema using
`statement.SQL(schema)`. Unquoted names fold to lowercase. Quoted names
retain their case. Catalog type names denote built-in YSQL types. Rendered
SQL qualifies them with `pg_catalog` so another schema on the session's
search path cannot change a column's type. `INT`, `INT4` and `INTEGER`
produce the same checksum. Changing the column to `BIGINT` changes it.

The catalog leaves key distribution at the YSQL default. Explicit sharding,
split points and placement clauses are outside this grammar. The PostgreSQL
executor refuses YSQL sessions before writing history. On YugabyteDB
2026.1.3.0 with default settings, rolling back a transaction containing an
INSERT and a CREATE removed the row and left the table in place. YugabyteDB
documents transaction-block DDL as an early-access option that is disabled
by default. [YSQL transactional DDL](https://docs.yugabyte.com/stable/architecture/transactions/transactional-ddl/)

Use `yugabytedb.NewRunner(db, schema, catalog)` with a pgx v5
`database/sql` pool connected to the writable YSQL database. The native
profile operates on ordinary, non-colocated tables with default hash
distribution and one primary-key column. Reserve changes to the coordinator
and application schema for cooperating migration writers during execution.

Call `Initialize(ctx)` to create the coordinator in an existing schema.
`Plan(ctx, migrate.Up)` returns the exact SQL, including the name of the
primary-key constraint that identifies this installation. Pass its ID to
`Execute(ctx, migrate.Up, plan.ID)` while the plan is current. The runner
holds a session advisory lock while recording the claim, submitting DDL and
verifying the result. A Down plan checks the recorded physical table and
primary-key constraint before it can approve a drop.

If a reply is lost, open a fresh runner on the same target. A nil catalog
is sufficient for `InspectClaim(ctx)` and `Resume(ctx, claim.Token)`.
Resume records a proven outcome without resending DDL. If a claimed CREATE
has no matching table, the claim stays pending for investigation. An
interrupted bootstrap that left an empty control table also requires
operator inspection. Keep unrelated schema writers out of the DDL window
because an administrator can replace an object between verification and
the next server request.

In a local three-node YugabyteDB 2026.1.3.0 cluster, one node committed the
CREATE and went offline before the runner received its acknowledgement.
A second node found the table and the pending claim. Resuming the same
token twice left one applied migration and preserved the inserted row.

### Review a YSQL migration from the CLI or MCP

Set `GOMIGRATE_DSN` to a native URI such as
`yugabytedb://migrator@db.example.com:5433/inventory?gomigrate_schema=billing`.
The connection uses verified TLS by default. The database path and existing
application schema are required. Keep credentials out of command arguments.

```sh
gomigrate --driver yugabytedb --dir migrations lint
gomigrate bootstrap
gomigrate --dir migrations -o json up --sql
gomigrate --dir migrations up --expect-plan "$REVIEWED_UP_PLAN_ID"
gomigrate --dir migrations validate
```

Review one version at a time. Use `down --sql` to obtain a separate
rollback plan ID. For MCP, the operator starts the server with
`mcp --approve-apply "$REVIEWED_UP_PLAN_ID"` or grants a rollback with
`--approve-rollback`. Each grant covers one execution attempt. After
an interrupted operation, run `inspect-claim` and then
`resume --token TOKEN` against the same target. Both recovery commands
work without the original migration directory.

## CockroachDB table catalogs

The Go package `cockroachdb` reads pairs such as `1_accounts.up.sql` and
`1_accounts.down.sql`. An Up file creates one table with a single-column
primary key. Its optional Down file drops that same table.

```sql
-- 1_accounts.up.sql
CREATE TABLE accounts (id UUID PRIMARY KEY, enabled BOOL NOT NULL);
```

```go
catalog, err := cockroachdb.ParseCatalog(os.DirFS("migrations"))
if err != nil {
    return err
}
statement, err := catalog.Statement("1", migrate.Up)
if err != nil {
    return err
}
sqlText, err := statement.SQL("billing")
if err != nil {
    return err
}
fmt.Println(sqlText)
```

The rendered SQL qualifies the table with the requested schema. The checksum
identifies its canonical Up definition before schema binding. Catalog loading
works offline.
The PostgreSQL execution path rejects CockroachDB because its session advisory
lock compatibility functions can return success to competing clients for
the same key. [CockroachDB compatibility](https://www.cockroachlabs.com/docs/stable/postgresql-compatibility)

### Execute a reviewed CockroachDB table migration in Go

Pass a CockroachDB `*sql.DB`, an existing application schema, and the catalog
to `cockroachdb.NewRunner`. Call `Initialize(ctx)` to create the coordinator.
`Plan(ctx, migrate.Up)` previews one change. After review, pass its ID to
`Execute(ctx, migrate.Up, approvedID)`. Use `migrate.Down` for the most
recently applied version. An empty Up plan has an empty version.

The executor first reserves the plan in the database. A serializable
transaction then runs the table DDL with `autocommit_before_ddl` disabled and
records the result. A separate transaction checks the visible table identity
and definition before publishing history. Changes to the reviewed revision or
target invalidate the plan.

If execution is interrupted, open a runner with the same database and schema.
A nil catalog suffices for recovery. `InspectClaim(ctx)` shows the token and
which action the database evidence permits. Use `Resume(ctx, token)` to
publish a verified result or `CancelClaim(ctx, token)` to release an
undispatched reservation. Neither action issues application DDL. If neither
action is available, inspect the physical table and the outstanding claim.

### Review a CockroachDB migration from the CLI or MCP

Select the native driver with a `cockroachdb://` URI. Include the database
in its path and the exact application schema in `gomigrate_schema`. For
example, `cockroachdb://migrator@db.example.com:26257/inventory?sslmode=verify-full&gomigrate_schema=billing`
selects the `billing` schema in `inventory`. Set `GOMIGRATE_DSN` to the
connection URI. Keep credentials out of command arguments.

```sh
gomigrate lint --driver cockroachdb --dir migrations
gomigrate bootstrap
gomigrate --dir migrations -o json up --sql
gomigrate --dir migrations up --expect-plan "$REVIEWED_UP_PLAN_ID"
gomigrate --dir migrations validate
```

`status` compares the catalog with the recorded history. `validate` also
checks each applied table's physical identity and definition. For rollback,
preview `down --sql` and pass its plan ID to `down --expect-plan`.
The MCP server accepts execution for the plan granted by the operator at
startup, for example `gomigrate mcp --approve-apply "$REVIEWED_UP_PLAN_ID"`.
Operators can run `inspect-claim`, then `resume --token TOKEN` or
`cancel-claim --token TOKEN` as permitted by the evidence.

## PostgreSQL driver compatibility

The CLI uses pgx v5. A Go application that already opens a `*sql.DB` with
`github.com/jackc/pgx/v4/stdlib.OpenDB` can pass that pool to
`migrate.New(db, "postgres", opts...)`. Apply, status and rollback were exercised
with pgx v4.18.3 on PostgreSQL 17. The failover suite uses v5. The upstream
maintainer ended v4 support on 1 July 2025. [pgx v4 support](https://github.com/jackc/pgx/tree/v4)

## SQLite driver selection

`sqlite` and its `sqlite3` alias use the pure-Go driver in the CLI. A build
with CGO enabled also accepts `--driver sqlite3-cgo` to use
`github.com/mattn/go-sqlite3`. Both enter the same SQLite migration engine
and use the same on-disk history and cross-process lock.

In a Go application using the CGO driver, import
`github.com/mattn/go-sqlite3`, open the pool with `sql.Open("sqlite3", dsn)`
and pass it to `migrate.New(db, "sqlite3-cgo", opts...)`. A CGO build
requires a C compiler. [Driver installation](https://github.com/mattn/go-sqlite3#installation)

### Encrypted SQLite files with SQLCipher

Use `--driver sqlcipher` with a local database file and supply its 256-bit
raw key as 64 hex digits in `GOMIGRATE_SQLCIPHER_KEY`. The SQLCipher build
uses the existing SQLite migration engine, file lock and target-bound plans.
Offline lint needs neither the key nor a database connection.

```sh
gomigrate --driver sqlcipher --dsn /data/app.db up --sql
gomigrate --driver sqlcipher --dsn /data/app.db up --expect-plan "$REVIEWED_PLAN_ID"
```

Build with `CGO_ENABLED=1` and `-tags libsqlite3,sqlite_omit_load_extension` against SQLCipher
Community 4.12 or later in the 4.x series. The C toolchain must resolve
the SQLite headers and the `-lsqlite3` link name to the SQLCipher SDK,
and the runtime loader must resolve the same library. The adapter checks
codec availability before opening the target and verifies encryption and
schema readability on each physical connection. A stock SQLite build refuses
the `sqlcipher` selector. [SQLCipher encryption status](https://www.zetetic.net/sqlcipher/sqlcipher-api/#cipher_status)

Go applications can call `sqlcipher.Open(ctx, path, hexKey)` and pass the
returned pool to `migrate.New(db, "sqlcipher", opts...)`. This opens an
encrypted file or creates a new one. Converting an existing plaintext
database and rotating its encryption key are separate operations.

## SQL Server

Use `sqlserver` as the dialect or a `sqlserver://` URL in `GOMIGRATE_DSN`. A library
caller opens its `*sql.DB` using the `sqlserver` driver registered by
`github.com/microsoft/go-mssqldb`. The CLI includes that driver and remains CGO-free.
Choose the target database with the URL's `database` parameter or the YAML
`database.name` field. The CLI enables TLS and verifies the server certificate by
default. Supply driver TLS options via the URL or `database.params`. A disposable
local fixture with a self-signed certificate can set `trustservercertificate=true`.

Each migration direction runs as a T-SQL batch by default. Put `GO` on its own
line to begin a new batch. A trailing `--` comment is allowed. `GO` inside a
quoted identifier, string, or block comment stays in the SQL. Use separate
batches when a statement such as `CREATE PROCEDURE` must be first in its batch.
`GO N` repetition and SQLCMD commands such as `:r` are outside the supported
script format. `StatementBegin`/`StatementEnd` can also set explicit batch
boundaries. The text dry run prints `GO` between batches and the JSON plan lists
the exact payload of each batch.

SQL Server 2022 is the conformance target. The migration login needs access to
the configured history schema and permission to create and modify history and
application objects there. An unqualified history table uses the login's default
schema. See [the SQL Server example](examples/sqlserver).

## Oracle Database

Use the `oracle` dialect or an `oracle://user:password@host:port/service` URL in
`GOMIGRATE_DSN`. The YAML `database.name` field identifies the Oracle service.
The CLI bundles Oracle's native-Go `oracledb` driver and uses password
authentication. The driver requires Go 1.26.9 and keeps the CLI CGO-free.
Library callers can register and open `oracledb` themselves through `database/sql`.
The driver is distributed under the [Universal Permissive License 1.0](https://github.com/oracle/go-oracledb/blob/v26.4.0/LICENSE.txt).

The CLI selects TCPS on port 2484 by default and requests certificate-chain and
server-identity verification. Set `wallet_location` or `ssl_server_cert_dn` as
needed through the URL or `database.params`. An isolated Oracle Free test instance
can use `protocol=tcp` to connect on port 1521. The conformance fixture uses
password authentication over TCP on a private network. It targets Oracle AI
Database 26ai Free and connects to the `FREEPDB1` service.

A history table with no explicit schema uses the session's initial current
schema. The tool folds ordinary configured identifiers to uppercase as Oracle
does for unquoted names. The migration user needs permission to create and
modify its history and application objects and an `EXECUTE` grant on
`SYS.DBMS_LOCK`. Oracle releases the migration lock when the physical session
ends. Use a driver configuration that fails the run on session loss.

Ordinary SQL uses semicolon separators. Wrap Oracle PL/SQL blocks and stored
routines in `-- +migrate StatementBegin` and `-- +migrate StatementEnd`. Keep the
final `END;` and omit the SQL*Plus slash command. Oracle `q'[...]'` and `nq'[...]'`
literals can contain semicolons and newlines. See [the Oracle example](examples/oracle).

## IBM Db2 LUW

Use the `db2` dialect or a `db2://user:password@host:port/database` URL in
`GOMIGRATE_DSN`. The CLI bundles the independent, MIT-licensed
[go-db2 driver](https://github.com/go-db2/go-db2) and remains CGO-free. Library
callers can register the `db2` driver and supply a `database/sql` pool. The
conformance target is IBM Db2 Community Edition 12.1.5.0 on Linux x86-64
with the default database collation.

The CLI enables certificate-verified TLS and defaults to port 50001. Provide
the instance's TLS listener port and `ssl_ca` if you use a private CA (`tls` and
`ssl_ca` can also be set in `database.params`). An isolated fixture can opt in to
unencrypted TCP with `tls=false&allow_plaintext_auth=true`. The CLI supports
username and password authentication.

Db2 history identifiers use uppercase names for ordinary unquoted identifiers.
An unqualified history table uses the initial current schema. The migration
login needs permission to create and modify its history and application objects
and `EXECUTE` on the `SYSIBMADM.DBMS_LOCK` module. Use Db2 LUW 12.1.3 or newer
with the Db2 native `DBMS_LOCK` module installed. Regular schema migrations run
in a transaction. Use `notransaction` for statements that cannot run in one.
Wrap Db2 SQL PL routines or compound statements in `StatementBegin` and
`StatementEnd`. Keep the semicolons inside the block and omit CLP terminators
such as `@`. See [the Db2 example](examples/db2).

## Safety model

The CLI and MCP server accept database migrations. A general-purpose shell
executor is outside this contract. A child process can change an external
system before the runner records completion. Retrying that command requires
an application-specific way to discover which effects already occurred.

- **Locking:** a cross-process lock scoped to the configured migration history.
  - PostgreSQL and MySQL: `pg_advisory_lock` / `GET_LOCK`, which the server releases if the process dies.
  - SQL Server: a session-owned `sp_getapplock` per database. Distinct history tables in the same database share that lock so aliases of a table under a case-insensitive or accent-insensitive collation cannot bypass it.
  - Oracle: an exclusive `DBMS_LOCK` session lock per schema and history table that survives Oracle DDL commits.
  - Db2: a numeric `SYSIBMADM.DBMS_LOCK` session lock derived from the schema and history table. Db2 keeps the lock across commits and releases it when the session ends. Histories that hash to the same ID serialize.
  - SQLite: a run-lifetime OS lock on `<database>.gomigrate-<history-table>.lock` beside the database file, with a fenced lease row. The containing directory must allow creation of that coordination file, and each migrator must be able to open it. Keep the file in place while any migrator might use it. In-memory SQLite databases coordinate within the process.
  - After a SQLite process exits, the OS lock is released and an abandoned lease can be reclaimed once it expires. Drain older versions before rolling out the SQLite lock change so all running migrators use the same coordination protocol.
  - Ten replicas can run `up` at boot, and each migration still runs exactly once.
- **One connection per run.**
  - All statements run on the lock's connection, so one-connection pools work.
  - If the session is lost, the run fails instead of continuing unprotected.
  - History writes use the schema selected before the run. SQL Server also qualifies them with the starting database, so `SET search_path` or `USE` in a migration cannot redirect history writes.
  - Session-lock connections are discarded afterwards, never returned to the pool.
- **Atomicity.**
  - PostgreSQL, SQLite, SQL Server and Db2 normally commit each migration with its history row. Mark SQL Server statements that require autocommit, such as `CREATE DATABASE`, with `notransaction`.
  - MySQL, Oracle, and migrations marked `notransaction` commit a dirty row first. Oracle DDL commits implicitly. A partial failure blocks further runs. Restore the schema by hand, then use `repair MIGRATION --clear-failed` if you undid the change, or `mark-applied VERSION` if you completed the versioned migration.
  - Run-level SQL callbacks (`beforeMigrate`, `afterMigrate`, `afterMigrateError`) run on the same session as the migrations, outside their transactions. Before the first callback runs, go-migrate commits a recovery marker. It clears the marker only after the whole run succeeds. An interrupted run can leave committed callback effects even if no migrations were pending. While the marker remains, `status` reports `callback_recovery_required` separately from migration rows, and `validate`, `up`, `down` and `redo` report that recovery is required. Successful runs can run the callbacks again on the next `up`.
- **Validation before execution:** drift, missing and out-of-order migrations, unknown targets, the baseline floor and irreversible rollbacks are all checked before any SQL runs.
- **Approval binds execution to the target:** CLI and MCP plan IDs cover the resolved database, history table, active schema or search path, and the exact plan (including callbacks and any automatic baseline). `--expect-plan` (CLI) and `plan_id` (MCP) check the approval under the migration lock before changing history or running migration SQL. Reissue IDs from older releases. Library callers can opt into the same check with `PlanWithID` or `PlanDownWithID` and `ExpectTargetPlan`; `PlanID` and `ExpectPlan` still check plan content only.
- **Approval scope:** IDs use metadata from the live session and the configured network route. A PostgreSQL restart requires a fresh plan. SQLite binds canonical file paths and ordered attachment names; it cannot detect a file replaced at the same path. Re-plan after replacing a file. In-memory or temporary SQLite targets cannot receive a target-bound ID.
- **Read-only means read-only:** `status`, `validate`, `lint` and dry runs never create tables.
- **No connection secrets in output:** DSNs and passwords never appear in errors or logs. Placeholder values do appear in `--sql` plans and SQL excerpts, as they are part of the SQL; do not put secrets in placeholders.

## Lint

`gomigrate lint` needs no database. Its findings, with the rule IDs:

| Severity | Rule IDs |
|---|---|
| error | `add-not-null-without-default`, `concurrently-in-transaction`, `sqlite-unsupported-alter` |
| warning | `index-not-concurrent`, `column-type-change`, `foreign-key-not-valid`, `check-not-valid`, `set-not-null`, `rename`, `drop-table`, `drop-schema`, `drop-column`, `truncate`, `unbounded-write`, `full-table-rewrite` |
| info | `missing-lock-timeout`, `irreversible` |

### QL file databases

Select `--driver ql` and pass a local **QL format 1** filename to `--dsn`.
Bootstrap creates a format 1 database. The adapter rejects format 2 before
opening its WAL. With QL v1.8.0 and modernc.org/file v1.1.4, killing the writer
after staging DDL and its receipt but before commit left a format 2 WAL that
the native engine could not reopen.
Each version has one `<version>_<description>.up.sql` that creates a table.
An optional matching `.down.sql` drops that exact table. Names are
case-sensitive. Use unquoted ASCII identifiers, QL scalar types, and optional
`NOT NULL` constraints. QL supplies the record ID.

```sql
-- 1_events.up.sql
CREATE TABLE Events (UserID int64 NOT NULL, Message string);
```

```sql
-- 1_events.down.sql
DROP TABLE Events;
```

```sh
gomigrate --driver ql --dsn ./app.ql bootstrap
gomigrate --driver ql --dsn ./app.ql --dir migrations up --sql
gomigrate --driver ql --dsn ./app.ql --dir migrations up --expect-plan "$REVIEWED_PLAN_ID"
gomigrate --driver ql --dsn ./app.ql receipt --plan-id "$REVIEWED_PLAN_ID"
```

Review one version per execution. The table change, ownership index and history
receipt commit together. To recover after an interrupted command, open the same
file, look up its plan ID with `receipt`, and generate a fresh plan. Down checks
the ownership index and table definition before dropping the table. This detects
a same-name replacement whose creator did not reproduce the ownership index.
Restrict direct access to the database and its journal to trusted writers.
Restoring an earlier copy at the same path can also restore previously approved
journal state. Discard outstanding approvals when restoring a backup.

In Go, parse the catalog with `ql.ParseCatalog(fsys)`. Use
`ql.Open(ctx, filename, catalog)` to allow creation or `ql.OpenExisting`
to require an existing database. Close independent application handles before
opening migration runners. Multiple runners in one process share a native
handle. Another process can open the file after the last runner closes it.
Use the same canonical filename for every native QL client. The engine owns
the file lock and its write-ahead log.
Keep both on a local filesystem that supports the engine's locking and sync
semantics. [QL package and file formats](https://pkg.go.dev/modernc.org/ql@v1.8.0)

### CrateDB table catalogs

Run `gomigrate --driver cratedb --dir migrations lint` to validate local
versioned pairs. Each Up file creates one table with a single-column primary
key. An optional Down file must drop that same table. For example,
`1_events.up.sql` can contain `CREATE TABLE events (id INTEGER PRIMARY KEY, message TEXT)`
and `1_events.down.sql` can contain `DROP TABLE events`. The Go entry point is
`cratedb.ParseCatalog(fsys)`.

For the CLI, set `GOMIGRATE_DSN` to a URI such as
`cratedb://db.example:5432/doc?gomigrate_schema=app&sslmode=verify-full`.
The database path selects the connection's default schema. The runner qualifies
its application and control tables with the explicit `gomigrate_schema`.
Run `gomigrate bootstrap` once. Review `gomigrate -o json up --dry-run`, then
run `gomigrate up --expect-plan <id>`. Each plan covers one statement. MCP
execution requires a matching operator startup grant for that plan and
direction. Operators can inspect an interrupted claim with `gomigrate inspect-claim`
and finalize a verified outcome with `gomigrate resume --token <token>`.

Go applications can use `cratedb.NewRunner(db, schema, catalog)` against an
isolated single-node target. Call `Initialize` once, inspect the SQL returned
by `Plan`, then pass its ID to `Execute` for that direction. The runner uses
a conditional write on the control document to reserve each operation. Its
single-shard control table requires `translog.durability=REQUEST` so the database
flushes the claim before acknowledging it. If the
connection breaks after dispatch, a fresh runner can use `InspectClaim` and
`Resume` with the recorded token. Recovery verifies the physical result before
updating history and never resends the DDL. An inconclusive result leaves the
claim pending. Recreating a table with the same SQL changes its storage ID
and blocks rollback of the replacement.

Use a pool pinned to one deployment, ensure the observer can prove absence
(currently a CrateDB superuser), and exclude independent schema and control-table
writers throughout execution and recovery. An interrupted first initialization
can leave an empty control table requiring operator inspection.

In Go, `cratedb.InspectTable(ctx, db, schema, table)` observes an existing
single-node CrateDB deployment. For an admitted ordinary table, the result
includes the primary-key constraint name, column definition and physical
storage ID. On CrateDB 6.5.0, dropping and recreating a table with identical
DDL preserved its definition and changed that storage ID. A restricted
reader can see an empty catalog result for an existing table. Treat
`Unknown` or an inspection error as inconclusive.

### rqlite table migrations

`gomigrate --driver rqlite --dir migrations lint` validates local table
migrations without a database connection. Each `<version>_<name>.up.sql`
creates one table with an integer or text primary key. Its optional matching
`.down.sql` drops that table. The same validation is available through MCP
`lint` and the Go API `rqlite.ParseCatalog(fsys)`.

In Go, `rqlite.NewClient(endpoint, httpClient)` opens a client for a specific endpoint.
`client.InspectTable(ctx, name)` requests a strong read of `main.sqlite_schema`
and returns the stored definition of a table or view. A successful result with
`Exists == false` means the name had no table or view at the time of that read.
An error leaves the result inconclusive. An identical definition can belong to
a replacement table.

#### Binding a rqlite deployment to its restore generation

The operator configures a stable deployment ID and a fresh 256-bit restore
generation (64 lowercase hex digits) outside the database backup.
`Client.Enroll(ctx, target)` creates the initial binding.
`Client.InspectBinding(ctx, target)` checks the configured generation against
the database. Keep the generation across application releases. Rotate it when
restoring the database, including a restore to the same address.

Before a restore, close migration write access on every route, stop old
executors and drain accepted writes. Keep access closed while restoring.
Read the restored binding and pass that exact snapshot and the new target to
`Client.Rebind`. Verify the new binding, configure the executors with the new
generation and reopen access. Generate a fresh random value for each restore,
including repeated restores of the same backup. The backup contains the old
binding, so an old executor could still match it before rotation. The deployment
pipeline controls this maintenance interval. The Go client and the CLI expose
these operator methods. Restrict direct access to the rqlite HTTP API to trusted
identities. Its SQL execute permission applies to the whole database.
[rqlite permissions](https://rqlite.io/docs/guides/security/)

Draining writes establishes when the restore can start. The backup determines
which committed changes survive it. A migration acknowledged after the backup
can disappear together with its receipt when that backup is restored. Reconcile
against the restored schema and history before approving a new plan. During
the interval before rotation, a plan created against that backup can still
match exactly. Keep migration ingress closed until the new binding is verified.

Bindings include the configured endpoint. Rebinding a copied coordinator at
a different endpoint is refused.

The CLI reads `GOMIGRATE_RQLITE_DEPLOYMENT_ID` and
`GOMIGRATE_RQLITE_RESTORE_GENERATION` from the operator environment. Set
`GOMIGRATE_DRIVER=rqlite` and `GOMIGRATE_DSN` to the HTTPS endpoint. Local
fixtures may use numeric-loopback HTTP. Optional HTTP Basic credentials belong
in `database.user` and `database.password`. Use the same endpoint spelling
throughout enrollment, planning and execution.

```sh
gomigrate rqlite-target enroll
gomigrate bootstrap
gomigrate up --sql
gomigrate up --expect-plan "$REVIEWED_UP_PLAN_ID"
gomigrate receipt --plan-id "$REVIEWED_UP_PLAN_ID"
```

For an MCP apply, start `gomigrate mcp --approve-apply "$REVIEWED_UP_PLAN_ID"`.
The grant is consumed on the first matching execution attempt. After restoring a
backup, set the externally supplied generation to its new value, then review
and apply the rotation while writers are drained:

```sh
gomigrate rqlite-target rebind --from-generation "$BACKUP_GENERATION"
gomigrate rqlite-target rebind --from-generation "$BACKUP_GENERATION" --expect-plan "$REVIEWED_REBIND_PLAN_ID"
gomigrate rqlite-target inspect
```

If the rebind response is lost, inspect the new binding before retrying.
Enrollment, rebind and journal bootstrap are operator-only commands. The CLI
and MCP default to preserving the authored table. Pass the persistent flag
`--rqlite-marked-ownership` before reviewing a marked installation and use it
again for execution and any automatic rollback.

#### Executing a reviewed rqlite migration in Go

Construct a runner with `rqlite.NewRunner(client, target, catalog)`. Call
`Initialize` explicitly on the enrolled database, then use `Plan(ctx, migrate.Up)`
to review the next change. Pass its ID to `Execute(ctx, migrate.Up, approvedID)`.
The write transaction checks the target generation, journal state and table
evidence before applying the DDL and recording the change. A stale approval
requires a new review. After an ambiguous commit response, look up the
approved ID using `Receipt`. A missing receipt alone cannot establish that a
request still in flight will fail.

The default mode preserves the table definition and refuses automatic drops.
To opt in to automatic rollback, construct the runner with
`rqlite.RunnerOptions{MarkedOwnership: true}` before planning the installation.
The reviewed CREATE then includes an ownership marker. Copying the marker
and the complete definition into a replacement table can reproduce the same
evidence. Restrict DDL access where automatic rollback is enabled. Rollback
also refuses a table with a user-created index or incoming foreign key, and
refuses schemas containing views or triggers. These checks run again inside
the write transaction.

### Amazon Redshift

Run `gomigrate lint --driver redshift --dir migrations` to review Redshift SQL offline.
The profile checks top-level statements in Up migrations and migrate callbacks.
Transaction findings use the migration's declared mode. Manual transaction flow
in a `notransaction` script and SQL inside procedure bodies fall outside this analysis.
The v1.2.0 release includes an experimental native runner for paired table
migrations. Its managed Redshift conformance gate is required before production
use. Broad SQL scripts can still be linted offline.

Configure `--driver redshift` and a `redshift://` DSN with the database,
verified TLS, `gomigrate_schema`, the expected `gomigrate_namespace` UUID and
an operator-supplied `gomigrate_generation` (64 lowercase hexadecimal digits).
Store the generation outside database backups. Use an application schema
dedicated to the migration role. The runner requires case-sensitive database
collation and `enable_case_sensitive_identifier` off. Run `bootstrap` once,
review `up --sql` and execute with `up --expect-plan ID`. In Go, pass a
verified TLS pool, the expected `redshift.Target` and the result of
`redshift.ParseCatalog` to `redshift.NewRunner`.

Each version contains one ordinary scalar `CREATE TABLE` in
`version_description.up.sql` and an optional matching `DROP TABLE` in
`version_description.down.sql`. The runner commits the table change,
ownership evidence and a receipt in one transaction. After a lost commit
response, inspect `receipt --plan-id ID`. A matching receipt proves commit.
An absent receipt leaves the outcome unresolved.

Rollback also checks for attached row-level security and masking policies
while holding the table lock. It requires visibility into both policy views
and refuses to drop a table with an attached policy.

For a same-namespace restore, close migration admission, drain active writers
and keep the restored endpoint isolated. Set a fresh external generation.
Review `redshift-rebind --from-generation OLD` and repeat it with
`--expect-plan ID` before reopening admission. Restrict edits to migration
control tables and ownership comments to the operator role.

| Statement | Finding |
|---|---|
| `TRUNCATE` in a transactional migration | `redshift-truncate-commit` (error). Redshift commits the enclosing transaction, including earlier writes. |
| `ALTER TABLE target APPEND FROM source` | `redshift-append-data-move` (warning). Success moves the rows and empties the source. In a transaction block, `redshift-append-in-transaction` is an error. |
| `VACUUM` in a transactional migration | `redshift-vacuum-in-transaction` (error). Redshift requires this command to run outside a transaction block. |

[AWS TRUNCATE](https://docs.aws.amazon.com/redshift/latest/dg/r_TRUNCATE.html) · [AWS ALTER TABLE APPEND](https://docs.aws.amazon.com/redshift/latest/dg/r_ALTER_TABLE_APPEND.html) · [AWS VACUUM](https://docs.aws.amazon.com/redshift/latest/dg/r_VACUUM_command.html)

### Firebird

Run `gomigrate lint --driver firebird --dir migrations` to inspect Firebird
5 SQL files offline. The same analysis is available through `migrate.Lint`
and the MCP `lint` tool. A `firebird-recreate-table` finding identifies a
statement that can delete existing rows by dropping and recreating a table.
The finding reports the source file and statement number. The linter also flags
autonomous transactions because their writes can survive a rollback of the
outer migration. [Firebird 5 language reference](https://firebirdsql.org/file/documentation/html/en/refdocs/fblangref50/firebird-50-language-reference.html#fblangref50-ddl-tbl-recreate)

Use go-migrate's `StatementBegin` and `StatementEnd` directives around a
procedural statement with internal semicolons. The `SET TERM` command belongs
to the Firebird `isql` client. Alternative quoted strings can span lines. Use
a single-byte delimiter other than a newline for these strings.

Go callers can use `firebird.ParseCatalog(fsys)` to compile versioned table
definitions. Each `<version>_<name>.up.sql` creates one table with a
single-column primary key. An optional `.down.sql` drops that same table.
The compiler accepts `SMALLINT`, `INTEGER`, `BIGINT`, `BOOLEAN`, `DATE`, `TIME`
and `TIMESTAMP`. It folds unquoted names to uppercase and preserves quoted
case, so `events` and `"EVENTS"` identify the same table, while `"events"`
identifies another table. `catalog.Statement(version, migrate.Up)` returns
the typed statement. Its `SQL()` method renders the SQL covered by the Up
checksum.

The native Go runner applies one approved version per transaction on Firebird
5, SQL dialect 3, through a UTF8 connection. Give it a `*sql.DB` for the
writable database and the compiled catalog. An operator calls
`runner.Initialize(ctx)` to provision two control tables. Reserve
`GOMIGRATE_FB_CONTROL` and `GOMIGRATE_FB_HISTORY` for the runner.

For the CLI, set `GOMIGRATE_DSN` to a Firebird URI that selects your database.
The CLI requires Srp256 authentication and encrypted transport. It runs
one table migration per approval.

```sh
gomigrate --driver firebird bootstrap
gomigrate --driver firebird up --sql
gomigrate --driver firebird up --expect-plan "$APPROVED_UP_PLAN_ID"
gomigrate --driver firebird receipt --plan-id "$APPROVED_UP_PLAN_ID" -o json
```

`status` reports the catalog and committed history. `validate` also checks
each applied table's identity and definition and checks that the next table
to create is absent. `receipt` works without the migration files. For MCP
execution the operator starts the server with `--approve-apply` or
`--approve-rollback` and the reviewed plan ID. Each grant permits one attempt.

```go
runner, err := firebird.NewRunner(db, catalog)
if err != nil {
    return err
}
plan, err := runner.Plan(ctx, migrate.Up)
if err != nil || plan.Version == "" {
    return err
}
// The operator reviews plan.SQL and the target, and supplies approvedID.
_, err = runner.Execute(ctx, migrate.Up, approvedID)
return err
```

The runner locks the journal row, checks the approval, and commits the table
change and its receipt together. Down needs `SELECT` and `DROP` privileges
on the table. It references the table without fetching application rows and
checks its physical identity and definition before dropping it. Down uses a
Firebird `SNAPSHOT TABLE STABILITY` transaction. Other schema changes may wait
until that transaction ends. When the driver reports a conflict while acquiring
the journal lock, `firebird.ErrCoordinatorBusy` means the attempt stopped
before dispatch. Generate a fresh plan after the competing run finishes.
Database-wide DDL
triggers can dispatch external work or commit autonomous writes independently.
A lost commit reply returns `migrate.ErrCommitOutcomeUnknown`. On reconnect, call
`runner.Receipt(ctx, approvedID)` to look up the committed operation, including
after a subsequent rollback. An absent receipt describes that read snapshot.
A fresh execution checks the plan under the same database lock. A backup
restore or physical database replacement requires a new assessment of the
target and the recorded table identities.

### Lint behavior

- Rules know the dialect.
- `ALTER TABLE` is split into its actions, so `ADD a int DEFAULT 0, ADD b int NOT NULL` is judged per column.
- Serial, identity and generated columns count as defaulted; quoted and schema-qualified names are matched.
- They ignore text inside strings and comments.
- They skip tables created in the same migration.
- `-o github` turns findings into pull-request annotations.
- `--fail-on error|warning|info|never` exits with code 3.

## AI agents (MCP)

```bash
claude mcp add gomigrate -- gomigrate mcp
```

- **Read-only tools:** `status`, `validate`, `plan` (with SQL) and `lint`.
- **`create_migration`:** writes a migration file and validates and lints it. Use the typed `no_transaction` and `sequential` inputs. Embedded `-- +migrate` and `-- +goose` directives are rejected.

By default, `apply` and `rollback` can preview a plan. In the operator's
trusted environment, preview the intended change against the intended
database (for example, `gomigrate -o json up --sql`). Review the SQL, callbacks
and destination, then pass that preview's `plan_id` to a new MCP server using
the same configuration and the corresponding operation:

```sh
gomigrate mcp --approve-apply "$REVIEWED_PLAN_ID"
gomigrate mcp --approve-rollback "$REVIEWED_ROLLBACK_PLAN_ID"
```

The client must supply `confirm: true` and the matching `plan_id`. A matching
request consumes the grant before it opens a database connection, even if the
attempt fails or is cancelled. The runner also checks the current target and
plan under the migration lock. Overriding lint errors requires both the
operator's `--allow-lint-errors` on an apply grant and the client's
`allow_lint_errors: true`.

The launcher controls who can grant approval. Keep its configuration and
database credentials outside the agent's control and record the review there
if you need an audit of the approver. Each process start issues a new grant,
so use a one-shot launch for execution. Keep the persistent planning server
free of approval flags. After an interrupted attempt, inspect the database and
review a fresh plan before launching again.

## CI/CD

```yaml
# Pull requests: annotate risky SQL, fail on errors
- uses: go-gen-ecosystem/go-migrate@v1.2.0
  with: { command: lint, driver: postgres }

# Deploy: show the plan, then apply exactly that plan
- uses: go-gen-ecosystem/go-migrate@v1.2.0
  with: { command: up --sql, dsn: "${{ secrets.DATABASE_URL }}" }
- uses: go-gen-ecosystem/go-migrate@v1.2.0
  with: { command: "up --expect-plan ${{ vars.APPROVED_PLAN_ID }}", dsn: "${{ secrets.DATABASE_URL }}" }
```

- **JSON envelope:** every command accepts `-o json` and prints one envelope, `{ok, command, data | error{code, codes, message}}`. A run that fails part-way still reports what it applied in `data`.
- **Exit codes:**

| Code | Meaning |
|---|---|
| `0` | ok |
| `1` | error |
| `2` | pending migrations (`status --fail-on-pending`) |
| `3` | lint findings at the `--fail-on` level |

- **Container image:** `docker build -t gomigrate .` produces a 27 MB distroless image.

## Configuration

`.gomigrate.yaml`, where values may use `${ENV}` or `${ENV:-default}`:

```yaml
database:
  driver: postgres            # inferred from the DSN when omitted
  dsn: ${DATABASE_URL}        # or host, port, name, user, password, sslmode, params
migrations:
  dir: migrations
  table: gomigrate_history    # or schema.table
  lock_timeout: 5m
  contexts: [prod]
  placeholders: { owner: app_owner }
  baseline_on_migrate: ""     # e.g. "5" to adopt an existing schema
  allow_out_of_order: false
  allow_missing: false
```

Settings are applied in this order of precedence:

1. flags;
2. `GOMIGRATE_DSN` / `GOMIGRATE_DRIVER`;
3. `DATABASE_URL`;
4. the config file;
5. defaults.

Additional rules:

- A DSN that overrides the file brings its own driver.
- An explicit `--config` must exist, and `DATABASE_URL` never retargets it.
- Prefer the environment over `--dsn` for credentials, because command lines are visible to other processes.

## Commands

| Command | Purpose |
|---|---|
| `init` | write a config and `migrations/` |
| `create NAME [--seq] [--pair]` | create a migration |
| `bootstrap` | initialize the selected native adapter's migration history |
| `receipt --plan-id ID` | inspect completion evidence on ClickHouse Cloud, Firebird, QL, Redshift or rqlite |
| `inspect-claim`, `resume`, `cancel-claim` | inspect or recover interrupted work where the adapter supports that operation |
| `inspect-ddl --cluster NAME --entry ENTRY` | check a self-managed ClickHouse distributed DDL queue entry |
| `rqlite-target`, `redshift-rebind` | manage the binding between a deployment and its restore generation |
| `lint [--fail-on LEVEL]` | static risk analysis |
| `up [--to V] [--dry-run \| --sql] [--expect-plan ID]` | apply pending migrations |
| `down [--steps N \| --to V \| --to-tag T \| --all] [--dry-run \| --sql] [--expect-plan ID]` | roll back |
| `redo` | roll back and re-apply the last migration |
| `status [--fail-on-pending]` | show state; doubles as a CI gate |
| `validate` | check drift, missing, out-of-order and failed migrations, and callback recovery |
| `repair MIGRATION (--clear-failed \| --accept-checksum) [--dry-run]` | preview or change one history row |
| `mark-applied V` | record V as applied without running it |
| `baseline --version V` | adopt an existing database |
| `tag NAME` | tag the current version |
| `mcp` | serve AI agents over the Model Context Protocol |

`repair 42 --clear-failed` removes version 42's failed history row after you
undo its partial changes. For a failed repeatable, pass the label from
`status`, for example `repair 'R__refresh views' --clear-failed`.
For run-level callbacks, inspect which effects committed and reconcile them
so that it is safe to run the callbacks again. Preview the marker removal
with `repair C:run-callbacks --clear-failed --dry-run`, then omit `--dry-run`
to remove only that marker. Repair any failed migrations separately. After
a connection loss during finalization, check `status` and callback effects
before retrying: the database may already have committed the marker removal.
`repair 42 --accept-checksum` accepts drift for version 42 only; prefer
restoring the applied file and writing a new migration. Changed repeatables
run again on `up` rather than accepting a checksum through repair.
Add `--dry-run` to preview the selected row and, for checksum changes, compare
its stored and proposed checksums. Repair rechecks the selected row under the
migration lock and updates history in a transaction. It runs no migration SQL.

Global flags:

| Purpose | Flags |
|---|---|
| Connection | `--config`, `--dsn`, `--driver` |
| Migration source | Choose one of the selectors in [Migration sources](#migration-sources). |
| Migration options | `--table`, `--context`, `--label`, `--placeholder`, `--baseline-on-migrate` |
| Output | `-o text\|json` |
| Logging | `--log-level`, `--log-format` |

## Development

```bash
make check             # lint + tests + govulncheck
make test-race         # race detector (needs cgo)
make test-integration  # conformance on real PostgreSQL 17 and MySQL 8.4 (Docker)
make bench             # benchmarks; see also benchmarks/compare
```

To include SQL Server in the normal suite, set `GOMIGRATE_TEST_SQLSERVER_DSN`
to an isolated test instance with permission to create and drop disposable
databases, then run `go test ./...`. Set `GOMIGRATE_TEST_SQLSERVER_SELF_SIGNED=1`
for a self-signed fixture to also verify the default certificate rejection.
Repository owners can enable the SQL Server Developer Edition CI job by setting
`GOMIGRATE_CI_SQLSERVER_ACCEPT_EULA` to `Y` after accepting Microsoft's license
terms for that CI service.

Set `GOMIGRATE_TEST_ORACLE_DSN` to include Oracle in `go test ./...`. Use an
isolated Oracle Database Free PDB with a fixture administrator that can create
and drop disposable users and grant `EXECUTE` on `SYS.DBMS_LOCK`. Test users
receive only the schema privileges needed by the suite and are dropped after
each case.

Set `GOMIGRATE_TEST_DB2_DSN` to an isolated Db2 fixture administrator URL that
can create and drop temporary schemas and flush the fixture's dynamic package
cache. The fixture needs the `SYSTOOLSPACE` tablespace for
`SYSPROC.ADMIN_DROP_SCHEMA`. Set `GOMIGRATE_TEST_DB2_APP_DSN` to
the low-privilege migration user's URL on the same database. To also run the TLS
rejection checks, use a fixture certificate signed by its own CA and set
`GOMIGRATE_TEST_DB2_TLS_MISMATCH_HOST` to an alias that resolves to the fixture
and is absent from its certificate.

Licensed under [Apache-2.0](LICENSE).

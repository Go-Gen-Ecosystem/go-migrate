# Migration examples

Choose a directory from the [database support table](../README.md#database-support-in-v120).
Each directory is a complete catalog. Pass just that directory to `--dir`.

## Try the SQL example with SQLite

From the repository root, set `DEMO_DB` to a new database file in a disposable
directory. The catalog creates users and posts, then builds a repeatable view.

```sh
gomigrate --driver sqlite --dir examples/migrations lint
gomigrate --driver sqlite --dsn "$DEMO_DB" --dir examples/migrations up --sql
```

After reviewing the SQL, copy the displayed plan ID into `REVIEWED_PLAN_ID`.

```sh
gomigrate --driver sqlite --dsn "$DEMO_DB" --dir examples/migrations up --expect-plan "$REVIEWED_PLAN_ID"
gomigrate --driver sqlite --dsn "$DEMO_DB" --dir examples/migrations status
```

## Try a native catalog offline

These commands read the migration files without contacting a database.

```sh
gomigrate --driver neo4j --dir examples/neo4j lint
gomigrate --driver clickhouse --cluster analytics --dir examples/clickhouse lint
gomigrate --driver spanner --dir examples/spanner lint
```

The Neo4j example creates a uniqueness constraint on `Person.email`. The
self-managed ClickHouse example names the `analytics` cluster in its DDL.
The [ClickHouse Cloud example](clickhouse-cloud) uses the service's Shared
database and contains only an Up migration. The Spanner example defines a
GoogleSQL table with a composite primary key. For an online plan, follow the
linked driver's bootstrap and approval instructions in the support table.

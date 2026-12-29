# ADR-092: One shared package gives a test its own PostgreSQL schema

Date: 2026-12-29

## Status

Accepted

## Context

The database tests of Inventory, Catalog, Access and Commerce each run in a PostgreSQL schema of their own. The code that
creates and drops that schema was copied into 25 files, about 25 lines each time. The copies had started to differ: most
ignored an error of the drop, and most waited for it with no limit.

## Possible Solutions

- **Option 1: one small shared package for the schema only.**
    - Pros:
        - One copy. A test can still run its migrations, or stop at an old one.
    - Cons:
        - A package that only tests import is in the shared module.
- **Option 2: one helper in each service.**
    - Pros:
        - No new shared package.
    - Cons:
        - Four copies stay, and test files of different packages in one service still need a non-test package for it.
- **Option 3: one database for each test, from a template.**
    - Pros:
        - Isolates more than a schema does, and avoids the migration of each test.
    - Cons:
        - It needs the right to create databases, and it changes how each suite connects.

## Decision

**We adopt Option 1**, in `shared/go/pgtest`.

- `Schema` creates an empty schema in the database that an environment variable names, and returns a URL with that schema
  as the search path. `Open` opens a pool on a URL. `Migrated` does both and runs the migrations of the service.
- A test is skipped when the variable is not set, as before.
- The pool closes first, then the schema is dropped. A drop that fails, or that waits for more than 30 seconds, now fails
  the test. It means that the test left a transaction open.
- The package does not import a database driver. The test imports pgx, as before. For this reason the test of the package
  against PostgreSQL is in Inventory (`internal/store/pgtest_smoke_test.go`).
- A new database test uses this package. It does not create a schema itself.

## Consequences

- **Positive:**
    - About 600 lines less in the tests, and one place to change.
- **Neutral:**
    - A test that makes many schemas in a loop closes each pool in the loop. The schemas are dropped at the end of the
      test.
- **Not changed:**
    - Commerce and Payments packages that share one database for all their tests keep it. `scripts/smoke.sh` creates those
      databases, some tests stop at an old migration, and the script reads one of the databases after the tests.
    - The one Access test that needs a separate database keeps its own code.
- **Revisit when:** the migrations of each test take a large part of the gate. Then compare Option 3.

## References

- [ADR-007](./ADR-007-postgres-nats.md) (a database for each service) ·
  [ADR-035](./ADR-035-go-module-dependency-declarations.md) (the Go modules)

# 019: ORM: JSON predicates

- **Status:** done
- **Track:** Data
- **Effort:** M
- **Depends on:** none
- **Rules:** [README](README.md)

## Problem

`orm.JSON[T]` stores a document, but filtering by a field in it needs raw SQL for each database.

## Today

`docs/database.md` lists it as missing; `database.CapabilitiesOf` describes each dialect.

## Design

```go
orm.QueryOf[Job](db).WhereJSON("options", "language", "=", "pt")
orm.QueryOf[Job](db).WhereJSONContains("options", "tags", "audio")
```

- The column is checked against the model, as in every other method. The path is split and bound as a parameter, or quoted by one function that is tested against injection.
- One method, one SQL fragment, visible in `Query.SQL()`.
- Defined semantics for a missing key, JSON `null`, numbers and booleans, equal on the three dialects. What a dialect cannot do fails with an error.

## Acceptance

- Cases in `database/dbtest` for the three dialects.
- A `TestSecurity_*` test with hostile paths and values.
- The docs show the index to create on each database.

## Decisions

- API: `WhereJSON(col, path, [op,] value)` with the two-argument form meaning `=`, `WhereJSONContains(col, path, value)`, and their `OrWhere*` twins.
- Path keys are allow-listed and written as quoted literals, not bound: an expression index only serves a path that is part of the statement.
- Types are strict; a missing key, JSON `null` and a `NULL` column are one case; `!=` needs a present value.
- Refused: `LIKE` (case rules differ between dialects), array positions, objects and arrays as values, `time.Time`, encrypted columns.
- SQLite and Turso ran the `database/dbtest` cases. PostgreSQL, MySQL and MariaDB run them in CI only (no Docker on the machine that wrote them), and their index statements are from the official documentation.

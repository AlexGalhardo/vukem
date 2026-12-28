# 019: ORM: JSON predicates

- **Status:** todo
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

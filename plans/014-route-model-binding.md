# 014: Route model binding

- **Status:** done
- **Track:** Core
- **Effort:** S-M
- **Depends on:** none
- **Rules:** [README](README.md)

## Problem

Most handlers begin with the same lines: read the parameter, find the row, map "not found" to 404 (`find` in the landing example).

## Today

`c.ParamInt` and `c.Param` in `web`, `orm.QueryOf[T](ex).Find`. `orm.ErrNotFound` already answers 404. Neither package imports the other.

## Design

An explicit generic call, not a hidden lookup by the router:

```go
post, err := orm.FromParam[models.Post](c, db, "post")
post, err := orm.FromParam(c, orm.QueryOf[models.Post](db).Where("published", true), "slug", orm.ByColumn("slug"))
```

- Decide the package first: `orm` must not import `web`. A small interface with `Param(name) string` and `Context()` is enough.
- The caller passes the executor and may pass a scoped query, so tenancy and ownership stay visible.
- A value that does not fit the key type (integer, UUID, ULID) is 404 and never reaches the database.

## Acceptance

- Works with composite keys or refuses them clearly.
- A `TestSecurity_*` test shows that a scoped query never returns a row of another tenant.

## Result

Added `orm.ParamReader`, `orm.BindOption`, `orm.ByColumn`, `orm.AsULID`, `orm.FromParam[T]` and `orm.Query[T].FromParam`, plus the `orm:"ulid"` struct tag.

- `orm.FromParam[T](c, ex, name, opts...)` handles direct executor lookups, and `Query[T].FromParam(c, name, opts...)` handles scoped queries (Go type unions do not allow interfaces with methods such as `database.Executor`, and a method on `Query[T]` composes cleanly with `Where`, `Scope`, `With`, `WithTrashed` and `LockForUpdate`).
- `*web.Ctx` satisfies `orm.ParamReader` directly (`Context()` and `Param(name) string`), keeping `orm` completely free of `web`.
- Malformed or empty values (non-integers, overflows, bad `encoding.TextUnmarshaler` such as `uuid.UUID`, and invalid ULIDs via `orm:"ulid"` or `orm.AsULID()`) return `orm.ErrNotFound` without querying the database.
- Composite primary keys are refused via `singleKey("FromParam")` unless `orm.ByColumn` names a single column; `OR` conditions on scoped queries are parenthesized via `grouped()`.
- `TestSecurity_A01_FromParamScopedQueryIsolatesTenants` verifies tenant isolation end-to-end through `router.Router` and `*web.Ctx`.

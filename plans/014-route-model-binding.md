# 014: Route model binding

- **Status:** todo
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

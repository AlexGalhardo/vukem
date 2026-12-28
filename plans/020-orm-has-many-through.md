# 020: ORM: has-many-through relations

- **Status:** done
- **Track:** Data
- **Effort:** M
- **Depends on:** none
- **Rules:** [README](README.md)

## Problem

A country with posts through its users needs two queries and a manual join in memory.

## Today

`orm/relation.go` has `BelongsTo`, `HasOne`, `HasMany` and `ManyToMany`; `docs/database.md` lists this one as missing.

## Design

`orm.HasManyThrough[T, Through]` (and `HasOneThrough` if it comes at no cost), with keys in the `orm` tag as in the other relations.

- Eager loading in one extra query with a join, never one per row. No lazy loading.
- Works with `With`, `WithWhere`, `WithCount`, `WhereHas` and nested loading, or fails with a clear error where it does not.
- Soft-deleted intermediate rows are excluded, as documented.
- Mistakes in the tag fail when the model is checked, not in production.

## Acceptance

- Cases in `database/dbtest`, with composite and UUID keys either supported or refused.
- `vukem.WithModels` and the generated column references know the relation.

## Decisions

- `HasOneThrough` shipped too: it came at no cost.
- Tags are `fk` (column on `Through`) and `through_fk` (column on `T`).
- The model in between enters the statement as a derived table of the two keys, without its trashed rows. `WithTrashed` never reaches them.
- UUID keys are supported; a composite `Through` panics when the model is checked, and a composite owner is an error at load, as for `HasMany`.
- `JoinRelation` is supported. `Attach`, `Detach` and `Sync` refuse.
- `vukem.WithModels` lists the relation in `ModelInfo.Relations`; `codegen:models` writes column references only, for every kind of relation, so it needed no change.
- `openapi` documents the two types as the value they marshal.
- SQLite and Turso ran the `database/dbtest` cases; PostgreSQL, MySQL and MariaDB run them in CI only.

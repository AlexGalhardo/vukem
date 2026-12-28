# 020: ORM: has-many-through relations

- **Status:** todo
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

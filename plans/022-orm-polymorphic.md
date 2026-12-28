# 022: ORM: polymorphic relations

- **Status:** done
- **Track:** Data
- **Effort:** L
- **Depends on:** 020
- **Rules:** [README](README.md)

## Problem

Comments or files that belong to several kinds of model need one nullable key per kind, or raw SQL.

## Tension

The ORM promises typed results and validated names. A `morph_to` returns one of several types and has no foreign key in the database. The comparison document suggested waiting; the owner asked for every item.

## Design

Begin with the typed side, which breaks no principle:

- `orm.MorphMany[T]` and `orm.MorphOne[T]` on the parent, with the type and id columns in the tag;
- an explicit, stable type name registered by the model, never the Go type name, so a rename does not break stored rows;
- the inverse as a typed call for one kind (`orm.MorphParent[Post](ctx, db, comment)`) or a load by registered kinds that returns an interface.

Write the decision in `docs/brainstorming.md` before the code. If the inverse needs reflection that breaks the principles, ship the parent side and stop there.

## Acceptance

- An unknown type name in a row is an error, not a skipped row.
- Works with `With`, `WithCount` and `WhereHas` on the parent side, on the three dialects.
- The docs say what is lost without a foreign key, and show the alternative with nullable keys.

## Detailed design (2026-12-28, nothing written yet)

- `MorphMany` and `MorphOne` on the shared loader of `orm/eager.go`, with the tags `type:` and `fk:`.
- The stable name comes from `MorphName() string` on the parent, never from the Go type name.
- The inverse is typed only, `orm.MorphParent[P]`, and fails when the type of the row does not match. No registry and no interface.
- Refuse `JoinRelation`. Update the prefixes in `openapi/schema.go`. Record the decision in `docs/brainstorming.md` before the code.

## Result

Recorded the design decision in `docs/brainstorming.md` and implemented `orm.MorphMany[T]`, `orm.MorphOne[T]`, `orm.Morpher` (`MorphName() string`), and typed inverse `orm.MorphParent[P]` (with `orm.MorphRelation`, `orm.MorphColumns`, and fail-closed `orm.ErrMorphType`) on the shared eager loader in `orm/eager.go`. Supports `With`, nested `With`, `WithWhere` (including `LimitPer` on `MorphMany`), `WithCount` (on `MorphMany`), `WhereHas`, and `WhereDoesntHave`; refuses `JoinRelation`/`LeftJoinRelation`; unwraps `MorphOne`/`MorphMany` in `openapi/schema.go`; and adds multi-dialect conformance tests in `database/dbtest/morph.go`. Documented the missing-FK trade-offs and nullable-FK alternative in `docs/database.md` and `site/content/docs/database/relations.mdx`.

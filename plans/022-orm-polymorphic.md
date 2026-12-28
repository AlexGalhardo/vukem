# 022: ORM: polymorphic relations

- **Status:** todo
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

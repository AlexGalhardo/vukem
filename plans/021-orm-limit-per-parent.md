# 021: ORM: a limit per parent in eager loading

- **Status:** done
- **Track:** Data
- **Effort:** M
- **Depends on:** none
- **Rules:** [README](README.md)

## Problem

"The last three comments of each post" loads every comment. `Limit` inside `WithWhere` would apply to all the parents together.

## Design

`LimitPer(n)` on the query of `WithWhere`, with a window function (`ROW_NUMBER() OVER (PARTITION BY fk ORDER BY ...)`).

- It needs an explicit order; without one it is an error, because "the last three" has no meaning.
- Outside an eager load it is an error, in the spirit of "writes say what they write".
- Supported for has-many and many-to-many, then has-many-through.
- A capability of the dialect covers versions without window functions.

## Acceptance

- One statement per relation, checked in the test.
- Ties are resolved by the primary key, so the result is stable on the three dialects.

## Decisions

- `LimitPer` fails at once on any query but the one `WithWhere` passes to its function, so no terminal method has to remember to refuse it.
- One `ROW_NUMBER()` statement per relation. A many-to-many relation joins the pivot as a derived table and takes one statement instead of two.
- Ties are broken by every primary key column, ascending.
- The dialect capability is `database.Capabilities.WindowFunctions`, false by default.
- Has-many-through gets it with plan 020.
- SQLite and Turso ran the `database/dbtest` cases; PostgreSQL, MySQL and MariaDB run them in CI only.

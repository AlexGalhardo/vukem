# 010: Cache: `Flexible`, stale while revalidate

- **Status:** done
- **Track:** Core
- **Effort:** S
- **Depends on:** none
- **Rules:** [README](README.md)

## Problem

With `Remember`, one request pays for the whole recomputation each time the value expires.

## Today

`cache.Remember` (`cache/cache.go`) joins concurrent calls in one process. A `Store` keeps bytes with a TTL and no age.

## Design

```go
n, err := cache.Flexible(ctx, c, "posts:count", 5*time.Minute, 10*time.Minute, countPosts)
```

- Fresh: returned. Stale: returned at once and refreshed in the background by one caller. Absent: computed, as in `Remember`.
- Its own key space with the age inside the value, so what `Remember` wrote keeps its format.
- One refresh per process through the existing flight map; across processes, a short lock with `Add`.
- The refresh context keeps the values and drops the cancellation, has a timeout and is drained at shutdown.
- A failed refresh is logged and the stale value remains until it expires.

## Acceptance

- One refresh under many concurrent readers.
- Shutdown waits for the refresh or cancels it within the limit; panics are recovered.
- `fresh` greater than `stale` is an error.

## What was built

`cache.Flexible(ctx, c, key, fresh, stale, fn, opts...)` with `cache.RefreshTimeout`, `Cache.SetLogger` and `Cache.Shutdown`. Decisions:

- Entries are stored under `<key>:~flexible` as the value plus the time it was computed. A suffix, so `ForgetPrefix` covers them without a change; `Forget` now deletes both keys.
- A refresh writes only if the entry it read is still there (or expired by age while it computed), so a `Forget` or a newer write is not undone.
- A caller that finds no value joins the refresh in flight through the same flight map as `Remember`; when that refresh was left to another server, it computes the value itself.
- `app.Shutdown` drains the refreshes in a phase of its own before every hook: hooks run in reverse registration order, and a database opened after the cache would otherwise close first.
- `stale` must be positive: "no expiry" has no meaning here.
- Clock skew between servers moves the fresh boundary by the same amount.

# Tooling

Formatting, linting, hooks, commit conventions, changelog, releases and CI. Decisions `Q3`–`Q11` and `P3`/`P4` in [brainstorming.md](brainstorming.md).

## Required tools

| Tool | Version | Install (Windows) | Install (macOS/Linux) |
| --- | --- | --- | --- |
| Go | ≥ 1.27 | `winget install GoLang.Go` | go.dev/dl |
| golangci-lint | v2.x | `winget install GolangCI.golangci-lint` | `brew install golangci-lint` |
| Task | v3 | `winget install Task.Task` or `go install github.com/go-task/task/v3/cmd/task@latest` | `brew install go-task` |
| lefthook | v2 | `winget install evilmartians.lefthook` | `brew install lefthook` |
| git-cliff | latest | `winget install orhun.git-cliff` | `brew install git-cliff` |
| Node.js | ≥ 22 (CI uses 24) | `winget install OpenJS.NodeJS` | — (markdownlint and the docs site) |

`task setup` installs remaining Go-based tools and the git hooks.

## Editor settings

`.editorconfig`: tabs (width 4) for `*.go`, `go.mod`, `go.work`, Makefiles, `*.tmpl`/`*.gohtml`; **2 spaces** for YAML, JSON, Markdown (YAML forbids tabs; Markdown lists render inconsistently with tabs). LF everywhere except `*.ps1`/`*.bat`.

`.gitattributes` forces `eol=lf`; without it Windows checkouts (`core.autocrlf=true`) make gofumpt report every file.

gopls: enable `"formatting.gofumpt": true` so editor and CI agree.

## Formatting and linting

- `golangci-lint fmt` — formatters: **gofumpt**, **gci** (std / third-party / `github.com/AlexGalhardo/vukem`), **golines** (120 cols, tab-len 4).
- `golangci-lint run ./...` — `default: standard` plus correctness (errorlint, bodyclose, sqlclosecheck, rowserrcheck, contextcheck, noctx, nilerr, exhaustive, forcetypeassert, musttag), security (gosec), style (revive with the Google Go Style rules in `.golangci.yml`, gocritic, misspell, unconvert, unparam, usestdlibvars, intrange, perfsprint, nolintlint, godot, sloglint, modernize, copyloopvar), tests (usetesting, thelper, tparallel), and **depguard** (core must not import drivers or non-allowlisted modules).
- `nolint` requires a specific linter and an explanation.
- revive's `exported` and `package-comments` rules are enforced (no `comments` exclusion preset): every exported identifier needs a doc comment starting with its name.
- `go vet ./...` and `go fix -diff ./...` (modernizers) run in CI.
- `go run ./internal/tools/fixinline` (CI lint job, `task vet`) checks every `//go:fix inline` wrapper: through a build overlay (the tree is not written) it adds callers to the wrapper's package whose argument variables reuse the parameter names (in order, rotated by one, and with one argument replaced by an expression while the same-named variable is in scope), runs `go fix -diff` and fails unless each call becomes exactly the wrapper's body with the arguments substituted, or when the in-order call is not inlined at all. A rotated or literal call that `go fix` leaves alone is printed as a `note:` (it still compiles). Supported wrappers forward to one call in a single statement, without type parameters or build constraints; anything else fails the check until the tool learns it.
- `go run ./internal/tools/modcheck` (`task mod:check`, CI lint job, `task ci`) gates every `drivers/*` and `contrib/*` module on resolving the way the proxy serves it: `go vet ./...` in the module directory with `GOWORK=off` and `GOFLAGS=-mod=readonly`, so only that module's own `go.mod` can satisfy its imports, and with every custom build tag its own files declare (`integration`), because test files count. It also fails when a module is missing from `go.work`. `go.work` otherwise hides a nested `go.mod` that requires a core version older than a package it imports: `drivers/postgres` required core `v0.20.0` while `flags_integration_test.go` imported `vukem/flags`, added in `v0.27.0`, and the module built here and for nobody else. Neither existing gate sees it — the per-module CI job uses `GOWORK=off` without build tags, and the integration job uses the tags inside the workspace.
- `govulncheck ./...` in CI, in the pre-push hook and in the weekly `vuln.yml` cron (every module).
- `go run ./internal/tools/snippetcheck` (`task snippets:check`, `task ci`) type-checks every `go` block with a `title="*.go"` attribute in `site/content/docs/**/*.mdx` against the checkout, so a renamed or removed API breaks `task ci` and the `lint` job in `ci.yml` instead of the published docs. The blocks are fragments, not programs, so it wraps them in a function, adds the imports they use, and reports only errors that mean the API changed: unknown package member, unknown field or method, wrong argument count. Undefined locals are ignored. Put `nocompile` after the title (`` ```go title="x.go" nocompile ``) for a block that is not meant to type-check (pseudo-code, or a name that shadows a package such as a local `api` client).
- `go run ./internal/tools/labelsync [-dry-run] .github/labels.txt` (`task labels:sync`) creates or updates the GitHub labels listed in `.github/labels.txt` (`name|color|description`, one per line) with `gh label create --force`. It never deletes a label, and it writes to the remote repository, so run it only with `gh` authenticated as a maintainer. See [maintenance](maintenance.md#issues).
- `go run ./internal/tools/configref [-check]` (`task config:docs`, `task config:check`, `task ci`) generates the environment variable table of [configuration.md](configuration.md#every-environment-variable) from the `env` tags of the root package config structs and from the literal names passed to `Source.Get`, and `-check` fails when the committed table is out of date. A `config.Secret` never prints its default. Other packages with `env` tags (`analytics`, `bingwmt`, `challenge`, `indexnow`) are not covered yet.
- `go run ./internal/tools/starterdeps -check|-write` (`task deps:starters`, weekly `starter-deps.yml`) keeps the dependencies `vukem new` scaffolds on their latest stable release. Pre-releases never count; htmx stays on 4.x, and Vue and Svelte keep TypeScript 6.x until their type checkers list 7 ([maintenance](maintenance.md#dependency-routine)).
- Multi-module: `task lint` loops over every module; CI runs one job per module with `GOWORK=off`.
- `task fmt`, `task lint:go` and `task setup` give golangci-lint a cache per worktree (`GOLANGCI_LINT_CACHE=<repo>/.cache/golangci-lint`, git-ignored), unless the variable is already set in the environment (CI, or a path you prefer). A cache shared by several worktrees and by concurrent runs gets corrupted: gosec then stops reporting G703 and `nolintlint` calls the `//nolint:gosec` directives "unused" until `golangci-lint cache clean`. `task lint:go` also passes `--allow-parallel-runners`, so lints of two worktrees do not block each other (each has its own cache). Plain `golangci-lint run` outside `task` still uses the shared default cache.
- gosec taint rules (G701 to G710) go quiet for a whole package when it has a closure that takes an `http.ResponseWriter` and calls a function value of the handler type (`func(http.ResponseWriter, *http.Request)`), as in `mux.HandleFunc(p, func(w, r) { ...; h(w, r) })` with `h` a parameter or a local variable. Every `//nolint:gosec` on a taint finding in the package then fails `nolintlint` as "unused" (seen in `contrib/studio` on golangci-lint 2.15.0), and real findings are hidden too, so do not delete the directives. Workaround: do not wrap handlers in a closure that forwards to a function value; register the handler directly and run the shared check (for example `requireJSON(w, r)`) at the top of each handler. To tell this apart from a corrupted cache, run `golangci-lint cache clean` first; if the directives are still "unused", look for the new closure.
  - Verdict (VF-103, 2026-11-22): an upstream gosec limitation, not a vukem or `.golangci.yml` problem. golangci-lint 2.15.0 (the latest) bundles gosec v2.29.0, and the standalone `gosec` v2.30.0 (the latest) reports the same, so the pinned version is not the cause and a newer one does not fix it; nothing to pin. It is deterministic, survives a fresh `GOLANGCI_LINT_CACHE` and does not need `contrib/studio`: a module of two files reproduces it. The cause is not found in gosec; the neighbouring reports (securego/gosec #1712 and #1814, about `maxCallerEdges`) are closed and were about nondeterminism, so this is probably a separate bug. No linter is disabled and no exclusion is added.
  - Minimal case (module `go 1.27`, `.golangci.yml` with only `gosec` and `nolintlint` enabled). `a.go` has one finding, G705 on the `w.Write`; `golangci-lint run ./...` reports it. Adding `wrap.go` next to it makes the same command print `0 issues`. Replacing the handler-typed `h` with `func(http.ResponseWriter)`, `func(*http.Request)`, `func(int, int)` or a call outside a closure keeps the finding; so does calling `h` from a top-level function. A named type (`type H func(http.ResponseWriter, *http.Request)`) as the parameter type also hides it.

    ```go
    // a.go
    package b

    import (
    	"io/fs"
    	"net/http"
    )

    func Handler(files fs.FS) http.Handler {
    	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
    		serve(w, r, files, r.PathValue("path"))
    	})
    }

    func serve(w http.ResponseWriter, r *http.Request, files fs.FS, name string) {
    	data, err := fs.ReadFile(files, name)
    	if err != nil {
    		http.NotFound(w, r)
    		return
    	}

    	_, _ = w.Write(data) // G705 expected
    }

    // wrap.go: adding this file hides the G705 above
    package b

    import "net/http"

    func Wrap(h func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
    	return func(w http.ResponseWriter, r *http.Request) { h(w, r) }
    }
    ```

  - Left to do outside this repository: file the case upstream at securego/gosec. Until it is fixed, a new handler wrapper must not land without checking `golangci-lint run` on the module with and without it.

## Markdown

`markdownlint-cli2` with `.markdownlint-cli2.jsonc`: ATX headings, dash lists, fenced code, `MD010` ignores `go`/`makefile` fences (tabs), `MD024` siblings-only (Keep a Changelog repeats `### Added`), `MD013` off, `MD033` allows a few HTML tags, `.agents/**` ignored.

## Git hooks (lefthook)

| Hook | Jobs |
| --- | --- |
| `pre-commit` | `golangci-lint fmt` on staged `.go` (re-staged), `golangci-lint run --new-from-rev=HEAD`, `task tidy:check` (`go mod tidy -diff` in every module), `markdownlint-cli2` on staged `.md` (not `.agents/skills/`) |
| `commit-msg` | `go run ./internal/tools/commitlint {1}` |
| `pre-push` | `go vet ./...`, `govulncheck ./...`, `doc dates` (refreshes `site/content/last-updated.json` when `site/content/` changed; [maintenance](maintenance.md#release-routine)); tests, race and the OS matrix run in GitHub Actions |

Install with `task hooks` (`lefthook install`). Personal overrides go in `lefthook-local.yml` (git-ignored).

## Conventional Commits

Spec: <https://www.conventionalcommits.org/en/v1.0.0/>. Enforced by the in-repo validator and by the PR-title check in CI.

```text
<type>(<scope>)!: <description>

[body]

[footer(s)]
```

- **Types:** `feat`, `fix`, `perf`, `refactor`, `docs`, `test`, `build`, `ci`, `chore`, `style`, `revert`.
- **Scopes:** package or area — `router`, `ctx`, `config`, `validate`, `session`, `view`, `htmx`, `orm`, `schema`, `database`, `auth`, `authz`, `mail`, `cache`, `storage`, `event`, `queue`, `schedule`, `inertia`, `vite`, `cli`, `postgres`, `redis`, `mongo`, `otel`, `websocket`, `graphql`, `deps`, `release`, `docs`, `repo`.
- Description: imperative, lowercase start, no trailing period, ≤ 100 chars header.
- Breaking changes: `!` after type/scope; describe the impact and what to do in a `BREAKING CHANGE:` footer. The changelog lists them first, under **Breaking** (a breaking security fix stays under Security, prefixed **BREAKING**). A new refusal at run time is breaking even when every API still compiles: a migration, a request or a boot of an existing app that used to pass and now fails (a `Rebuild` that refuses to lose an index, an out-of-order migration) needs the marker and a line in the upgrade guide.
- Security changes: add a `Security: <one line on the risk closed>` footer to the `feat`, `fix`, `perf` or `refactor` commit; the changelog then lists it under Security. `docs`, `test`, `ci`, `build`, `chore` and `style` commits never reach the changelog, footer or not.
- Allowed exceptions: `Merge …`, `Revert "…"`, `fixup!`/`squash!` (local only; blocked on push to `main`).

## Versioning

- [SemVer 2.0.0](https://semver.org/spec/v2.0.0.html). Tags `vMAJOR.MINOR.PATCH` (leading `v`, required by Go).
- **v0.x** during Prototype/ALPHA: minor bumps may break; patch never breaks.
- BETA: `v0.N.0` per group, then `v1.0.0` directly once the 1.0 exit criteria hold (no release candidates, see brainstorming Q14).
- Driver modules are tagged with their path prefix: `drivers/postgres/v0.3.0`.
- **Never move or delete a pushed tag** (the Go proxy caches forever). Bad release → new patch with `retract` in `go.mod`.
- Release order for multi-module changes: core → update drivers' `go.mod` → tag drivers. When one pull request changes the core and a nested module that uses the new API, that module requires a pseudo-version of a pushed commit of the branch (`GOWORK=off go get github.com/AlexGalhardo/vukem@<commit>`), so `task mod:check` passes before the release; the "require vukem" step after the tag replaces it. Tag the module only after that step.
- Published `go.mod` files never contain `replace` (breaks `go install`).

## Changelog

[Keep a Changelog 1.1.0](https://keepachangelog.com/en/1.1.0/). `CHANGELOG.md` is generated by **git-cliff** from Conventional Commits:

| Commit type | Section |
| --- | --- |
| `feat` | Added |
| `fix` | Fixed |
| `perf`, `refactor` | Changed |
| `revert` | Removed |
| footer `Deprecated:` | Deprecated |
| footer `Security:` on a `feat`, `fix`, `perf` or `refactor` | Security (a body that only mentions security is not enough) |
| `docs`, `test`, `ci`, `build`, `chore`, `style` | omitted |

The template lives in `.config/cliff.toml` (git-cliff is called with `--config .config/cliff.toml`). Every entry ends with its short commit hash linked to the commit on GitHub, so each Added/Fixed/Security line points at the code that changed; the docs site renders the same file at [alexgalhardo.github.io/vukem/changelog](https://alexgalhardo.github.io/vukem/changelog). `task changelog` previews the next section; released sections are never edited by hand (change the template or the commit history instead). The `[Unreleased]` section exists at all times and may receive hand-written notes (for example for a `ci` or `docs` change that git-cliff omits); `task release` keeps those notes above the generated section of the release.

## Release process

**One release per PLAN.md task group** (P.1, P.2, …, A.0, A.1, …, B.0, …), cut as soon as the group's tasks are checked — never batch several groups into one release.

| Phase | Version per group | Phase completion |
| --- | --- | --- |
| Prototype | `v0.0.N` (patch bump per group) | `v0.1.0` when P.12 closes |
| ALPHA | `v0.N.0` (minor bump per group) | last ALPHA minor |
| BETA | `v0.N.0` per group (B.0 = `v0.15.0`, B.1 = `v0.16.0`, …) | `v1.0.0` when BETA and the 1.0 exit criteria close (Q14) |

1. Land the group's commits on `main` through a pull request (rebase-merge; split a PR above 100 commits, GitHub's limit for rebase merges).
2. `go run ./internal/tools/release -push vX.Y.Z` (or `task release -- vX.Y.Z`, which runs `task ci:full` first) once GitHub Actions is green for the pushed commits:
   - requires a clean tree on `main`;
   - generates the version's section with git-cliff and inserts it below `[Unreleased]` in `CHANGELOG.md` (Keep a Changelog 1.1.0; released sections are never edited);
   - rewrites the "Updated" row of the [PLAN.md](PLAN.md#status) status table in the same commit;
   - commits `chore(release): vX.Y.Z`, creates an annotated tag, pushes `main` and the tag as two separate pushes (see [Tag pushes](#tag-pushes));
   - publishes a GitHub release whose notes are that changelog section (only tags with a pre-release suffix, `-rc.N` or `-beta.N`, are marked pre-release; `v0.x` releases are normal releases), and **refuses to publish an empty body**: a release with an empty body is indistinguishable from a successful one, so an extraction that silently returns nothing fails the command instead.
   - while `protect-main` requires pull requests, `-push` is rejected. One release is one pull request: `-prepare` writes the changelog commit on `release/vX.Y.Z` (or any branch) and `-tag` creates the tag on `main` only after that commit is the tip and its changelog section is current: every linked commit is an ancestor of the tag and the section equals what git-cliff generates from the commits on `main`, otherwise run `-prepare` again after the merge (it regenerates an untagged section) and merge that second pull request; `-publish-only` also refuses a link to a commit the tag does not contain. GitHub refuses a rebase merge above 100 commits. See [Releasing through a pull request](maintenance.md#releasing-through-a-pull-request);
   - with `-push`, once the tag is pushed, raises the `github.com/AlexGalhardo/vukem` requirement of every `contrib/*`, `drivers/*` and `examples/*` module to the released version (a `v0.0.0` placeholder is left alone), runs `GOWORK=off go mod tidy` in each changed module and pushes a follow-up `chore(deps): require vukem vX.Y.Z in nested modules` commit. It runs after the push because `go.sum` needs the version to resolve from the module proxy; `task mod:check` verifies the result.
3. Missed a group? Cut it retroactively: `go run ./internal/tools/release -no-commit -ref <commit> vX.Y.Z`, tag `<commit>`, commit the changelog, push, and create the GitHub release from the section.
4. Nested modules (`drivers/*`, `contrib/*`) are tagged separately as `<dir>/vX.Y.Z` (e.g. `drivers/redis/v0.4.0`) after the core release, from an up-to-date `main`, with `go run ./internal/tools/release -modules -dry-run` (the plan) and then `-modules -push` (`task release:modules -- -dry-run`). Module tags do not trigger `release.yml` and get no GitHub release: the tag is the record, so find a module's current version with `git tag -l 'drivers/websocket/*' --sort=-v:refname` (or `go list -m -versions`), not on the Releases page. The tool:
   - counts a module as changed when a file other than `*_test.go`, `testdata/`, `*.md` and `go.sum` changed since its last tag; `go.mod` counts only when a line other than the core requirement or the `go`/`toolchain` directive changed (a core release or a repo-wide Go bump alone needs no tag);
   - picks the version: first tag `v0.1.0`, a breaking commit (`!` in the subject or a `BREAKING CHANGE:` footer line) is a minor bump before v1 (major from v1), anything else a patch bump; a `!` buried in a squash body is not seen, so force the number with `-only dir=vX.Y.Z` (`-only` also limits the run to those modules);
   - runs `GOWORK=off go test ./...` in every module to tag (the workspace hides a missing `go.mod` bump) and creates no tag if one fails;
   - requires a clean `main` whose `HEAD` is `origin/main`, creates annotated tags and, with `-push`, pushes one tag per `git push` ([Tag pushes](#tag-pushes));
   - when `contrib/stripe` gets a tag, rewrites `stripeVersion` in `internal/cli/billing.go` in the working tree (commit it through a PR: `TestStripeVersionIsLatestTag` fails until then).
5. From `v0.1.0` on, release tags also get `vukem` CLI binaries (linux, macOS, Windows; amd64 and arm64) built by GoReleaser (`.config/goreleaser.yaml`), attached to the existing release without touching its notes. `release.yml` does it on tag push and also uploads SBOMs and the cosign signature ([Supply chain](#supply-chain)); stable tags also get the [container image](#container-image). The local fallback, `task release:binaries` on the tagged commit (Docker; `SNAPSHOT=1` builds into `dist/` without publishing), skips signing: keyless signing needs the Actions OIDC token.
6. Warm the proxy: `GOPROXY=https://proxy.golang.org go list -m github.com/AlexGalhardo/vukem@vX.Y.Z`. Right after a tag push the proxy and `sum.golang.org` can answer 404 for a few minutes (negative cache): poll `https://proxy.golang.org/github.com/!alex!galhardo/vukem/@v/vX.Y.Z.info` until it returns 200 before bumping apps.
7. A tag that is up without a run is recovered, never re-tagged: `go run ./internal/tools/release -publish-only vX.Y.Z` republishes the notes, and `gh workflow run release.yml -f version=vX.Y.Z` rebuilds the binaries (`release.yml` takes the version as a `workflow_dispatch` input and checks out that tag).
8. Bump the reference apps only after the proxy serves the new versions. A setting that only the new version understands (for example `MAIL_MAILER=mailtrap`, added in v0.26.0) is set on the platform **after** the bumped app is deployed: an unknown value fails the boot (fail closed).

## CI (GitHub Actions)

| Workflow | Trigger | Jobs |
| --- | --- | --- |
| `ci.yml` | push to `main`, PRs | lint (`go vet`, `go fix`, `fixinline`, `modcheck`, `snippetcheck`, `//nolint:gocognit` budget of 4), OpenAPI golden lint, markdownlint, test matrix (`-race`, e2e, coverage gate), govulncheck, one integration job per driver and contrib module, `apidiff` ([API compatibility](#api-compatibility)) |
| `vuln.yml` | weekly, manual | govulncheck on the core and every module (`drivers/*`, `contrib/*`, `examples/*`, `internal/bench`) with `GOWORK=off` |
| `fuzz.yml` | weekly, manual | every `Fuzz*` target for an hour; crashers uploaded as artifacts |
| `ci-failure.yml` | `Fuzz`, `Vulnerabilities (weekly)`, `Scorecard`, `Secrets` or `CodeQL` failed | opens or comments on a `ci-failure` issue ([maintenance](maintenance.md#security-review-routine)) |
| `pr-title.yml` | PR opened/edited | semantic PR title |
| `release.yml` | tag `v*`, manual (`version` input) | GoReleaser binaries, SBOMs, cosign keyless signature, build provenance |
| `codeql.yml` | push, weekly | CodeQL Go |
| `secrets.yml` | push to `main`, PRs, weekly, manual | Betterleaks secret scan ([maintenance](maintenance.md#secret-scanning)) |
| `downstream.yml`, `bench.yml` | manual | app canary build against this checkout; benchmarks for comparison with [performance.md](performance.md) |
| `scorecard.yml` | push to `main`, weekly | OpenSSF Scorecard |
| `site.yml` | push to `main` and PRs touching `site/**` or `CHANGELOG.md` | docs site `bun install --frozen-lockfile`, `test:site`, lint, `check:mdx`, `astro build`, and `Last updated` (`test:scripts` + `check:last-updated`) (every docs page, full git history) |
| `docs-last-updated.yml` | every push to `main`, every PR, manual | `Last updated` for every docs page, so a missing date fails even when the PR does not touch `site/` |
| Dependabot | weekly | `gomod` (all modules, prefix `build(deps)`), `bun` (`site/`), `docker` (`docs/media`), `github-actions` (prefix `ci`) |

Workflows declare `permissions: contents: read` at the top; jobs widen it only for what they write. Every action is pinned by full commit SHA with a `# vX.Y.Z` comment (Dependabot bumps both), and tools fetched in workflows use exact versions (`govulncheck@v1.9.0`, `@redocly/cli@1.34.3`), never `@latest`.

### Tag pushes

**Push version tags one at a time; never `git push origin --tags`.** GitHub creates no push event when more than three tags go up in a single push, so `on: push: tags` workflows do not fire at all — eight tags pushed together started zero runs and published nothing, with no error anywhere. `internal/tools/release` pushes `main` and the version tag as separate pushes for this reason; nested module tags (`drivers/*`, `contrib/*`) are pushed one per `git push` by `release -modules -push`.

The limit is GitHub's and cannot be worked around, so every release workflow is recoverable instead: both this repository's `release.yml` and the app `release.yml` ([the canonical copy](../.agents/skills/vukem-release/assets/app-release.yml)) take the version as a `workflow_dispatch` input and check out that tag, so a tag whose push started no run is published by dispatching the workflow rather than by hand-written `gh release create` calls or by moving the tag.

### Changelog extraction in app workflows

The app `release.yml` builds the release body from `CHANGELOG.md` with a **literal** heading match:

```sh
awk -v v="${TAG#v}" '
  index($0, "## [" v "]") == 1 { found = 1; next }
  found && index($0, "## [") == 1 { exit }
  found
' CHANGELOG.md >release-notes.md
grep -q '[^[:space:]]' release-notes.md # an empty section fails the job
```

The regex form that used to be copied between the apps, `'$0 ~ "^## \[" v "\]"'`, never matches: awk reads the string `"\["` as a plain `[` (it warns `escape sequence '\[' treated as plain '['`), so the pattern is the character class `^## [0.8.0]`. Paired with an `echo "See CHANGELOG.md"` fallback it published eight releases with a placeholder body and no failure. The fallback is gone: an empty section fails the job.

### Supply chain

- `release.yml` runs GoReleaser with syft (one SPDX SBOM per archive, `<archive>.sbom.json`) and cosign keyless: `checksums.txt.sigstore.json` is a Sigstore bundle signed with the workflow's GitHub OIDC identity, so no signing key or secret exists. `actions/attest-build-provenance` then attests every file listed in `checksums.txt`.
- `checksums.txt` lists the archives and their SBOMs, so its signature covers all of them.
- A `workflow_dispatch` recovery run signs with the OIDC identity of the ref it was dispatched from (`…/release.yml@refs/heads/main`), not `@refs/tags/v…`, so its `checksums.txt` does not satisfy the identity regexp in [Verifying a release](#verifying-a-release). Prefer re-running the tag push path; when a dispatched build is the only option, say so on the release and verify it with `--certificate-identity-regexp '…/release\.yml@refs/heads/main$'`.
- `scorecard.yml` runs OpenSSF Scorecard (target ≥ 7), publishes the results and uploads SARIF to code scanning.
- Repository settings that Scorecard also checks are applied by an admin, never by workflows: a branch ruleset on `main` (pull request with the CI checks required, no force pushes or deletion), Dependabot alerts and security updates, private vulnerability reporting.

### Container image

Every stable tag (`vX.Y.Z`, no pre-release suffix) also publishes `ghcr.io/alexgalhardo/vukem`, a toolchain image: the `vukem` CLI built from the tag, Go (the version in `go.mod`), Bun, git and ca-certificates. A pre-release tag (`-rc.1`, `-beta.1`) publishes nothing and never moves `latest`.

- **Build**: the `image` job of `release.yml` runs after `goreleaser`, from `.config/docker/vukem.Dockerfile` (`linux/amd64` and `linux/arm64`). It is a separate job, not GoReleaser `dockers_v2`, so `packages: write` stays on that job alone and GoReleaser keeps its single purpose (archives, SBOMs, checksum signature).
- **Tags**: `X.Y.Z` on every stable release. `X.Y` and `latest` are added only when that version is the highest stable `vX.Y.Z` already published. Tags that are not `vX.Y.Z` (module tags, `ffmpeg-*`, any other pin) are ignored, and a pre-release never moves `latest`. `release.yml` asks `go run ./internal/tools/release -image-tags` for that decision (`floatingImageTags`). Pin the exact version or the digest in anything that matters.
- **Base**: the Debian `golang:<go.mod version>` image, pinned by digest (the same one `task test:linux` uses; update both together). Debian, not Alpine, because Bun's default Linux build links glibc. Bun is downloaded from its GitHub release at a pinned version and checked against pinned SHA-256 sums per architecture (`BUN_VERSION`, `BUN_SHA256_*` in the Dockerfile; bump all three together). `templ` is not installed: projects run it with `go tool templ`.
- **Runtime**: non-root user `vukem` (uid 1000), `WORKDIR /work`, `ENTRYPOINT ["vukem"]`, writable `GOPATH`, Go build cache and Bun cache under `/home/vukem`. `HOST=0.0.0.0` and `PORT=3000` are set because `vukem serve` binds `localhost` by default, which a published port cannot reach.
- **Supply chain**: the build attaches an SBOM and `mode=max` provenance, the digest is signed with cosign keyless (same OIDC identity as the binaries) and attested with `actions/attest-build-provenance`. Verification: [SECURITY.md](../.github/SECURITY.md#verifying-the-container-image).
- **CI**: `image.yml` builds the image for amd64 on pull requests that touch the Dockerfile, `go.mod`, `go.sum` or `cmd/`, then runs `vukem version`, `go version` and `bun --version`. No image scanner runs in the repository yet; `vuln.yml` covers the Go modules.
- **Example image**: the same `image` job (a matrix) also publishes `vukem-example-todo`, the app [`vukem new --prebuilt`](cli.md) runs. `.config/docker/vukem-example.Dockerfile` runs `vukem new --example todo --framework /src` inside the build, so the image holds what the CLI of that tag scaffolds, builds the Vite assets with Bun and the binary with Go, and ships them on the pinned Alpine runtime (the app serves HTTP itself, so no proxy is involved). The entrypoint runs `migrate`, then the server. Pass `APP_KEY` at runtime. The finance example has no image here: `vukem new --prebuilt --example finance` runs `ghcr.io/alexgalhardo/vukem-finances`, published by the application repository.
- **Registries**: every image goes to `ghcr.io/alexgalhardo/<name>` and `docker.io/<DOCKERHUB_USERNAME>/<name>` (repository variable `DOCKERHUB_USERNAME`, secret `DOCKERHUB_TOKEN`), with the tags above; one digest, signed and attested for both references.
- **Smoke before publish**: each matrix entry builds for amd64 into the local daemon first. `vukem` must print `vukem vX.Y.Z`; an example image is run with a throwaway `APP_KEY` and must answer HTTP 200 on `/up` and `/`. A failure stops that image before the push.
- **Local check**: `docker build -f .config/docker/vukem-example.Dockerfile --build-arg EXAMPLE=todo -t vukem-example-todo:local .`, then generate a `--prebuilt` folder, change its `image:` to the local tag and `docker compose up`.
- **Recovery**: a `workflow_dispatch` run of `release.yml` for a stable tag rebuilds the images too, signed with the `@refs/heads/main` identity (see [Supply chain](#supply-chain)).

### Verifying a release

```sh
VERSION=vX.Y.Z # the release tag
ARCHIVE="vukem_${VERSION#v}_linux_amd64.tar.gz"
gh release download "$VERSION" -R AlexGalhardo/vukem \
  -p checksums.txt -p checksums.txt.sigstore.json -p "$ARCHIVE" -p "$ARCHIVE.sbom.json"
cosign verify-blob checksums.txt \
  --bundle checksums.txt.sigstore.json \
  --certificate-identity-regexp '^https://github\.com/AlexGalhardo/vukem/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
sha256sum --ignore-missing -c checksums.txt
gh attestation verify "$ARCHIVE" -R AlexGalhardo/vukem
```

## API compatibility

The 1.x [stability policy](stability.md) is enforced by the `apidiff` job in `ci.yml` on pull requests and pushes to `main`:

- `go run ./internal/tools/apicheck` (stdlib only, Windows-safe) walks the core module and every `drivers/*` and `contrib/*` module, picks the latest stable tag of the major version (core `v1.*`, nested modules `drivers/x/v1.*`; pre-releases are ignored), extracts it with `git archive` into a temporary directory and runs [`apidiff`](https://pkg.go.dev/golang.org/x/exp/cmd/apidiff) `-m -incompatible` on the tag and the working tree, both type-checked with `GOWORK=off`.
- Any incompatible change fails the job with one `::error` annotation per identifier. A breaking change needs a new major version (`/v2` module path); renames keep the old name as a deprecated alias or wrapper marked `//go:fix inline`.
- Each module's comparison is bounded to one minute because `apidiff` can loop on some generic types. The gate fails closed with an error naming the module; the informative `-report` run warns with `::warning` that the module was not compared and goes on.
- A module without a stable `v1` tag is skipped with a `::notice`, so the job passes until `v1.0.0` and the driver `v1` tags exist; a module added later is gated from its first `v1` tag.
- Until then the same job also runs `apicheck -major v0 -report` against the latest `v0` tags in informative mode: the report goes to the job summary and any module with incompatible changes gets a `::warning`, so an accidental break between two `v0` minors is visible on the PR without blocking it.
- The job needs the tags: it checks out with `fetch-depth: 0`. `apidiff` comes from `golang.org/x/exp`, which has no releases, so it is pinned to an exact pseudo-version (`APIDIFF_VERSION` in `Taskfile.yml`, same value in `ci.yml`) and installed with `go install`, never added to a `go.mod`.

Locally, `task api:check` installs the pinned `apidiff` and runs the gate. `-major v0` compares with the latest `v0` tags instead, and `-report file.md` writes every compatible and incompatible change grouped by package without failing: the pre-freeze review in [docs/api/](api/review.md) was produced with `task api:check -- -major v0 -head v1.0.0 -report docs/api/apidiff-v0.20.1-to-v1.0.0.md`.

### The v1 baseline

There is no baseline file: the latest stable `v1` tag of each module is the baseline, so every new tag moves it forward. When `v1.0.0` is cut ([v1.0 API review](v1-api-review.md#the-v1-gate)):

1. On the release commit, `task api:check -- -major v0 -head v1.0.0 -report docs/api/apidiff-<last v0 tag>-to-v1.0.0.md` (base: the last `v0` tag) lists what changed since the last `v0`; `<last v0 tag>` is the output of `git tag -l 'v0.*' --sort=-v:refname | head -1` on the release day; every incompatible entry must be in the [1.0 upgrade guide](upgrade/1.0.md). Commit the report.
2. Tag the core `v1.0.0` and every published nested module `drivers/<name>/v1.0.0` / `contrib/<name>/v1.0.0` (after their `go.mod` requires core `v1.0.0`). A module left on `v0` stays outside the gate until its first `v1` tag.
3. From then on the `apidiff` job fails any incompatible change. A security fix that must break an API (allowed by the [stability policy](stability.md#what-is-not-covered)) needs an entry in the [exception list](#security-exceptions), never an admin merge over the failed check. A `/v2` module needs the CI step switched to `-major v2` for that module.

### Security exceptions

`.config/apicheck-exceptions.json` is the only sanctioned way to ship an incompatible change after `v1` (decision B6). Each entry names one change exactly as the gate prints it:

```json
{
  "exceptions": [
    {
      "module": "github.com/AlexGalhardo/vukem",
      "symbol": "github.com/AlexGalhardo/vukem/auth/hash.DefaultArgon2",
      "change": "removed",
      "justification": "the default parameters are below the OWASP minimum; callers must pick explicit ones",
      "advisory": "https://github.com/AlexGalhardo/vukem/security/advisories/GHSA-xxxx-xxxx-xxxx",
      "version": "v1.4.1"
    }
  ]
}
```

- `module` is a published module path, `symbol` the import path and identifier from the `::error` annotation, `change` the apidiff message (matched exactly, so a different break to the same symbol is not covered), `advisory` an `https` link to the GitHub security advisory or issue, and `version` the release of that module that ships the break (`vX.Y.Z`).
- The gate turns a covered change into a `::warning` and still fails on every other incompatible change. One entry covers one change.
- The gate fails when the file is malformed (unknown fields, trailing data, bad JSON), when an entry misses a field, names an unknown module or a symbol outside it, has a non-`https` advisory, a non-stable version or a version of another major than the module (`v0`/`v1` for a path without `/vN`), is duplicated, matches no change (unused, including for a module without a `v1` tag) or has expired: once the module's base tag is at or past `version`, the break is in the baseline and the entry must be removed right after that release.
- The file is validated in report mode too; a missing file means no exceptions. Ship the break as `fix(scope)!:` with a `BREAKING CHANGE:` footer naming the advisory, so it lands under **Security** in the changelog.

## Error messages

Errors that a developer reads at boot or from the CLI follow one shape: `<pkg>: <what is wrong> (<value or place>); <how to fix it>`, lowercase, no trailing period (the `revive` `error-strings` rule enforces the casing and punctuation). Two models:

- `vukem: PORT 70000 is out of range; set PORT to a value between 0 and 65535`
- `router: no route named "post.show" (did you mean "posts.show"?); run route:list to see the names`

Never quote a secret, a token or a full connection URL in the value part; name the variable instead. Messages shown to end users are translatable (`errs.NewKey`) and do not follow this rule.

## Task runner

`Taskfile.yml` is the single entry point (same commands locally and in CI):

| Task | Does |
| --- | --- |
| `task setup` | install Go tools, `lefthook install` |
| `task fmt` | `golangci-lint fmt` |
| `task lint` | golangci-lint (all modules) + markdownlint |
| `task test` | unit tests (all modules, `-short -timeout 20m`) |
| `task test:e2e` | the slow tests `-short` skips (CLI scaffolds compiled and booted) |
| `task mod:check` / `task snippets:check` | nested modules resolve with `GOWORK=off` / site Go snippets type-check (both in `task ci`) |
| `task secrets:scan` | Betterleaks over the git history |
| `task site:build` | site `bun install --frozen-lockfile`, `test:site`, lint, `check:mdx`, build |
| `task test:race` | with `-race` |
| `task test:integration` | integration tests |
| `task cover` | coverage report + gate |
| `task vuln` | govulncheck |
| `task api:check` | apidiff gate against the latest `v1` tags ([API compatibility](#api-compatibility)) |
| `task deps:starters` | `internal/tools/starterdeps -check`: scaffolded dependencies behind their latest stable release ([maintenance](maintenance.md#dependency-routine)) |
| `task changelog` | git-cliff |
| `task ci` | fast local gate: lint, vet, unit tests |
| `task ci:full` | full pipeline locally (Windows tests, Linux `-race` tests in Docker, integration via Docker services, vuln, coverage) — optional locally; GitHub Actions runs the same jobs on every push and PR and is the gate before a release |
| `task services:up` / `services:down` | Postgres, Redis, Mongo via `.config/compose.yaml` |

## Repository layout

The root keeps only what tools or Go require there; everything else has a fixed home:

| Path | What lives there |
| --- | --- |
| root | the `vukem` package (grouped by theme: `app.go`, `http.go`, `database.go`, `background.go`, `services.go`, `command.go`, `codegen.go`, `boost.go`, `doc.go` and their tests), one directory per public package, `go.mod`/`go.sum`/`go.work`, `README.md`, `LICENSE`, `CHANGELOG.md`, `AGENTS.md`, `Taskfile.yml`, `lefthook.yml` and the configs tools only discover at the root (`.editorconfig`, `.gitattributes`, `.gitignore`, `.golangci.yml`, `.markdownlint-cli2.jsonc`) |
| `.config/` | `cliff.toml` (passed with `--config`), `goreleaser.yaml` (GoReleaser finds it on its own), `docker/vukem.Dockerfile` (the [toolchain image](#container-image), built from the repo root with `-f`) and its `.dockerignore`, `compose.yaml` (passed with `-f`; `name: vukem` keeps the container names), `apicheck-exceptions.json` (read by `internal/tools/apicheck`, see [Security exceptions](#security-exceptions)), `ruleset-protect-main.json` (the `main` ruleset, applied with `gh api`, see [maintenance](maintenance.md#pull-request-flow)) |
| `.github/` | workflows, Dependabot, issue/PR templates and the community files `CONTRIBUTING.md`, `CODE_OF_CONDUCT.md`, `SECURITY.md` (GitHub detects them there) |
| `.agents/` | `CLAUDE.md`, rules, skills and settings |
| `docs/` | design docs and the roadmap `PLAN.md` |

Add a new file to the root only when a tool cannot be pointed elsewhere; new root package code goes into the matching theme file instead of a new one.

### Windows and Git Bash

- Git Bash rewrites arguments that start with `/` into Windows paths: `railway ssh -- /app/rifa …` becomes `C:/Program Files/Git/app/rifa`. Prefix the command with `MSYS_NO_PATHCONV=1`, or double the slash for Windows flags (`taskkill //PID 123 //F`).
- Never kill processes by image name (`taskkill /IM app.exe`): other projects' servers share the name. Stop your own background task, or a PID you started.
- The first `railway ssh` needs the host key in `~/.ssh/known_hosts`; non-interactive shells cannot answer the prompt (`Host key verification failed`).
- A stale `site/.astro` cache left by `astro dev` can break `astro build`; delete `site/.astro` and `site/out` before a local production build.

## Agent configuration

- `AGENTS.md` — canonical agent instructions (≤ 50 lines, links to docs); the roadmap is [`docs/PLAN.md`](PLAN.md).
- `.agents/CLAUDE.md` — imports `@../AGENTS.md`, Claude-specific notes.
- `.agents/rules/` — path-scoped rules (`go.md`, `testing.md`, `commits.md`, `changelog.md`, `markdown.md`, `drivers.md`, `secure-coding.md`, `site.md`, `release.md`, `docs-content.md`, `workflows.md`).
- `.agents/skills/` — samber/cc-skills-golang + workflow skills, and `vukem-release` (the end-to-end release and app-bump cycle).
- `.agents/settings.json` — permission allowlist (`go`, `golangci-lint`, `task`, `git` read commands) and a PostToolUse hook that runs `golangci-lint fmt` on edited `.go` files. Claude Code only applies that file when it is `.claude/settings.json`.

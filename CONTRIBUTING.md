# Contributing to cwl-go

## Prerequisites

- Go (see `go.mod` for the minimum version)
- [`task`](https://taskfile.dev)
- For `task lint` and `task build`:
  [`golangci-lint`](https://golangci-lint.run) v2,
  [`go-arch-lint`](https://github.com/fe3dback/go-arch-lint),
  [`govulncheck`](https://pkg.go.dev/golang.org/x/vuln/cmd/govulncheck),
  [`go.uber.org/nilaway`](https://github.com/uber-go/nilaway)
- [`lefthook`](https://lefthook.dev) v2 for git hooks -- run `lefthook install`
  once per clone
- For releases: [`git-cliff`](https://git-cliff.org) v2,
  [`goreleaser`](https://goreleaser.com) v2 (only needed for
  `task release:snapshot`; CI runs the real release)

## Package layout

```
pkg/
├── salad/     generic Schema Salad engine — zero knowledge of CWL
├── cwlcore/   CWL v1.2 typed object model, built on salad
│   └── schema/  vendored CWL v1.0–v1.2 schemas, go:embed'd into the binary
└── cwlexec/   execution engine and scheduler, built on cwlcore
cmd/
├── cwl-run/       cwl-runner-compatible CLI entrypoint (drives the conformance suite)
├── cwl-validate/  validate a document against the embedded schema
└── cwl-inspect/   dump the parsed intermediate representation for debugging
```

Dependencies form a strict DAG: `salad` → `cwlcore` → `cwlexec`, enforced by
`.go-arch-lint.yml`. `salad` stays fully CWL-agnostic and is reusable outside
CWL, mirroring upstream `schema_salad`.

Processes and documents come only from a `cwlcore.Loader`, so extensions
travel with every decode. `pkg/cwlcore/api_nocompile_test.go` and
`pkg/cwlcore/api_shape_test.go` enforce it; see `AGENTS.md`.

## Building

Tasks that modify the tree and tasks that validate it are kept apart: only
`task build` applies auto-fixes or writes generated output; `lint`, `test` and
the git hooks never change a file.

```sh
task build       # go mod tidy, golangci-lint fmt + --fix, go generate,
                 # regenerate AGENTS.md, then build binaries into bin/
task build:bin   # compile cwl-run, cwl-validate, cwl-inspect into bin/ only
```

When a lint fails, run `task build` and stage the result.

## Testing and linting

```sh
task test         # full suite: go test ./... (needs a Docker daemon)
task test:short   # fast subset: -short, no Docker, randomized sweeps cut to a few seeds
task test:race    # go test -race ./...
task test:cover   # test with coverage and per-package summary
task lint         # golangci-lint (incl. formatting), go mod tidy -diff,
                  # go-arch-lint, govulncheck, nilaway -- check only
```

Both `test` and `lint` run in CI (`.github/workflows/ci.yml`) on every pull
request and push to `main`.

Short and full tests: `-short` skips what is slow or needs Docker. A test that
needs a container engine calls `ctrRequireEngine(t)` (pkg/cwlexec) first;
generated-tree sweeps take their seed count from `seedCount(short, full)`.
Without `-short`, container tests still *fail* rather than skip when no engine is
reachable, so a full run means the same thing everywhere. `test:short` points
`DOCKER_HOST` at a socket that doesn't exist, so a Docker-dependent test
missing the skip fails there instead of passing on a machine with Docker running.

### Git hooks

`lefthook.yml` (enable with `lefthook install`) validates before each commit.
Each job runs only when a staged file matches its glob:

| Job | Runs on | Runs |
|---|---|---|
| `go` | Go code, `go.mod`/`go.sum`, `cmd/`, `pkg/`, `scripts/`, lint configs, `Taskfile.yml`, `lefthook.yml` | `task lint test:short` |
| `agents-md` | package docs, the AGENTS.md template, `Taskfile.yml` | `task docs:agents:check` |
| `commit-msg` | every commit | `task lint:commit-msg` |

The hooks check the working tree, not just what is staged -- stash unstaged
changes (`git stash -u --keep-index`) if they'd change the result.
`git commit --no-verify` skips them; CI still runs the same checks.

## Conformance testing

The conformance suite runs against the pinned
[cwl-v1.2](https://github.com/common-workflow-language/cwl-v1.2) corpus.

```sh
task test:conformance                     # Stage 0: parse/validate sweep
task test:conformance:inprocess           # Stage 1 via in-process driver (no Python needed)
task test:conformance:inprocess:compare   # assert in-process driver matches cwltest
task test:conformance:run                 # Stage 1 via cwltest (requires Python + cwltest)
```

CI fails if any conformance test regresses.

## Generating code

```sh
task generate   # go generate ./...
```

## Docs

`AGENTS.md` (and its `CLAUDE.md` symlink) are generated from
`scripts/gen-agents-md/AGENTS.md.tmpl` plus the current package docs and
Taskfile targets:

```sh
task docs:agents         # regenerate
task docs:agents:check   # fail if out of date (used in CI)
```

## Commit messages

Commits follow [Conventional Commits](https://www.conventionalcommits.org):
`type(scope): subject`. This is not just style -- [git-cliff](https://git-cliff.org)
(`cliff.toml`) reads the history to compute the next version and to write
`CHANGELOG.md` and the GitHub release notes.

| Part | Effect |
|---|---|
| `feat` | "Features" section; bumps minor (0.1.0 → 0.2.0) |
| `fix` | "Bug fixes"; bumps patch |
| `perf`, `refactor`, `docs`, `test`, `build`/`ci`, `chore` | Own section; bumps patch |
| `revert` (or git's default `Revert "..."`) | "Reverts"; bumps patch |
| `!` after type, or `BREAKING CHANGE:` footer | Flagged **breaking**; bumps minor while pre-1.0, major after |
| `scope` | Shown in bold (**cwlexec:**). Use the package name |
| subject | Becomes the changelog line verbatim -- write it for users |

PRs are **rebase-merged**: every commit on the branch lands on `main` as-is
and becomes its own changelog line. So:

- Every commit must be conventional, with one of the types above. The
  lefthook `commit-msg` hook checks each message as you commit
  (`task lint:commit-msg`; `fixup!`/`squash!`/`amend!` are allowed locally so
  you can autosquash). CI's `commits` job enforces it on the PR, where fixups
  are rejected. To check a whole branch before pushing:

  ```sh
  task lint:commits                     # checks origin/main..HEAD
  task lint:commits RANGE=<base>..<head>
  ```

- Clean up history before merge. Fold "fix lint", "address review", and `wip`
  commits into the commit they belong to (`git commit --fixup` +
  `git rebase --autosquash`). Don't use `feat`/`fix` for internal churn.
- No merge commits on the branch -- rebase onto `main` instead.
- Fix wording before merging. Once on `main` a message is permanent, and
  `CHANGELOG.md` is regenerated from history on every release, so hand edits to
  it are overwritten.
- Preview at any time:

  ```sh
  git cliff --unreleased       # pending release notes
  git cliff --bumped-version   # next version
  task changelog               # regenerate CHANGELOG.md locally
  ```

## Releasing

A release is a semver git tag (`vX.Y.Z`). The tag is both the Go module
version (what `go get github.com/yardrail/cwl-go@vX.Y.Z` resolves) and the
trigger for the binary release. `main` is protected, so a release goes through
a PR like any other change -- and gets the full CI run, conformance included,
before anything is tagged.

1. On `main`, clean tree, in sync with `origin/main`.
2. Optional: `git cliff --unreleased` to check notes and version.
3. `task release` -- computes the version from commits since the last tag,
   creates branch `release/vX.Y.Z` with one `chore(release): vX.Y.Z` commit
   updating `CHANGELOG.md`, pushes it, and opens a PR.
4. Review the PR (the `CHANGELOG.md` diff is the release notes). If more PRs
   merge first, close it, delete the branch, and re-run `task release` from
   the new `main` so the changelog and version include them.
5. Rebase-merge. `.github/workflows/release.yml` sees the
   `chore(release): vX.Y.Z` commit on `main` and:
   - tags that commit `vX.Y.Z` and pushes the tag;
   - writes notes for this tag with git-cliff;
   - runs goreleaser (`.goreleaser.yaml`): `go mod tidy`, `go test`, builds
     `cwl-run`, `cwl-validate`, `cwl-inspect` for linux/darwin/windows ×
     amd64/arm64, and publishes archives + checksums to a GitHub release;
   - warms the Go module proxy so the version appears on pkg.go.dev and
     resolves via `go get` immediately.

Don't push `v*` tags by hand -- the workflow owns tagging, and a hand-pushed
tag publishes no binaries yet is immediately a live, undeletable module
version. Don't hand-write a commit subject starting `chore(release): v`
outside this flow; landing one on `main` triggers a release.

To build the release archives locally without tagging or publishing:
`task release:snapshot` (output in `dist/`).

Binaries need no version ldflags: `cwlcli` reads the version from Go's
embedded build info, which picks up the tag.

### When things go wrong

- **Never move or delete a pushed tag.** proxy.golang.org caches every version
  permanently. Fix forward with a new patch release; if the bad version must
  not be used, add a [`retract`](https://go.dev/ref/mod#go-mod-file-retract)
  directive to `go.mod` in that release.
- **Release workflow failed before the Tag step:** nothing is published; fix
  and re-run the workflow.
- **Failed after the Tag step:** the tag and module version are live. Re-run
  goreleaser if the failure was transient (`goreleaser release --clean` at the
  tag, with `GITHUB_TOKEN`); otherwise release a patch.

### Versioning rules

- Pre-1.0: no compatibility promise; breaking changes bump minor.
- v2+ requires changing the module path to `github.com/yardrail/cwl-go/v2`;
  a bare tag bump breaks `go get`.
- One module means one tag for the whole repo. Adding more `go.mod` files
  would require prefixed tags (`pkg/salad/v0.1.0`) and changes to `cliff.toml`
  and `.goreleaser.yaml`.

### Repository settings this relies on

- `main` branch protection: require a PR; require the `test`, `conformance`,
  `lint`, and `commits` checks; allow **rebase merging only**.
- Tag ruleset on `v*`: nobody may update, force-push, or delete them. Creation
  is not restricted (GitHub won't accept GitHub Actions as a ruleset bypass
  actor), so "only the workflow tags" is a convention, not enforced.
- Actions → General → Workflow permissions: read and write (the release job
  pushes a tag and creates a release).

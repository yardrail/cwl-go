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
  once per clone -- and
  [`commitlint`](https://github.com/conventionalcommit/commitlint) v0.13.0 for
  its commit-msg hook:
  `go install github.com/conventionalcommit/commitlint@v0.13.0`
- For releases: [`git-cliff`](https://git-cliff.org) v2,
  [`gh`](https://cli.github.com)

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

## Building, testing and linting

Only `task build` modifies the tree; `lint`, `test` and the git hooks never
change a file. When a lint fails, run `task build` and commit the result.

```sh
task build        # go mod tidy, golangci-lint fmt + --fix, go generate,
                  # regenerate AGENTS.md, then compile into bin/
task lint         # golangci-lint, go mod tidy -diff, go-arch-lint,
                  # govulncheck, nilaway -- check only
task test         # full suite (needs a Docker daemon)
task test:short   # fast subset: no Docker, fewer generated-tree seeds
task test:race    # go test -race ./...
task test:cover   # coverage summary
```

CI runs `test`, `lint`, and a `build-clean` job that fails if `task build`
would change any file.

**Short tests.** Under `-short`, tests that need a container engine skip via
`ctrRequireEngine(t)`, and generated-tree sweeps run `seedCount(short, full)`
seeds. Without `-short`, container tests *fail* rather than skip when no engine
is reachable. `test:short` points `DOCKER_HOST` at a dead socket, so a
Docker-dependent test missing its skip fails there.

**Git hooks** (`lefthook install`): before each commit, Go or tooling changes
run `task lint test:short`, and doc/Taskfile changes run
`task docs:agents:check`; every message is checked with commitlint.
Hooks see the working tree, not just the index -- stash unstaged changes
(`git stash -u --keep-index`) if they'd change the result. They can be skipped;
CI runs the same checks.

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

## Docs

`AGENTS.md` (and its `CLAUDE.md` symlink) is generated from
`scripts/gen-agents-md/AGENTS.md.tmpl`, the package docs and the Taskfile;
`task build` regenerates it, `task docs:agents:check` verifies it.

## Commit messages

Commits follow [Conventional Commits](https://www.conventionalcommits.org),
`type(scope): subject`. [git-cliff](https://git-cliff.org) (`cliff.toml`)
derives the next version, `CHANGELOG.md` and the release notes from them.

| Type | Changelog section | Bump (pre-1.0) |
|---|---|---|
| `feat` | Features | minor |
| `fix`, `perf`, `refactor`, `docs`, `test`, `build`, `ci`, `chore`, `revert` | one each | patch |
| `!` after the type, or a `BREAKING CHANGE:` footer | flagged **breaking** | minor (major after 1.0) |

Use the package name as the scope. The subject becomes the changelog line
verbatim, so write it for users.

PRs are **rebase-merged**, so every commit lands on `main` and in the
changelog:

- Every commit must be conventional. commitlint (`.commitlint.yaml`) checks
  messages in the commit-msg hook and CI's `commits` job (`task lint:commits`
  checks `origin/main..HEAD`): header 10–72 chars, body and footer lines ≤100.
- Fold churn ("fix lint", "address review", `wip`) into the commit it belongs
  to: `git commit --fixup=<sha>` + `git rebase --autosquash origin/main`.
  Fixups pass locally; CI rejects them.
- Rebase onto `main`; no merge commits.
- Fix wording before merging -- once on `main`, a message is permanent.

Preview with `git cliff --unreleased` (notes) and `git cliff --bumped-version`.

## Releasing

A release is a `vX.Y.Z` tag: the Go module version and the trigger for the
binary release.

1. On a clean `main` in sync with `origin/main`, run `task release:prepare`. It
   switches to `release/vX.Y.Z` (reset to `main` if it already exists) and
   stages a new `## [X.Y.Z]` section at the top of `CHANGELOG.md`.
2. Edit that section to add anything commits don't say (a summary, upgrade
   notes). It is published as the GitHub release text and kept in
   `CHANGELOG.md`; later releases only add sections above it.
3. Run `task release:commit`. It commits `CHANGELOG.md` as a single
   `chore(release): vX.Y.Z` commit, force-pushes, and opens the PR (or updates
   the open one).
4. Review. The PR must stay **one commit** -- the release workflow keys on it
   being the last commit on `main`. For changes, amend it and force-push. If
   other PRs merge first, re-run steps 1-3 from the updated `main`.
5. Rebase-merge. `.github/workflows/release.yml` tags the commit, publishes
   `cwl-run`, `cwl-validate` and `cwl-inspect` for linux/darwin/windows ×
   amd64/arm64 to GitHub Releases via goreleaser (`.goreleaser.yaml`) with the
   section as notes, and warms the Go module proxy.

Don't push `v*` tags or `chore(release): v…` commits by hand -- either
publishes a module version. Binaries get their version from Go's build info;
no ldflags. To build archives locally: `goreleaser release --snapshot --clean`.

**If it goes wrong:** never move or delete a pushed tag (the module proxy caches
it forever, and a ruleset blocks it). A failure before the Tag step published
nothing -- fix and re-run. After it, re-run if transient, otherwise release a
patch, adding a [`retract`](https://go.dev/ref/mod#go-mod-file-retract) to
`go.mod` if the bad version must not be used.

**Versioning:** pre-1.0 there is no compatibility promise. v2+ needs the module
path `github.com/yardrail/cwl-go/v2`. One `go.mod`, so one tag for the repo.

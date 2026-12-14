# cwl-go

[![Go Reference](https://pkg.go.dev/badge/github.com/yardrail/cwl-go.svg)](https://pkg.go.dev/github.com/yardrail/cwl-go)
[![CI](https://github.com/yardrail/cwl-go/actions/workflows/ci.yml/badge.svg)](https://github.com/yardrail/cwl-go/actions/workflows/ci.yml)

A Go implementation of [CWL v1.2](https://www.commonwl.org/v1.2/) and
[Schema Salad v1.2](https://www.commonwl.org/v1.2/SchemaSalad.html).

`cwl-go` is a spec-compliant CWL engine that can parse, validate, and execute
CWL documents. It ships as a standalone Go module with no baked-in downstream
vocabulary, so it can be imported by anything that needs to work with CWL.

## Features

- **100% CWL v1.2 conformance** — 378/378 tests passing, including the
  required subset
- **CWL v1.0, v1.1, and v1.2** — documents declaring an older version are
  validated against that version's schema, then upgraded to v1.2 for execution
- **Full execution engine** — scatter (all three methods), conditionals
  (`when:`), subworkflows, Docker containers, CWL expressions
- **`cwltool:Loop` extension (opt-in)** — repeat a workflow step until
  `loopWhen` is false, with `loop`, `loopSource`/`valueFrom` and
  `outputMethod: last | all`, on CWL v1.2 documents. Enable with `-enable-ext`
  on the CLIs or `cwlcore.NewLoader(cwlcore.WithExtensions(cwlcore.Loop()))`
  in code. The CWL v1.3 `loop` field is not supported yet.
- **Suspension and resume** — durable workflow execution with serializable run
  state; a step that suspends inside a subworkflow, scatter or loop is listed
  by its full path and resumed by it
- **Standalone Schema Salad engine** — `pkg/salad` is CWL-agnostic and
  reusable for any Schema Salad-defined schema

## Installation

### CLI tools

```sh
go install github.com/yardrail/cwl-go/cmd/cwl-run@latest
go install github.com/yardrail/cwl-go/cmd/cwl-validate@latest
go install github.com/yardrail/cwl-go/cmd/cwl-inspect@latest
```

### As a library

```sh
go get github.com/yardrail/cwl-go
```

Every document is loaded through a `cwlcore.Loader`, which fixes the
extensions, validation options and fetcher for everything it loads and decodes:

```go
loader, err := cwlcore.NewLoader(
	cwlcore.WithExtensions(cwlcore.Loop()), // optional: cwltool:Loop
	cwlcore.Strict(true),
	cwlcore.WithFetcher(salad.NewDefaultFetcher()), // read file:// and http(s)://
)
if err != nil {
	return err
}

process, err := loader.LoadFile(ctx, "workflow.cwl")
if err != nil {
	return err
}

runner, err := cwlexec.NewRunner(ctx, process, registry, cfg)
// ...
```

Host-defined classes described by a Schema Salad schema (on CWL v1.2 documents) are enabled with
`cwlcore.SchemaExtension(schema)` in the same `WithExtensions` list.

The fetcher reads every document the loader needs: the `LoadFile` target,
`$import` and `$include`, external `run:` targets and the existence checks of
link validation. Without `WithFetcher` the loader reads nothing: those fail
wrapping `salad.ErrFetchDenied`, while a self-contained document passed to
`Load` still loads. An embedding host that loads untrusted documents can pass
its own `salad.Fetcher` (for example one serving only the files it stores) and
know the loader does no other I/O.

`salad.NewDefaultFetcher()` reads any file and follows HTTP redirects, so it
is for trusted documents. It reads at most `salad.DefaultMaxBodyBytes` of a
response and follows `salad.DefaultMaxRedirects` redirects
(`salad.WithMaxBodyBytes`, `salad.WithMaxRedirects`), and it caches HTTP
responses on disk only with `salad.WithCacheDir`; fetchers given one directory
share its responses, so give each set of credentials its own.

The same holds when running: `cwlexec` reads File and Directory values (job
order and default Files, `loadContents`, listings, `secondaryFiles`, staged
inputs) only through `Config.OutputResolver` and, for job orders,
`cwlexec.WithJobFiles`. Without one every such read fails with
`cwlexec.ErrFileAccessDenied`; `cwlexec.LocalResolver()` reads the local disk:

```go
cfg := &cwlexec.Config{OutputResolver: cwlexec.LocalResolver()}
inputs, err := cwlexec.LoadJobOrder(ctx, absJobPath, process,
	cwlexec.WithJobFiles(cwlexec.LocalResolver()))
```

The local process and Docker executors still run a document's commands on the
host, so they are for trusted documents only.

## CLI tools

### cwl-run

A [cwl-runner](https://www.commonwl.org/v1.2/CommandLineTool.html#Executing_CWL_documents_and_tools)-compatible
entrypoint: execute a CWL document and print the output object to stdout.
This is the binary the `cwltest` conformance harness drives.

```sh
cwl-run workflow.cwl job.json
cwl-run -outdir results/ workflow.cwl job.json
cwl-run -no-container tool.cwl          # skip Docker, run commands on the host
cwl-run -no-compute-checksum tool.cwl   # outputs carry size, not a checksum read from the file
cwl-run -enable-ext loop.cwl job.json   # accept the cwltool:Loop extension
```

### cwl-validate

Validate one or more CWL documents against the embedded schema for the CWL
version they declare. Useful in CI pipelines and editor integrations.

```sh
cwl-validate tool.cwl workflow.cwl
cwl-validate -strict tool.cwl           # promote advisory diagnostics to errors
cwl-validate -enable-ext loop.cwl       # accept the cwltool:Loop extension
```

`-strict` is recommended for CI — without it, typo'd field names are silently
discarded per the CWL spec.

### cwl-inspect

Dump the parsed intermediate representation of a CWL document at any stage of
the loading pipeline. Output is deterministic (byte-identical across runs), so
diffs work.

```sh
cwl-inspect tool.cwl                    # default: typed cwlcore model (JSON)
cwl-inspect -stage parsed tool.cwl      # raw YAML parse tree
cwl-inspect -stage resolved tool.cwl    # after $import/$include and identifier resolution
cwl-inspect -stage graph tool.cwl       # all top-level processes
cwl-inspect -stage scope tool.cwl       # requirements/hints with provenance
```

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md) for how to build, test, lint, and run
the conformance suite.

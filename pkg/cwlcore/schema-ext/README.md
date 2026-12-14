# cwlcore/schema-ext

Extension schemas the engine implements, `go:embed`'d and merged onto the CWL
v1.2 schema only when a `cwlcore.Loader` enables them.

## `cwltool-loop.yml`

The `LoopInput` and `Loop` records of the `cwltool:Loop` extension, excerpted
from [`src/cwltool/extensions-v1.2.yml`](https://github.com/common-workflow-language/cwltool/blob/9e08ffe5c7a378d854ef82d931ab7dceea53a93c/src/cwltool/extensions-v1.2.yml#L129-L247)
in [cwltool](https://github.com/common-workflow-language/cwltool) at commit
`9e08ffe5c7a378d854ef82d931ab7dceea53a93c`. Enabled by
`cwlcore.NewLoader(cwlcore.WithExtensions(cwlcore.Loop()))`, which merges it
onto the v1.2 schema and turns on the loop's decode rules together; documents
declaring v1.0 or v1.1 are validated and decoded without it, and a loop
requirement in one is rejected, as it is by a loader without the extension. A
`cwlcore.SchemaExtension` that defines the loop classes is rejected.

Changes from upstream:

- Only the two loop records are kept, and the `$import` of the CWL schema is
  dropped: the file is merged onto the vendored v1.2 schema instead.
- `outputMethod` is declared optional, so a document may omit it and get its
  declared default, `last`. Python's schema-salad fills an absent field from its
  default before validating it; `pkg/salad` does not, so without this change
  the field would be required.
- The `LoopOutputModes` enum also accepts `last_iteration` and
  `all_iterations`, the CWL v1.3 spellings of `last` and `all`. They are
  normalised when the document is decoded.

cwltool is licensed under the Apache License, Version 2.0; a copy is in
[`LICENSE.txt`](LICENSE.txt). The excerpt keeps that license.

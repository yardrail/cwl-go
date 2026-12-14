// Package cwlcore implements the CWL v1.2 typed object model: schema loading,
// version upgrade, typed decoding, requirement scoping, format validation,
// and expression evaluation.
//
// # Loading
//
// Every document is loaded and decoded through a [Loader], built once with [NewLoader] and reused; it
// is immutable and safe for concurrent use. Its options fix the [Extension] set ([Loop], and
// [SchemaExtension] for host classes described by a Schema Salad schema), the validation options
// ([Strict], [WithValidateOptions]) and the fetcher ([WithFetcher]) for everything it loads:
//
//	loader, err := cwlcore.NewLoader(
//		cwlcore.WithExtensions(cwlcore.Loop()),
//		cwlcore.Strict(true),
//		cwlcore.WithFetcher(salad.NewDefaultFetcher()),
//	)
//	...
//	process, err := loader.LoadFile(ctx, "workflow.cwl")
//
// # Fetching
//
// A Loader reads every document through its fetcher: the [Loader.LoadFile] target, $import and
// $include, external run: targets and the existence checks of link validation. Without [WithFetcher] it
// reads nothing; each of those fails wrapping [salad.ErrFetchDenied], while a self-contained document
// still loads. [salad.NewDefaultFetcher] reads file:// and http(s)://; an embedding host can supply its
// own [salad.Fetcher]. Decoding never fetches, and a process records its document's $namespaces and
// $schemas ([ProcessBase.Namespaces], [ProcessBase.Schemas]) so nothing re-reads the document later.
//
// [Loader.LoadDocument] and [Loader.LoadFileDocument] stop before decoding and return a [Document]: the
// resolved tree in v1.2 form, bound to its loader, which decodes with [Document.Decode],
// [Document.DecodeAll] and [Document.DecodeNode]. A tree resolved elsewhere becomes a Document only
// through [Loader.Adopt]. Every process decoded this way reports its loader ([Process.Loader]), so
// anything decoded on its behalf later, such as job-order requirements in cwlexec, sees the same
// extensions. There are no package-level load or decode functions and no exported default loader, so no
// path can decode with fewer extensions than its loader has. Tests in this package
// (api_nocompile_test.go and api_shape_test.go) check the exported API of the module's library packages
// for other ways in; see their comments for what they cannot check.
//
// Extensions apply to documents declaring CWL v1.2 (or no version). Such a document is validated against
// the v1.2 schema with the loader's extensions merged in. A document declaring v1.0 or v1.1 is validated
// against that version's own schema, with no extension, and decoded without extension hooks; a
// cwltool:Loop requirement in one is rejected, never kept raw. Every document is then upgraded to v1.2.
package cwlcore

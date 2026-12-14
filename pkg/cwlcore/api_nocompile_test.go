package cwlcore

import (
	"strings"
	"testing"
)

// The mistakes issue #42 was about must not compile: decoding without a loader, a package-level load, a
// raw salad tree passing for a loaded document, half an extension, per-call options, and an extension
// implemented outside this package. Each snippet is type-checked against the real package; the control
// snippet uses the API as intended and must check cleanly, so a broken template cannot pass as a refusal.

// snippetTemplate wraps a case's declarations and function body. Its parameters give the body something
// of every type it needs without declaring variables it might leave unused.
const snippetTemplate = `package snippet

import (
	"context"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
	"github.com/yardrail/cwl-go/pkg/salad"
)

%DECLS%

func body(ctx context.Context, l *cwlcore.Loader, p cwlcore.Process, raw *salad.Document, node salad.Node,
	ls *salad.LoadedSchema, src []byte, base string) {
	_, _, _, _, _, _, _, _ = ctx, l, p, raw, node, ls, src, base

%BODY%
}
`

// renderSnippet fills the template.
func renderSnippet(decls, body string) string {
	return strings.NewReplacer("%DECLS%", decls, "%BODY%", body).Replace(snippetTemplate)
}

func TestAPIControlSnippetCompiles(t *testing.T) {
	t.Parallel()

	src := renderSnippet("", `
	loader, err := cwlcore.NewLoader(
		cwlcore.WithExtensions(cwlcore.Loop(), cwlcore.SchemaExtension(ls)),
		cwlcore.Strict(true),
		cwlcore.WithValidateOptions(salad.Strict(true)),
		cwlcore.WithFetcher(salad.NewDefaultFetcher()),
	)
	if err != nil {
		return
	}

	_, _ = loader.Load(ctx, src, base)
	_, _ = loader.LoadFile(ctx, base)
	_, _ = loader.DecodeNode(node)
	_, _ = loader.Schema(cwlcore.CWLVersionV10)
	_ = loader.Extensions()

	doc, err := loader.LoadDocument(ctx, src, base)
	if err != nil {
		return
	}

	_, _ = doc.Decode()
	_, _ = doc.DecodeAll()
	_, _ = doc.DecodeNode(doc.Root())
	_, _, _ = doc.Metadata(), doc.BaseURI(), doc.DeclaredVersion()
	_ = doc.Loader()

	doc, err = loader.LoadFileDocument(ctx, base)
	if err != nil {
		return
	}

	_, _ = loader.Adopt(raw)
	_, _ = p.Loader().DecodeNode(node)
	_ = cwlcore.Upgrade(raw, cwlcore.DeclaredVersion(node))
	_ = loader.Fetcher()
	_ = salad.NewLoader(salad.DenyFetcher(), salad.WithSkipLinkCheck(true))
	_, _ = salad.LoadSchema(nil, base)
	_, _ = salad.LoadExtensionSchema(loader.Fetcher(), base)
	_, _ = ls.LoadAndValidate(loader.Fetcher(), base)
	_ = ls.NewLoader(salad.DenyFetcher())
`)

	errs := typeCheck(t, src)
	if len(errs) != 0 {
		t.Fatalf("the control snippet does not type-check: %v\n%s", errs, src)
	}
}

// mistake is one snippet that must not type-check.
type mistake struct {
	name  string
	decls string
	body  string
	want  string
}

// mistakes are the snippets TestAPIMistakesDoNotCompile type-checks.
func mistakes() []mistake {
	return append(loadMistakes(), fetchMistakes()...)
}

// fetchMistakes are the ways of loading without choosing a fetcher, or choosing one per call.
func fetchMistakes() []mistake {
	return []mistake{
		{
			name: "salad loader without a fetcher", body: `_ = salad.NewLoader(salad.WithSkipLinkCheck(true))`,
			want: "as salad.Fetcher value in argument to salad.NewLoader",
		},
		{
			name: "salad loader with no arguments", body: `_ = salad.NewLoader()`,
			want: "not enough arguments in call to salad.NewLoader",
		},
		{
			name: "fetcher as a salad loader option",
			body: `_ = salad.NewLoader(nil, salad.WithFetcher(salad.NewDefaultFetcher()))`,
			want: "undefined: salad.WithFetcher",
		},
		{
			name: "schema without a fetcher", body: `_, _ = salad.LoadSchema(base)`,
			want: "not enough arguments in call to salad.LoadSchema",
		},
		{
			name: "extension schema without a fetcher", body: `_, _ = salad.LoadExtensionSchema(base)`,
			want: "not enough arguments in call to salad.LoadExtensionSchema",
		},
		{
			name: "validate without a fetcher", body: `_, _ = ls.LoadAndValidate(base)`,
			want: "not enough arguments in call to ls.LoadAndValidate",
		},
		{
			name: "a schema's shared loader", body: `_ = ls.Loader`,
			want: "ls.Loader undefined",
		},
		{
			name: "a fetcher per call", body: `_, _ = l.LoadFile(ctx, base, salad.NewDefaultFetcher())`,
			want: "too many arguments in call to l.LoadFile",
		},
	}
}

// loadMistakes are the ways of loading or decoding around a Loader.
func loadMistakes() []mistake {
	return []mistake{
		{name: "decode without a loader", body: `_, _ = cwlcore.Decode(raw)`, want: "undefined: cwlcore.Decode"},
		{
			name: "decode all without a loader",
			body: `_, _ = cwlcore.DecodeAll(raw)`,
			want: "undefined: cwlcore.DecodeAll",
		},
		{
			name: "decode a node without a loader",
			body: `_, _ = cwlcore.DecodeNode(node)`,
			want: "undefined: cwlcore.DecodeNode",
		},
		{name: "package-level load", body: `_, _ = cwlcore.Load(ctx, src, base)`, want: "undefined: cwlcore.Load"},
		{
			name: "package-level load file",
			body: `_, _ = cwlcore.LoadFile(ctx, base)`,
			want: "undefined: cwlcore.LoadFile",
		},
		{
			name: "package-level load document", body: `_, _ = cwlcore.LoadDocument(ctx, src, base)`,
			want: "undefined: cwlcore.LoadDocument",
		},
		{
			name: "package-level load file document", body: `_, _ = cwlcore.LoadFileDocument(ctx, base)`,
			want: "undefined: cwlcore.LoadFileDocument",
		},
		{
			name: "raw tree out of a load",
			body: "var d *salad.Document\n\td, _ = l.LoadDocument(ctx, src, base)\n\t_ = d",
			want: "(value of type *cwlcore.Document) as *salad.Document value",
		},
		{
			name: "raw tree as a document", body: "var d *cwlcore.Document = raw\n\t_ = d",
			want: "as *cwlcore.Document value in variable declaration",
		},
		{
			name: "loop flag without its schema", body: `_, _ = cwlcore.NewLoader(cwlcore.WithLoopExtension())`,
			want: "undefined: cwlcore.WithLoopExtension",
		},
		{
			name: "premerged schema", body: `_, _ = cwlcore.NewLoader(cwlcore.WithPremergedSchema(ls))`,
			want: "undefined: cwlcore.WithPremergedSchema",
		},
		{
			name: "extension schema option", body: `_, _ = cwlcore.NewLoader(cwlcore.WithExtensionSchema(ls))`,
			want: "undefined: cwlcore.WithExtensionSchema",
		},
		{
			name: "merge extension schemas", body: `_, _ = cwlcore.MergeExtensionSchemas([]*salad.LoadedSchema{ls})`,
			want: "undefined: cwlcore.MergeExtensionSchemas",
		},
		{
			name: "loop schema",
			body: `_, _ = cwlcore.LoopExtensionSchema()`,
			want: "undefined: cwlcore.LoopExtensionSchema",
		},
		{
			name: "per-call options", body: `_, _ = l.Load(ctx, src, base, cwlcore.Strict(true))`,
			want: "too many arguments in call to l.Load",
		},
		{
			name: "per-call options on a file", body: `_, _ = l.LoadFile(ctx, base, cwlcore.Strict(true))`,
			want: "too many arguments in call to l.LoadFile",
		},
		{
			name: "per-call options on a document", body: `_, _ = l.LoadDocument(ctx, src, base, cwlcore.Strict(true))`,
			want: "too many arguments in call to l.LoadDocument",
		},
		{
			name: "per-call options on a file document",
			body: `_, _ = l.LoadFileDocument(ctx, base, cwlcore.Strict(true))`,
			want: "too many arguments in call to l.LoadFileDocument",
		},
		{
			name:  "extension implemented outside the package",
			decls: "type mine struct{}\n\nfunc (mine) Name() string { return \"\" }\n\nvar _ cwlcore.Extension = mine{}",
			body:  "",
			want:  "missing method spec",
		},
		{
			name: "process loader set from outside", body: `_ = cwlcore.ProcessBase{loader: l}`,
			want: "unexported field loader",
		},
	}
}

func TestAPIMistakesDoNotCompile(t *testing.T) {
	t.Parallel()

	for _, tc := range mistakes() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			checkMistake(t, tc)
		})
	}
}

// checkMistake type-checks one mistake. What must hold is that the case's own code fails to type-check,
// so the first error must be on its lines. The message is checked only loosely: go/types wording is not a
// compatibility promise.
func checkMistake(t *testing.T, tc mistake) {
	t.Helper()

	body := "\t" + tc.body
	src := renderSnippet(tc.decls, body)

	errs := typeCheck(t, src)
	if len(errs) == 0 {
		t.Fatalf("the snippet type-checks, want %q:\n%s", tc.want, src)
	}

	lines := snippetLines(src, tc.decls, body)
	if line := errs[0].Fset.Position(errs[0].Pos).Line; line < lines.first || line > lines.last {
		t.Fatalf("first error %q is on line %d, outside the case's lines %d-%d:\n%s",
			errs[0].Msg, line, lines.first, lines.last, src)
	}

	if !strings.Contains(errs[0].Msg, tc.want) {
		t.Logf("first error = %q; expected wording %q (go/types may have reworded it)", errs[0].Msg, tc.want)
	}
}

// lineRange is a span of lines, both ends included.
type lineRange struct {
	first int
	last  int
}

// snippetLines returns the first and last line of src that a case's declarations and body occupy.
func snippetLines(src, decls, body string) lineRange {
	var lines lineRange

	for _, part := range []string{decls, body} {
		at := strings.Index(src, part)
		if strings.TrimSpace(part) == "" || at < 0 {
			continue
		}

		start := strings.Count(src[:at], "\n") + 1
		end := start + strings.Count(part, "\n")

		if lines.first == 0 {
			lines.first = start
		}

		lines.last = end
	}

	return lines
}

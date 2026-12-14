package cwlcore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/yardrail/cwl-go/pkg/salad"
)

// loaderConfig collects the options a [Loader] is built from. NewLoader builds a fresh one per call and
// the options append copies into it, so the Loader can keep its slices without cloning them.
type loaderConfig struct {
	exts         []Extension
	validateOpts []salad.ValidateOption
	fetcher      salad.Fetcher
	fetcherSet   bool
}

// LoaderOption configures a [Loader].
type LoaderOption func(*loaderConfig)

// WithExtensions enables extensions on a [Loader]. Built-in extensions apply before host schemas, which
// merge in the order given; an extension given twice is enabled once. Options accumulate.
func WithExtensions(exts ...Extension) LoaderOption {
	return func(c *loaderConfig) {
		c.exts = append(c.exts, exts...)
	}
}

// WithValidateOptions passes salad validation options to the schema validator on every load, including
// the loads of external run: targets. Options accumulate.
func WithValidateOptions(opts ...salad.ValidateOption) LoaderOption {
	return func(c *loaderConfig) {
		c.validateOpts = append(c.validateOpts, opts...)
	}
}

// WithFetcher sets the fetcher a [Loader] reads every document through: the target of LoadFile and
// LoadFileDocument, $import and $include, external run: targets, and the existence checks of link
// validation. Without it the loader fetches nothing: any of those fails wrapping [salad.ErrFetchDenied],
// while a self-contained document still loads. Pass [salad.NewDefaultFetcher] for file:// and http(s)://
// access. A nil fetcher is [ErrInvalidOption]; the last WithFetcher wins.
func WithFetcher(f salad.Fetcher) LoaderOption {
	return func(c *loaderConfig) {
		c.fetcher, c.fetcherSet = f, true
	}
}

// Strict is shorthand for WithValidateOptions(salad.Strict(strict)).
func Strict(strict bool) LoaderOption {
	return WithValidateOptions(salad.Strict(strict))
}

// Errors a [Loader] and a [Document] report about themselves rather than about a document.
var (
	// ErrInvalidOption reports a nil [LoaderOption], or a nil fetcher given to [WithFetcher].
	ErrInvalidOption = errors.New("invalid loader option")
	// ErrUnbuiltLoader reports a Loader that [NewLoader] did not build (a zero value).
	ErrUnbuiltLoader = errors.New("the loader was not built with NewLoader")
	// ErrUnboundDocument reports a Document that no Loader produced (a zero value).
	ErrUnboundDocument = errors.New("the document was not produced by a Loader; use Loader.LoadDocument, " +
		"Loader.LoadFileDocument or Loader.Adopt")
)

// Loader loads and decodes CWL documents with one fixed set of extensions, validation options and
// fetcher, so every process and [Document] it produces carries the same settings. A Loader is immutable
// and safe for concurrent use; build one with [NewLoader] and reuse it.
//
// Every document a Loader reads goes through its fetcher ([WithFetcher]); without one it reads nothing.
// Decoding ([Loader.Adopt], [Loader.DecodeNode], [Document.Decode]) never fetches.
//
// Extensions apply to documents declaring CWL v1.2 (or no version). A document declaring v1.0 or v1.1 is
// validated against that version's own schema, with no extension merged in, and decoded with no
// extension hooks.
type Loader struct {
	// specs are the enabled extensions: built-ins first in a fixed order, then host schemas as given.
	specs []*extensionSpec
	// exts are the enabled extensions as the caller named them, in specs order.
	exts []Extension
	// validateOpts are passed to the schema validator on every load.
	validateOpts []salad.ValidateOption
	// fetcher reads every document the loader loads. Never nil.
	fetcher salad.Fetcher
	// v12 merges the extensions into the CWL v1.2 schema, once.
	v12 func() (*salad.LoadedSchema, error)
}

// NewLoader builds a loader. It merges the enabled extensions into the CWL v1.2 schema before
// returning, so an extension schema that does not merge fails here, wrapping [ErrInvalidExtension].
func NewLoader(opts ...LoaderOption) (*Loader, error) {
	cfg := &loaderConfig{exts: nil, validateOpts: nil, fetcher: salad.DenyFetcher(), fetcherSet: false}

	for i, o := range opts {
		if o == nil {
			return nil, fmt.Errorf("%w: option %d is nil", ErrInvalidOption, i)
		}

		o(cfg)
	}

	if cfg.fetcherSet && cfg.fetcher == nil {
		return nil, fmt.Errorf("%w: WithFetcher was given a nil fetcher", ErrInvalidOption)
	}

	specs, named, err := orderExtensions(cfg.exts)
	if err != nil {
		return nil, err
	}

	l := buildLoader(specs, named, cfg.validateOpts, cfg.fetcher)

	_, err = l.Schema(CWLVersionV12)
	if err != nil {
		return nil, err
	}

	return l, nil
}

// buildLoader assembles a loader from ordered, de-duplicated extensions and the fetcher it reads documents
// through, without merging any schema.
func buildLoader(
	specs []*extensionSpec, named []Extension, validateOpts []salad.ValidateOption, fetcher salad.Fetcher,
) *Loader {
	l := &Loader{specs: specs, exts: named, validateOpts: validateOpts, fetcher: fetcher, v12: nil}
	l.v12 = sync.OnceValues(l.mergeV12)

	return l
}

// builtinOrder is the fixed order built-in extensions apply in.
var builtinOrder = []*extensionSpec{loopSpec}

// orderExtensions resolves exts into specs, built-ins first in [builtinOrder], dropping duplicates.
func orderExtensions(exts []Extension) ([]*extensionSpec, []Extension, error) {
	type enabled struct {
		spec *extensionSpec
		ext  Extension
	}

	all := make([]enabled, 0, len(exts))
	seen := make(map[any]bool, len(exts))

	for i, ext := range exts {
		spec, err := specOf(ext)
		if err != nil {
			return nil, nil, fmt.Errorf("extension %d: %w", i, err)
		}

		if !seen[spec.key] {
			seen[spec.key] = true
			all = append(all, enabled{spec: spec, ext: ext})
		}
	}

	slices.SortStableFunc(all, func(a, b enabled) int {
		return builtinRank(a.spec) - builtinRank(b.spec)
	})

	specs := make([]*extensionSpec, 0, len(all))
	named := make([]Extension, 0, len(all))

	for _, e := range all {
		specs, named = append(specs, e.spec), append(named, e.ext)
	}

	return specs, named, nil
}

// builtinRank orders built-in extensions by [builtinOrder] ahead of every host extension.
func builtinRank(spec *extensionSpec) int {
	if i := slices.Index(builtinOrder, spec); i >= 0 {
		return i
	}

	return len(builtinOrder)
}

// Schema returns the schema the loader validates documents declaring version against. For v1.2 (or an
// empty version) that is the embedded CWL v1.2 schema with the loader's extensions merged in, merged
// once; for v1.0 and v1.1 it is that version's embedded schema alone. Older documents are validated
// without host schemas; pkg/salad does not check `class` names, so a host class in one decodes as a raw
// process. The result is shared and must not be modified.
func (l *Loader) Schema(version string) (*salad.LoadedSchema, error) {
	if !l.built() {
		return nil, ErrUnbuiltLoader
	}

	switch version {
	case "", CWLVersionV12:
		return l.v12()
	case CWLVersionV10, CWLVersionV11:
		return schemaFor(version)
	default:
		return nil, unsupportedVersion(version)
	}
}

// Extensions returns the enabled extensions, built-ins first, without duplicates. The slice is a copy.
func (l *Loader) Extensions() []Extension {
	if l == nil {
		return nil
	}

	return slices.Clone(l.exts)
}

// Fetcher returns the fetcher the loader reads documents through: the one given to [WithFetcher], or
// [salad.DenyFetcher]. Never nil: a Loader that [NewLoader] did not build (or a nil one) reports
// salad.DenyFetcher too.
func (l *Loader) Fetcher() salad.Fetcher {
	if l == nil || l.fetcher == nil {
		return salad.DenyFetcher()
	}

	return l.fetcher
}

// Load parses, validates, upgrades and decodes src into a typed process, following external run
// references. For a $graph document it returns the "#main" process. baseURI is the resolution base for
// relative references. A nil error guarantees a non-nil process.
func (l *Loader) Load(ctx context.Context, src []byte, baseURI string) (Process, error) {
	doc, err := l.LoadDocument(ctx, src, baseURI)
	if err != nil {
		return nil, err
	}

	return doc.resolve(ctx, "")
}

// LoadFile is [Loader.Load] reading from a file or URL. A fragment selects a $graph member.
func (l *Loader) LoadFile(ctx context.Context, uri string) (Process, error) {
	doc, err := l.LoadFileDocument(ctx, uri)
	if err != nil {
		return nil, err
	}

	return doc.resolve(ctx, fragmentPart(uri))
}

// LoadDocument parses src, validates it against the schema for the version it declares, and upgrades it
// to v1.2, without decoding.
func (l *Loader) LoadDocument(ctx context.Context, src []byte, baseURI string) (*Document, error) {
	if !l.built() {
		return nil, ErrUnbuiltLoader
	}

	err := ctx.Err()
	if err != nil {
		return nil, err
	}

	parsed, err := salad.Parse(baseURI, src)
	if err != nil {
		return nil, err
	}

	return l.resolve(parsed, baseURI)
}

// LoadFileDocument is [Loader.LoadDocument] reading from a file or URL. A fragment is ignored.
func (l *Loader) LoadFileDocument(ctx context.Context, uri string) (*Document, error) {
	if !l.built() {
		return nil, ErrUnbuiltLoader
	}

	err := ctx.Err()
	if err != nil {
		return nil, err
	}

	url, src, err := l.fetch(documentPart(uri))
	if err != nil {
		return nil, err
	}

	parsed, err := salad.Parse(url, src)
	if err != nil {
		return nil, err
	}

	return l.resolve(parsed, url)
}

// Adopt binds a salad document to the loader without validating it. The caller vouches that the tree is
// resolved and in v1.2 form; a document declaring an earlier version must go through [Upgrade] first.
// Class lookups use the loader's v1.2 schema.
//
// Adopt rejects a tree whose root, or any $graph member, declares a cwlVersion other than v1.2. Resolving
// a $graph document drops its top-level cwlVersion, so for such a tree only the members' own declarations
// can be checked. The Document keeps its own copy of doc, so reassigning doc's fields afterwards does not
// change it; the nodes are shared, which is safe because salad nodes are immutable.
func (l *Loader) Adopt(doc *salad.Document) (*Document, error) {
	if !l.built() {
		return nil, ErrUnbuiltLoader
	}

	if doc == nil || doc.Root == nil {
		return nil, errNoDocument
	}

	declared, err := adoptableVersion(doc.Root)
	if err != nil {
		return nil, err
	}

	loaded, err := l.Schema(CWLVersionV12)
	if err != nil {
		return nil, err
	}

	adopted := &salad.Document{Root: doc.Root, Metadata: doc.Metadata, BaseURI: doc.BaseURI}

	return &Document{loader: l, doc: adopted, schema: loaded, declared: declared}, nil
}

// DecodeNode decodes a single process node that is not part of a [Document], such as one synthesized at
// run time, with the loader's extensions, as a v1.2 node. Class lookups use the loader's v1.2 schema.
// Run references are not linked.
func (l *Loader) DecodeNode(node salad.Node) (Process, error) {
	loaded, err := l.Schema(CWLVersionV12)
	if err != nil {
		return nil, err
	}

	return l.decoder(loaded, "").single(node)
}

// built reports whether NewLoader (or the base loader) built l, rather than it being a zero value.
func (l *Loader) built() bool {
	return l != nil && l.v12 != nil
}

// mergeV12 merges the loader's host schemas onto the memoized built-in v1.2 schema.
func (l *Loader) mergeV12() (*salad.LoadedSchema, error) {
	loaded, err := builtinBase(l.specs)
	if err != nil {
		return nil, err
	}

	for _, spec := range l.specs {
		if spec.builtin {
			continue
		}

		ext, err := spec.schema()
		if err != nil {
			return nil, err
		}

		loaded, err = salad.MergeSchemas(loaded, ext)
		if err != nil {
			return nil, fmt.Errorf("%w: merging the %s into the CWL %s schema: %w",
				ErrInvalidExtension, spec.name, CWLVersionV12, err)
		}
	}

	return loaded, nil
}

// resolve validates a parsed document against the schema for its declared version and upgrades it.
func (l *Loader) resolve(parsed salad.Node, baseURI string) (*Document, error) {
	version := DeclaredVersion(parsed)

	loaded, err := l.Schema(version)
	if err != nil {
		return nil, err
	}

	doc, err := loaded.NewLoader(l.fetcher).LoadNode(parsed, baseURI)
	if err != nil {
		return nil, err
	}

	invalid := loaded.Schema.Validate(doc.Root, l.validateOpts...)
	if invalid != nil {
		return nil, invalidDocument(baseURI, version, invalid)
	}

	return &Document{loader: l, doc: Upgrade(doc, version), schema: loaded, declared: version}, nil
}

// decoder starts one decode run with the loader's extensions, for a document that declared the given
// version. It is the only way to build a decoder.
func (l *Loader) decoder(schema *salad.LoadedSchema, declared string) *decoder {
	return &decoder{
		errs:     make([]*salad.Error, 0),
		causes:   nil,
		loader:   l,
		schema:   schema,
		declared: declared,
		vocab:    vocabulary{namespaces: nil, schemas: nil},
	}
}

// builtinBases memoizes, process-wide, the CWL v1.2 schema merged with each set of built-in extensions,
// keyed by their names in [builtinOrder], so loaders enabling the same built-ins share one merge.
var builtinBases sync.Map // string -> func() (*salad.LoadedSchema, error)

// builtinBase returns the CWL v1.2 schema with the built-in extensions among specs merged in.
func builtinBase(specs []*extensionSpec) (*salad.LoadedSchema, error) {
	builtins := make([]*extensionSpec, 0, len(builtinOrder))
	names := make([]string, 0, len(builtinOrder))

	for _, spec := range specs {
		if spec.builtin {
			builtins, names = append(builtins, spec), append(names, spec.name)
		}
	}

	if len(builtins) == 0 {
		return cwlSchemaV12()
	}

	merge := sync.OnceValues(func() (*salad.LoadedSchema, error) { return mergeBuiltins(builtins) })
	memo, _ := builtinBases.LoadOrStore(strings.Join(names, "+"), merge)

	stored, ok := memo.(func() (*salad.LoadedSchema, error))
	if !ok {
		return merge()
	}

	return stored()
}

// mergeBuiltins merges built-in extensions' schemas onto the CWL v1.2 schema.
func mergeBuiltins(builtins []*extensionSpec) (*salad.LoadedSchema, error) {
	loaded, err := cwlSchemaV12()
	if err != nil {
		return nil, err
	}

	for _, spec := range builtins {
		ext, err := spec.schema()
		if err != nil {
			return nil, err
		}

		loaded, err = salad.MergeSchemas(loaded, ext)
		if err != nil {
			return nil, fmt.Errorf("merging the %s into the CWL %s schema: %w", spec.name, CWLVersionV12, err)
		}
	}

	return loaded, nil
}

// baseLoader is the loader with no extensions, default validation and no fetching. Its v1.2 schema is the
// memoized embedded one. It decodes type references (which no extension affects) and stands behind
// processes built in code, which therefore cannot load anything through their Loader. Only
// [ProcessBase.Loader] and the SchemaDefRequirement resolver may use it; a test enforces that.
var baseLoader = sync.OnceValue(func() *Loader {
	return buildLoader(nil, nil, nil, salad.DenyFetcher())
})

// errNoDocument reports a nil document, or one with no root, handed to [Loader.Adopt].
var errNoDocument = errors.New("there is no document to adopt")

// adoptableVersion returns the version a tree declares, failing when its root or any $graph member
// declares one other than v1.2.
func adoptableVersion(root salad.Node) (string, error) {
	declared := DeclaredVersion(root)
	versions := []string{declared}

	nodes, isGraph := graphNodes(root)
	if isGraph {
		for _, node := range nodes {
			versions = append(versions, DeclaredVersion(node))
		}
	}

	for _, version := range versions {
		if version != "" && version != CWLVersionV12 {
			return "", fmt.Errorf("%w: the document declares cwlVersion %s; Adopt takes documents in %s form, "+
				"so upgrade it first with Upgrade", ErrUnsupportedVersion, version, CWLVersionV12)
		}
	}

	return declared, nil
}

package cwlcore

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yardrail/cwl-go/pkg/salad"
)

// testLoader builds a loader with exts enabled and fails the test if it cannot.
func testLoader(t *testing.T, opts ...LoaderOption) *Loader {
	t.Helper()

	l, err := NewLoader(opts...)
	if err != nil {
		t.Fatalf("NewLoader: %v", err)
	}

	return l
}

// fileLoader is [testLoader] reading file:// and http(s):// through the built-in fetcher.
func fileLoader(t *testing.T, opts ...LoaderOption) *Loader {
	t.Helper()

	return testLoader(t, append([]LoaderOption{WithFetcher(salad.NewDefaultFetcher())}, opts...)...)
}

// loadExtensionSchemaSource writes src as an extension schema and loads it with salad.LoadExtensionSchema.
func loadExtensionSchemaSource(t *testing.T, src string) *salad.LoadedSchema {
	t.Helper()

	dir := t.TempDir()

	err := os.WriteFile(filepath.Join(dir, "ext.yml"), []byte(src), 0o600)
	if err != nil {
		t.Fatalf("writing extension schema: %v", err)
	}

	mount := "file://" + filepath.ToSlash(dir) + "/"

	ls, err := salad.LoadExtensionSchema(salad.NewFSFetcher(os.DirFS(dir), mount), mount+"ext.yml")
	if err != nil {
		t.Fatalf("loading extension schema: %v", err)
	}

	return ls
}

// unmergeableSchema loads on its own but cannot merge: it re-specifies Workflow's class field with a type
// that does not narrow the inherited one.
const unmergeableSchema = `$base: "https://example.com/broken#"
$namespaces:
  cwl: "https://w3id.org/cwl/cwl#"
$graph:
- name: Broken
  type: record
  extends: "https://w3id.org/cwl/cwl#Workflow"
  fields:
    - name: class
      type: int
`

// actionSchema declares one Process subclass that merges into every CWL version's schema.
const actionSchema = `$base: "https://example.com/action#"
$namespaces:
  cwl: "https://w3id.org/cwl/cwl#"
$graph:
- name: Action
  type: record
  extends: "https://w3id.org/cwl/cwl#Process"
  documentRoot: true
  fields:
    - name: class
      type: {type: enum, symbols: ["https://example.com/action#Action"]}
      jsonldPredicate:
        _id: "@type"
        _type: "@vocab"
`

func TestNewLoaderCollapsesDuplicateExtensions(t *testing.T) {
	t.Parallel()

	host := loadExtensionSchema(t)

	tests := []struct {
		name  string
		exts  []Extension
		names []string
	}{
		{name: "none", exts: nil, names: nil},
		{name: "loop twice", exts: []Extension{Loop(), Loop()}, names: []string{Loop().Name()}},
		{
			name:  "one host schema twice",
			exts:  []Extension{SchemaExtension(host), SchemaExtension(host)},
			names: []string{SchemaExtension(host).Name()},
		},
		{
			name:  "built-ins come first",
			exts:  []Extension{SchemaExtension(host), Loop()},
			names: []string{Loop().Name(), SchemaExtension(host).Name()},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := testLoader(t, WithExtensions(tc.exts...)).Extensions()

			names := make([]string, 0, len(got))
			for _, ext := range got {
				names = append(names, ext.Name())
			}

			assertEqual(t, "len(Extensions())", len(names), len(tc.names))

			for i := range min(len(names), len(tc.names)) {
				assertEqual(t, "Extensions()[i].Name()", names[i], tc.names[i])
			}
		})
	}
}

func TestNewLoaderRejectsInvalidExtensions(t *testing.T) {
	t.Parallel()

	noSchemaDoc := &salad.LoadedSchema{Schema: nil, Context: nil, Metadata: nil, SchemaDoc: nil}

	tests := []struct {
		name string
		ext  Extension
	}{
		{name: "nil extension", ext: nil},
		{name: "nil schema", ext: SchemaExtension(nil)},
		{name: "schema without SchemaDoc", ext: SchemaExtension(noSchemaDoc)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			l, err := NewLoader(WithExtensions(Loop(), tc.ext))
			if !errors.Is(err, ErrInvalidExtension) {
				t.Fatalf("NewLoader = %v, %v; want an error wrapping ErrInvalidExtension", l, err)
			}
		})
	}
}

func TestNewLoaderFailsOnASchemaThatDoesNotMerge(t *testing.T) {
	t.Parallel()

	broken := loadExtensionSchemaSource(t, unmergeableSchema)

	_, err := NewLoader(WithExtensions(SchemaExtension(broken)))
	if !errors.Is(err, ErrInvalidExtension) {
		t.Fatalf("NewLoader = %v, want an error wrapping ErrInvalidExtension", err)
	}

	for _, want := range []string{"does not narrow", "schema extension https://example.com/broken#", CWLVersionV12} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("NewLoader error %q does not mention %q", err, want)
		}
	}
}

func TestLoaderSchemaIsMergedOncePerVersion(t *testing.T) {
	t.Parallel()

	l := testLoader(t, WithExtensions(Loop(), SchemaExtension(loadExtensionSchemaSource(t, actionSchema))))

	for _, version := range []string{CWLVersionV10, CWLVersionV11, CWLVersionV12} {
		first, err := l.Schema(version)
		if err != nil {
			t.Fatalf("Schema(%s): %v", version, err)
		}

		second, err := l.Schema(version)
		if err != nil {
			t.Fatalf("Schema(%s) again: %v", version, err)
		}

		if first != second {
			t.Errorf("Schema(%s) merged twice", version)
		}
	}

	empty, err := l.Schema("")
	if err != nil {
		t.Fatalf(`Schema(""): %v`, err)
	}

	v12, err := l.Schema(CWLVersionV12)
	if err != nil {
		t.Fatalf("Schema(v1.2): %v", err)
	}

	if empty != v12 {
		t.Error(`Schema("") is not the v1.2 schema`)
	}
}

func TestLoaderSchemaRejectsAnUnknownVersion(t *testing.T) {
	t.Parallel()

	_, err := testLoader(t).Schema("v9")
	if !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("Schema(v9) = %v, want ErrUnsupportedVersion", err)
	}
}

func TestLoaderSchemaMergesTheLoopIntoV12Only(t *testing.T) {
	t.Parallel()

	l := testLoader(t, WithExtensions(Loop()))

	tests := []struct {
		version string
		loop    bool
	}{
		{version: CWLVersionV10, loop: false},
		{version: CWLVersionV11, loop: false},
		{version: CWLVersionV12, loop: true},
	}

	for _, tc := range tests {
		t.Run(tc.version, func(t *testing.T) {
			t.Parallel()

			loaded, err := l.Schema(tc.version)
			if err != nil {
				t.Fatalf("Schema(%s): %v", tc.version, err)
			}

			_, has := loaded.Schema.Type(ClassLoop)
			assertEqual(t, "schema declares cwltool:Loop", has, tc.loop)
		})
	}
}

func TestProcessBuiltInCodeReportsTheBaseLoader(t *testing.T) {
	t.Parallel()

	tool := &CommandLineTool{}
	tool.ID = "tool"

	l := tool.Loader()
	if l == nil {
		t.Fatal("Loader() of a process built in code is nil")
	}

	assertEqual(t, "len(Extensions())", len(l.Extensions()), 0)

	if tool.Loader() != l {
		t.Error("Loader() of a process built in code is not stable")
	}
}

func TestLoaderDecodeNodeBindsTheLoader(t *testing.T) {
	t.Parallel()

	l := testLoader(t, WithExtensions(Loop()))

	root, err := salad.Parse("node.cwl", []byte("class: Operation\ninputs: []\noutputs: []\n"))
	if err != nil {
		t.Fatalf("parsing: %v", err)
	}

	process, err := l.DecodeNode(root)
	if err != nil {
		t.Fatalf("DecodeNode: %v", err)
	}

	if process.Loader() != l {
		t.Error("a process decoded by Loader.DecodeNode does not report that loader")
	}
}

// plainTool is a minimal tool declaring version.
func plainTool(version string) []byte {
	return []byte("cwlVersion: " + version + "\nclass: CommandLineTool\nbaseCommand: echo\ninputs: []\noutputs: []\n")
}

func TestLoaderWithNoOptionsLoadsEveryVersion(t *testing.T) {
	t.Parallel()

	l := testLoader(t)

	for _, version := range []string{CWLVersionV10, CWLVersionV11, CWLVersionV12} {
		doc, err := l.LoadDocument(t.Context(), plainTool(version), "file:///tool.cwl")
		if err != nil {
			t.Fatalf("LoadDocument(%s): %v", version, err)
		}

		assertEqual(t, "DeclaredVersion()", doc.DeclaredVersion(), version)
		assertEqual(t, "upgraded cwlVersion", DeclaredVersion(doc.Root()), CWLVersionV12)

		process, err := doc.Decode()
		if err != nil {
			t.Fatalf("Decode(%s): %v", version, err)
		}

		if process.Loader() != l || doc.Loader() != l {
			t.Errorf("%s: the document or its process does not report the loader", version)
		}
	}
}

func TestLoaderIsSafeForConcurrentUse(t *testing.T) {
	t.Parallel()

	l := testLoader(t, WithExtensions(Loop(), SchemaExtension(loadExtensionSchemaSource(t, actionSchema))))
	versions := []string{CWLVersionV10, CWLVersionV11, CWLVersionV12}
	errs := make(chan error, 64)

	for i := range 64 {
		go func() {
			_, err := l.Load(t.Context(), plainTool(versions[i%len(versions)]), "file:///tool.cwl")
			errs <- err
		}()
	}

	for range 64 {
		err := <-errs
		if err != nil {
			t.Errorf("Load: %v", err)
		}
	}
}

func TestStrictReachesExternalRunTargets(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeFixture(t, filepath.Join(dir, "child.cwl"),
		"cwlVersion: v1.2\nclass: Operation\ninputs: []\noutputs: []\nbogus: 1\n")
	writeFixture(t, filepath.Join(dir, "parent.cwl"), `cwlVersion: v1.2
class: Workflow
requirements: {SubworkflowFeatureRequirement: {}}
inputs: []
outputs: []
steps:
  outer:
    run: child.cwl
    in: []
    out: []
`)

	for _, strict := range []bool{false, true} {
		_, err := fileLoader(t, Strict(strict)).LoadFile(t.Context(), filepath.Join(dir, "parent.cwl"))
		if strict != (err != nil) {
			t.Errorf("Strict(%t): LoadFile = %v, want refused = %t", strict, err, strict)
		}
	}
}

// adoptURI is the base URI of the trees the Adopt tests parse.
const adoptURI = "file:///adopt.cwl"

func TestAdoptRejects(t *testing.T) {
	t.Parallel()

	v10, err := salad.Parse(adoptURI, plainTool(CWLVersionV10))
	if err != nil {
		t.Fatalf("parsing: %v", err)
	}

	tree := func(version string) *salad.Document {
		root, parseErr := salad.Parse(adoptURI, plainTool(version))
		if parseErr != nil {
			t.Fatalf("parsing: %v", parseErr)
		}

		return &salad.Document{Root: root, Metadata: nil, BaseURI: adoptURI}
	}

	tests := []struct {
		name        string
		doc         *salad.Document
		unsupported bool
	}{
		{name: "nil document", doc: nil, unsupported: false},
		{name: "nil root", doc: &salad.Document{Root: nil, Metadata: nil, BaseURI: "x.cwl"}, unsupported: false},
		{name: "v1.0 tree", doc: &salad.Document{Root: v10, Metadata: nil, BaseURI: adoptURI}, unsupported: true},
		{name: "v1.1 tree", doc: tree(CWLVersionV11), unsupported: true},
		{name: "unknown version", doc: tree("v1.3"), unsupported: true},
		{name: "resolved v1.0 graph", doc: resolvedGraph(t, CWLVersionV10), unsupported: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := testLoader(t).Adopt(tc.doc)
			if err == nil {
				t.Fatal("Adopt accepted the document")
			}

			assertEqual(
				t,
				"errors.Is(err, ErrUnsupportedVersion)",
				errors.Is(err, ErrUnsupportedVersion),
				tc.unsupported,
			)
		})
	}
}

func TestAdoptAcceptsAnUpgradedTree(t *testing.T) {
	t.Parallel()

	root, err := salad.Parse(adoptURI, plainTool(CWLVersionV10))
	if err != nil {
		t.Fatalf("parsing: %v", err)
	}

	doc, err := testLoader(
		t,
	).Adopt(Upgrade(&salad.Document{Root: root, Metadata: nil, BaseURI: adoptURI}, CWLVersionV10))
	if err != nil {
		t.Fatalf("Adopt: %v", err)
	}

	assertEqual(t, "DeclaredVersion()", doc.DeclaredVersion(), CWLVersionV12)
}

func TestZeroValuesRefuseToDecode(t *testing.T) {
	t.Parallel()

	var (
		loader   Loader
		document Document
	)

	_, err := loader.Load(t.Context(), plainTool(CWLVersionV12), adoptURI)
	if !errors.Is(err, ErrUnbuiltLoader) {
		t.Errorf("zero Loader: Load = %v, want ErrUnbuiltLoader", err)
	}

	_, err = loader.DecodeNode(nil)
	if !errors.Is(err, ErrUnbuiltLoader) {
		t.Errorf("zero Loader: DecodeNode = %v, want ErrUnbuiltLoader", err)
	}

	_, err = document.Decode()
	if !errors.Is(err, ErrUnboundDocument) {
		t.Errorf("zero Document: Decode = %v, want ErrUnboundDocument", err)
	}

	_, err = document.DecodeAll()
	if !errors.Is(err, ErrUnboundDocument) {
		t.Errorf("zero Document: DecodeAll = %v, want ErrUnboundDocument", err)
	}

	_, err = document.DecodeNode(nil)
	if !errors.Is(err, ErrUnboundDocument) {
		t.Errorf("zero Document: DecodeNode = %v, want ErrUnboundDocument", err)
	}

	if document.Root() != nil || document.BaseURI() != "" || document.Loader() != nil {
		t.Error("a zero Document reports a tree, base URI or loader")
	}
}

// resolvedGraph resolves a $graph document whose member declares version, as Adopt's callers would.
func resolvedGraph(t *testing.T, version string) *salad.Document {
	t.Helper()

	src := "$graph:\n- id: main\n  cwlVersion: " + version +
		"\n  class: CommandLineTool\n  baseCommand: echo\n  inputs: []\n  outputs: []\n"

	parsed, err := salad.Parse(adoptURI, []byte(src))
	if err != nil {
		t.Fatalf("parsing: %v", err)
	}

	loaded, err := schemaFor(version)
	if err != nil {
		t.Fatalf("schema %s: %v", version, err)
	}

	doc, err := loaded.NewLoader(nil).LoadNode(parsed, adoptURI)
	if err != nil {
		t.Fatalf("resolving: %v", err)
	}

	return doc
}

func TestAdoptKeepsItsOwnCopy(t *testing.T) {
	t.Parallel()

	raw := resolvedGraph(t, CWLVersionV12)
	metadata := salad.NewMapNode(salad.SourceLine{}, []salad.MapEntry{
		{Key: "$namespaces", Value: salad.NewMapNode(salad.SourceLine{}, nil)},
	})
	raw.Metadata = metadata

	doc, err := testLoader(t).Adopt(raw)
	if err != nil {
		t.Fatalf("Adopt: %v", err)
	}

	root := raw.Root
	raw.Root, raw.BaseURI, raw.Metadata = tree10(t), "file:///elsewhere.cwl", nil

	if doc.Root() != root || doc.BaseURI() != adoptURI || doc.Metadata() != metadata {
		t.Error("the adopted Document does not keep the tree, base URI and metadata it was given")
	}
}

// tree10 parses a v1.0 tool.
func tree10(t *testing.T) salad.Node {
	t.Helper()

	root, err := salad.Parse(adoptURI, plainTool(CWLVersionV10))
	if err != nil {
		t.Fatalf("parsing: %v", err)
	}

	return root
}

// hostWorkflowSchema subclasses Workflow, narrowing class to an enum. It merges into the v1.2 schema only:
// in v1.0 and v1.1 Workflow.class is a plain string, which an enum does not narrow.
const hostWorkflowSchema = `$base: "https://example.com/ext#"
$namespaces:
  cwl: "https://w3id.org/cwl/cwl#"
$graph:
- name: ExtWorkflow
  type: record
  extends: "https://w3id.org/cwl/cwl#Workflow"
  documentRoot: true
  fields:
    - name: class
      type: {type: enum, symbols: ["https://example.com/ext#ExtWorkflow"]}
      jsonldPredicate: {_id: "@type", _type: "@vocab"}
`

// hostWorkflowDoc uses the ExtWorkflow class, declaring version.
func hostWorkflowDoc(version string) []byte {
	return []byte("cwlVersion: " + version + `
$namespaces: {ext: "https://example.com/ext#"}
class: ext:ExtWorkflow
inputs: []
outputs: []
steps: []
`)
}

// TestHostSchemasApplyToV12Only checks that a host schema that cannot merge onto the v1.0 or v1.1 schema
// (a Workflow subclass) does not stop a loader from loading older documents: they are validated against
// their own version's schema, directly and as external run targets, and a host class in one decodes only
// as a raw process.
func TestHostSchemasApplyToV12Only(t *testing.T) {
	t.Parallel()

	l := fileLoader(t, WithExtensions(SchemaExtension(loadExtensionSchemaSource(t, hostWorkflowSchema))))

	for _, version := range []string{CWLVersionV10, CWLVersionV11} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()

			checkOlderVersionWithHostSchema(t, l, version)
		})
	}

	process, err := l.Load(t.Context(), hostWorkflowDoc(CWLVersionV12), "file:///ext.cwl")
	if err != nil {
		t.Fatalf("v1.2 document using the host class: %v", err)
	}

	if _, ok := process.(*ExtensionWorkflow); !ok {
		t.Errorf("process is %T, want *ExtensionWorkflow", process)
	}
}

// checkOlderVersionWithHostSchema checks a v1.0 or v1.1 tool loads through l directly and as an external
// run target, that l's schema for the version is the embedded one, and what becomes of a host class.
func checkOlderVersionWithHostSchema(t *testing.T, l *Loader, version string) {
	t.Helper()

	_, err := l.Load(t.Context(), plainTool(version), "file:///tool.cwl")
	if err != nil {
		t.Errorf("%s tool: %v", version, err)
	}

	dir := t.TempDir()
	writeFixture(t, filepath.Join(dir, "tool.cwl"), string(plainTool(version)))
	writeFixture(t, filepath.Join(dir, "parent.cwl"), `cwlVersion: v1.2
class: Workflow
requirements: {SubworkflowFeatureRequirement: {}}
inputs: []
outputs: []
steps:
  outer:
    run: tool.cwl
    in: []
    out: []
`)

	_, err = l.LoadFile(t.Context(), filepath.Join(dir, "parent.cwl"))
	if err != nil {
		t.Errorf("v1.2 parent running a %s tool: %v", version, err)
	}

	loaded, err := l.Schema(version)
	base, baseErr := schemaFor(version)

	if err != nil || baseErr != nil || loaded != base {
		t.Errorf("Schema(%s) is not the embedded %s schema (%v)", version, version, err)
	}

	// Workflow.class is a plain string in the v1.0 and v1.1 schemas, and pkg/salad does not check that
	// class names the record, so a Workflow-shaped document with a host class validates as a Workflow. No
	// host schema or hook applies to it: it decodes as a RawProcess, never an ExtensionWorkflow.
	for _, strict := range []bool{false, true} {
		process, loadErr := fileLoader(t, WithExtensions(l.Extensions()...), Strict(strict)).
			Load(t.Context(), hostWorkflowDoc(version), "file:///ext.cwl")
		if _, raw := process.(*RawProcess); loadErr != nil || !raw {
			t.Errorf("%s document using the host class (strict %t) = %T, %v; want a *RawProcess",
				version, strict, process, loadErr)
		}
	}
}

// TestTwoHostSchemasBothApply checks that two different host schemas are two extensions: both merge, and
// documents of either class load.
func TestTwoHostSchemasBothApply(t *testing.T) {
	t.Parallel()

	workflow := SchemaExtension(loadExtensionSchemaSource(t, hostWorkflowSchema))
	action := SchemaExtension(loadExtensionSchemaSource(t, actionSchema))
	actionDoc := []byte(`cwlVersion: v1.2
$namespaces: {act: "https://example.com/action#"}
class: act:Action
inputs: []
outputs: []
`)

	orders := map[string][]Extension{"workflow, action": {workflow, action}, "action, workflow": {action, workflow}}

	for name, exts := range orders {
		l := testLoader(t, WithExtensions(exts...), Strict(true))
		assertEqual(t, name+": len(Extensions())", len(l.Extensions()), 2)

		process, err := l.Load(t.Context(), hostWorkflowDoc(CWLVersionV12), "file:///ext.cwl")
		if _, ok := process.(*ExtensionWorkflow); err != nil || !ok {
			t.Errorf("%s: workflow document = %T, %v; want *ExtensionWorkflow", name, process, err)
		}

		process, err = l.Load(t.Context(), actionDoc, "file:///action.cwl")
		if raw, ok := process.(*RawProcess); err != nil || !ok || raw.ClassIRI != "Action" {
			t.Errorf("%s: action document = %#v, %v; want a raw Action", name, process, err)
		}
	}
}

func TestLoaderDecodeNodeKnowsHostClasses(t *testing.T) {
	t.Parallel()

	l := fileLoader(t, WithExtensions(SchemaExtension(loadExtensionSchemaSource(t, hostWorkflowSchema))))

	doc, err := l.LoadDocument(t.Context(), hostWorkflowDoc(CWLVersionV12), "file:///ext.cwl")
	if err != nil {
		t.Fatalf("LoadDocument: %v", err)
	}

	process, err := l.DecodeNode(doc.Root())
	if _, ok := process.(*ExtensionWorkflow); err != nil || !ok {
		t.Fatalf("DecodeNode = %T, %v; want *ExtensionWorkflow", process, err)
	}
}

func TestLoaderOptionsAccumulate(t *testing.T) {
	t.Parallel()

	host := SchemaExtension(loadExtensionSchemaSource(t, actionSchema))

	l := testLoader(t, WithExtensions(Loop()), WithExtensions(host), Strict(true), WithValidateOptions())
	assertEqual(t, "len(Extensions())", len(l.Extensions()), 2)

	bogus := []byte("cwlVersion: v1.2\nclass: Operation\ninputs: []\noutputs: []\nbogus: 1\n")

	_, err := l.Load(t.Context(), bogus, "file:///bogus.cwl")
	if err == nil {
		t.Error("a later WithValidateOptions dropped an earlier Strict(true)")
	}
}

func TestLoaderExtensionsIsACopy(t *testing.T) {
	t.Parallel()

	l := testLoader(t, WithExtensions(Loop()))
	l.Extensions()[0] = nil

	if l.Extensions()[0] == nil {
		t.Error("changing the slice Extensions returned changed the loader")
	}
}

func TestSchemaExtensionIsNamedByItsBase(t *testing.T) {
	t.Parallel()

	assertEqual(t, "Name()", SchemaExtension(loadExtensionSchemaSource(t, hostWorkflowSchema)).Name(),
		"schema extension https://example.com/ext#")
	assertEqual(t, "Name() of a nil schema", SchemaExtension(nil).Name(), "schema extension")
}

// wrapped embeds an Extension, the one way to implement the sealed interface outside this package.
type wrapped struct {
	Extension
}

func TestNewLoaderRejectsForeignExtensionsAndNilOptions(t *testing.T) {
	t.Parallel()

	for name, ext := range map[string]Extension{"embedded nil": wrapped{}, "embedded Loop": wrapped{Loop()}} {
		_, err := NewLoader(WithExtensions(ext))
		if !errors.Is(err, ErrInvalidExtension) {
			t.Errorf("%s: NewLoader = %v, want ErrInvalidExtension", name, err)
		}
	}

	_, err := NewLoader(Strict(true), nil)
	if !errors.Is(err, ErrInvalidOption) {
		t.Errorf("nil option: NewLoader = %v, want ErrInvalidOption", err)
	}
}

func TestZeroLoaderDoesNotFetch(t *testing.T) {
	t.Parallel()

	var loader Loader

	missing := filepath.Join(t.TempDir(), "absent.cwl")

	_, err := loader.LoadFile(t.Context(), missing)
	if !errors.Is(err, ErrUnbuiltLoader) {
		t.Errorf("zero Loader: LoadFile = %v, want ErrUnbuiltLoader before any fetch", err)
	}

	_, err = loader.LoadFileDocument(t.Context(), missing)
	if !errors.Is(err, ErrUnbuiltLoader) {
		t.Errorf("zero Loader: LoadFileDocument = %v, want ErrUnbuiltLoader before any fetch", err)
	}

	_, err = loader.Adopt(nil)
	if !errors.Is(err, ErrUnbuiltLoader) {
		t.Errorf("zero Loader: Adopt = %v, want ErrUnbuiltLoader", err)
	}
}

// TestBuiltinMergesAreShared checks that loaders enabling the same built-ins share one memoized merge.
func TestBuiltinMergesAreShared(t *testing.T) {
	t.Parallel()

	first, err := testLoader(t, WithExtensions(Loop())).Schema(CWLVersionV12)
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}

	second, err := testLoader(t, WithExtensions(Loop()), Strict(true)).Schema(CWLVersionV12)
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}

	if first != second {
		t.Error("two loaders with the same built-ins merged them twice")
	}
}

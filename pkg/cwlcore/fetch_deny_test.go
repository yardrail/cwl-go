package cwlcore

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/yardrail/cwl-go/pkg/salad"
)

// The fetch matrix: every way a CWL document can name another document, loaded through every Loader
// entry point, with a fetcher that denies, the built-in one, and one that serves from memory.

// canaryClass is the class of every canary file on disk. A load that reads a canary rather than going
// through the loader's fetcher reports it, which the matrix checks for.
const canaryClass = "CanaryBypass"

// canary is the content of every on-disk canary file: valid YAML that no fetcher in these tests serves.
const canary = "cwlVersion: v1.2\nclass: " + canaryClass + "\nid: x\n"

// fetchTargets are the documents the reference forms name, by file name.
var fetchTargets = map[string]string{
	"tool.cwl": "cwlVersion: v1.2\nclass: CommandLineTool\nid: x\nbaseCommand: echo\ninputs: []\noutputs: []\n",
	"hint.yml": "class: ResourceRequirement\ncoresMin: 1\n",
	"doc.txt":  "included text\n",
	"rec.yml":  "type: record\nname: Rec\nfields: [{name: a, type: string}]\n",
	"onto.rdf": "<rdf:RDF/>\n",
}

// fetchForm is one way a document refers to another.
type fetchForm struct {
	name string
	// src builds the referring document in the given version; ref is the directory URL (no trailing
	// slash) the targets live under.
	src func(version, ref string) string
	// fetches is false for a reference the loader never follows ($schemas).
	fetches bool
	// fileOnly marks a form whose target is always resolved against the document's own file base.
	fileOnly bool
}

// fetchForms lists every reference form the matrix covers.
var fetchForms = []fetchForm{
	{name: "$import", fetches: true, src: func(v, ref string) string {
		return fetchTool(v) + "inputs: []\noutputs: []\nhints: [{$import: " + ref + "/hint.yml}]\n"
	}},
	{name: "$include", fetches: true, src: func(v, ref string) string {
		return fetchTool(v) + "inputs: []\noutputs: []\ndoc: {$include: " + ref + "/doc.txt}\n"
	}},
	{name: "$import in SchemaDefRequirement", fetches: true, src: func(v, ref string) string {
		return fetchTool(v) + "inputs: []\noutputs: []\n" +
			"requirements: [{class: SchemaDefRequirement, types: [{$import: " + ref + "/rec.yml}]}]\n"
	}},
	{name: "run: URL", fetches: true, src: func(v, ref string) string {
		return fetchWorkflow(
			v,
		) + "inputs: []\noutputs: []\nsteps: {s: {run: \"" + ref + "/tool.cwl\", in: [], out: []}}\n"
	}},
	{name: "relative run:", fetches: true, fileOnly: true, src: func(v, _ string) string {
		return fetchWorkflow(v) + "inputs: []\noutputs: []\nsteps: {s: {run: tool.cwl, in: [], out: []}}\n"
	}},
	{name: "$base with a fragment run", fetches: true, src: func(v, ref string) string {
		return "$base: \"" + ref + "/tool.cwl\"\n" + fetchWorkflow(v) +
			"inputs: []\noutputs: []\nsteps: {s: {run: \"#x\", in: [], out: []}}\n"
	}},
	{name: "type: reference", fetches: true, src: func(v, ref string) string {
		return fetchTool(v) + "inputs: [{id: i, type: \"" + ref + "/rec.yml#Rec\"}]\noutputs: []\n"
	}},
	{name: "outputSource URL", fetches: true, src: func(v, ref string) string {
		return fetchWorkflow(
			v,
		) + "inputs: []\noutputs: [{id: o, type: Any, outputSource: \"" + ref + "/tool.cwl#s/o\"}]\n" +
			"steps: []\n"
	}},
	{name: "$schemas", fetches: false, src: func(v, ref string) string {
		return fetchTool(v) + "$schemas: [\"" + ref + "/onto.rdf\"]\ninputs: []\noutputs: []\n"
	}},
}

// fetchTool and fetchWorkflow open a document of the given version.
func fetchTool(version string) string {
	return "cwlVersion: " + version + "\nclass: CommandLineTool\nbaseCommand: echo\n"
}

func fetchWorkflow(version string) string {
	return "cwlVersion: " + version + "\nclass: Workflow\n"
}

// fetchFixture is a live server and a directory, both holding the reference targets.
type fetchFixture struct {
	server *httptest.Server
	hits   atomic.Int64
	// canaries holds a canary under every target name; valid holds the real targets.
	canaries, valid string
}

// newFetchFixture starts the server, which serves the real targets and counts every request.
func newFetchFixture(t *testing.T) *fetchFixture {
	t.Helper()

	f := &fetchFixture{canaries: t.TempDir(), valid: t.TempDir()}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)

		body, ok := fetchTargets[path.Base(r.URL.Path)]
		if !ok {
			http.NotFound(w, r)

			return
		}

		_, err := w.Write([]byte(body))
		if err != nil {
			t.Errorf("serving %s: %v", r.URL.Path, err)
		}
	}))
	t.Cleanup(f.server.Close)

	for name, body := range fetchTargets {
		writeFixture(t, filepath.Join(f.canaries, name), canary)
		writeFixture(t, filepath.Join(f.valid, name), body)
	}

	return f
}

// schemeHTTP labels a case whose targets are on the server.
const schemeHTTP = "http"

// fetchCase is one form with its targets on the server or on disk.
type fetchCase struct {
	form fetchForm
	// where is schemeHTTP or schemeFile.
	where string
	// ref is the directory URL of the targets.
	ref string
}

// cases lists every form against every place its targets can live, with file targets under dir.
func (f *fetchFixture) cases(dir string) []fetchCase {
	out := make([]fetchCase, 0, 2*len(fetchForms))

	for _, form := range fetchForms {
		if !form.fileOnly {
			out = append(out, fetchCase{form: form, where: schemeHTTP, ref: f.server.URL})
		}

		out = append(out, fetchCase{form: form, where: schemeFile, ref: "file://" + filepath.ToSlash(dir)})
	}

	return out
}

// name labels a case in a version.
func (c fetchCase) name(version string) string {
	return version + "/" + c.form.name + "/" + c.where
}

// fetchVersions are the CWL versions the matrix runs in: v1.0 and v1.1 take their own schema path.
var fetchVersions = []string{CWLVersionV12, CWLVersionV11, CWLVersionV10}

// recordingFetcher passes every call to next and records the URL.
type recordingFetcher struct {
	next  salad.Fetcher
	mu    sync.Mutex
	calls []string
}

var _ salad.Fetcher = (*recordingFetcher)(nil)

func (r *recordingFetcher) FetchText(u string) ([]byte, error) {
	r.record("FetchText " + u)

	return r.next.FetchText(u)
}

func (r *recordingFetcher) Exists(u string) (bool, error) {
	r.record("Exists " + u)

	return r.next.Exists(u)
}

func (r *recordingFetcher) Normalize(base, ref string) (string, error) {
	return r.next.Normalize(base, ref)
}

func (r *recordingFetcher) record(call string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.calls = append(r.calls, call)
}

func (r *recordingFetcher) recorded() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return append([]string(nil), r.calls...)
}

// memFetcher serves documents from memory and denies every other URL.
type memFetcher map[string]string

var _ salad.Fetcher = memFetcher(nil)

func (m memFetcher) FetchText(u string) ([]byte, error) {
	body, ok := m[documentPart(u)]
	if !ok {
		return salad.DenyFetcher().FetchText(u)
	}

	return []byte(body), nil
}

func (m memFetcher) Exists(u string) (bool, error) {
	if _, ok := m[documentPart(u)]; ok {
		return true, nil
	}

	return salad.DenyFetcher().Exists(u)
}

func (m memFetcher) Normalize(base, ref string) (string, error) {
	return salad.DenyFetcher().Normalize(base, ref)
}

// checkUntouched asserts that no request reached the server and nothing on disk was read.
func checkUntouched(t *testing.T, f *fetchFixture, err error) {
	t.Helper()

	if n := f.hits.Load(); n != 0 {
		t.Errorf("the server saw %d requests, want none", n)
	}

	if err != nil && strings.Contains(errorTree(t, err), canaryClass) {
		t.Errorf("the load read a canary from disk, bypassing the fetcher:\n%s", errorTree(t, err))
	}
}

// checkFetchDenied asserts that a load needing a fetch fetched nothing and failed with ErrFetchDenied.
func checkFetchDenied(t *testing.T, f *fetchFixture, err error) {
	t.Helper()

	checkUntouched(t, f, err)

	if !errors.Is(err, salad.ErrFetchDenied) {
		t.Errorf("err = %v, want it to wrap salad.ErrFetchDenied", err)
	}
}

// checkNoFetch asserts that a load needing no fetch fetched nothing and succeeded.
func checkNoFetch(t *testing.T, f *fetchFixture, err error) {
	t.Helper()

	checkUntouched(t, f, err)

	if err != nil {
		t.Errorf("a document that needs no fetch failed to load: %v", err)
	}
}

// checkDenied asserts the outcome of one denied load of form: it fails with ErrFetchDenied exactly when
// the form needs a fetch, and never touches the server or the disk.
func checkDenied(t *testing.T, f *fetchFixture, form fetchForm, err error) {
	t.Helper()

	if form.fetches {
		checkFetchDenied(t, f, err)
	} else {
		checkNoFetch(t, f, err)
	}
}

// fetchCell is one case of the matrix in one CWL version.
type fetchCell struct {
	fetchCase

	version string
	src     []byte
}

// cells lists every case in every version, with file targets under dir.
func (f *fetchFixture) cells(dir string, versions ...string) []fetchCell {
	cases := f.cases(dir)
	out := make([]fetchCell, 0, len(versions)*len(cases))

	for _, version := range versions {
		for _, c := range cases {
			out = append(out, fetchCell{fetchCase: c, version: version, src: []byte(c.form.src(version, c.ref))})
		}
	}

	return out
}

// label names a cell.
func (c *fetchCell) label() string {
	return c.name(c.version)
}

// fileURL is the file:// URL of name under dir.
func fileURL(dir, name string) string {
	return "file://" + filepath.ToSlash(filepath.Join(dir, name))
}

// denyingLoaders are the loaders that must fetch nothing: one without WithFetcher, one with an explicit
// recorded DenyFetcher, one with an extension enabled, and the base loader behind processes built in code.
func denyingLoaders(t *testing.T) map[string]*Loader {
	t.Helper()

	return map[string]*Loader{
		"no fetcher":   testLoader(t),
		"DenyFetcher":  testLoader(t, WithFetcher(&recordingFetcher{next: salad.DenyFetcher()})),
		"base loader":  new(ProcessBase).Loader(),
		"loop enabled": testLoader(t, WithExtensions(Loop())),
	}
}

func TestDeniedLoadsFetchNothing(t *testing.T) {
	t.Parallel()

	f := newFetchFixture(t)
	base := fileURL(f.canaries, "main.cwl")

	for name, l := range denyingLoaders(t) {
		for _, c := range f.cells(f.canaries, fetchVersions...) {
			t.Run(name+"/Load/"+c.label(), func(t *testing.T) {
				t.Parallel()

				_, err := l.Load(t.Context(), c.src, base)
				checkDenied(t, f, c.form, err)
			})

			t.Run(name+"/LoadDocument/"+c.label(), func(t *testing.T) {
				t.Parallel()

				_, err := l.LoadDocument(t.Context(), c.src, base)
				checkDenied(t, f, c.form, err)
			})
		}
	}
}

func TestDeniedFileLoadsFetchOnlyTheEntryDocument(t *testing.T) {
	t.Parallel()

	f := newFetchFixture(t)
	entry := fileURL(f.canaries, "main.cwl")
	writeFixture(t, filepath.Join(f.canaries, "main.cwl"), canary)

	for _, c := range f.cells(f.canaries, fetchVersions...) {
		// The entry document comes from memory; every other fetch is denied.
		l := testLoader(t, WithFetcher(&recordingFetcher{next: memFetcher{entry: string(c.src)}}))

		t.Run("LoadFile/"+c.label(), func(t *testing.T) {
			t.Parallel()

			_, err := l.LoadFile(t.Context(), entry)
			checkDenied(t, f, c.form, err)
		})

		t.Run("LoadFileDocument/"+c.label(), func(t *testing.T) {
			t.Parallel()

			_, err := l.LoadFileDocument(t.Context(), entry)
			checkDenied(t, f, c.form, err)
		})
	}

	// Without a fetcher even the entry document is denied, as a URL, an absolute path or a relative one.
	for _, ref := range []string{entry, filepath.Join(f.canaries, "main.cwl"), "main.cwl"} {
		_, err := testLoader(t).LoadFile(t.Context(), ref)
		checkFetchDenied(t, f, err)

		_, err = testLoader(t).LoadFileDocument(t.Context(), ref)
		checkFetchDenied(t, f, err)
	}
}

// TestDecodingFetchesNothing resolves each form with the built-in fetcher, then hands the resolved tree
// to the decode-only entry points of a loader that denies: none of them may fetch.
func TestDecodingFetchesNothing(t *testing.T) {
	t.Parallel()

	f := newFetchFixture(t)
	base := fileURL(f.valid, "main.cwl")
	resolver := testLoader(t, WithFetcher(salad.NewDefaultFetcher(salad.WithCacheDir(""))))
	cells := f.cells(f.valid, CWLVersionV12)
	trees := make([]*salad.Document, len(cells))

	for i, c := range cells {
		resolved, err := resolver.LoadDocument(t.Context(), c.src, base)
		if err != nil {
			t.Fatalf("%s: resolving with the built-in fetcher: %v", c.label(), err)
		}

		trees[i] = &salad.Document{Root: resolved.Root(), Metadata: resolved.Metadata(), BaseURI: resolved.BaseURI()}
	}

	f.hits.Store(0)

	for i, c := range cells {
		t.Run(c.label(), func(t *testing.T) {
			t.Parallel()

			checkDecodesDenied(t, f, trees[i])
		})
	}
}

// checkDecodesDenied runs every decode entry point of a denying loader over tree.
func checkDecodesDenied(t *testing.T, f *fetchFixture, tree *salad.Document) {
	t.Helper()

	l := testLoader(t)

	doc, err := l.Adopt(tree)
	checkNoFetch(t, f, err)

	if doc == nil {
		return
	}

	process, err := doc.Decode()
	checkNoFetch(t, f, err)

	_, err = doc.DecodeAll()
	checkNoFetch(t, f, err)

	_, err = doc.DecodeNode(tree.Root)
	checkNoFetch(t, f, err)

	_, err = l.DecodeNode(tree.Root)
	checkNoFetch(t, f, err)

	if process == nil {
		return
	}

	// The process's loader is l, so a load through it denies just the same.
	if process.Loader() != l {
		t.Fatal("a decoded process does not report the loader that decoded it")
	}

	_, err = process.Loader().LoadFile(t.Context(), f.server.URL+"/tool.cwl")
	checkFetchDenied(t, f, err)
}

func TestProcessLoaderReuseDenies(t *testing.T) {
	t.Parallel()

	f := newFetchFixture(t)
	base := fileURL(f.canaries, "main.cwl")

	process, err := testLoader(t).Load(t.Context(), []byte(fetchTool(CWLVersionV12)+"inputs: []\noutputs: []\n"), base)
	if err != nil {
		t.Fatalf("a self-contained document failed to load without a fetcher: %v", err)
	}

	reused := map[string]*Loader{"decoded": process.Loader(), "built in code": new(CommandLineTool).Loader()}

	for name, l := range reused {
		for _, c := range f.cells(f.canaries, CWLVersionV12) {
			t.Run(name+"/"+c.label(), func(t *testing.T) {
				t.Parallel()

				_, err := l.Load(t.Context(), c.src, base)
				checkDenied(t, f, c.form, err)
			})
		}
	}
}

func TestTheBuiltInFetcherLoadsEveryForm(t *testing.T) {
	t.Parallel()

	// Each cell gets its own server, so it can tell whether it reached it.
	for _, c := range newFetchFixture(t).cells("", fetchVersions...) {
		t.Run(c.label(), func(t *testing.T) {
			t.Parallel()

			checkBuiltInLoads(t, &c)
		})
	}
}

// checkBuiltInLoads loads c's form, with its targets on a fresh fixture, through the built-in fetcher.
func checkBuiltInLoads(t *testing.T, c *fetchCell) {
	t.Helper()

	f := newFetchFixture(t)
	ref := f.server.URL

	if c.where == schemeFile {
		ref = "file://" + filepath.ToSlash(f.valid)
	}

	src := []byte(c.form.src(c.version, ref))
	l := testLoader(t, WithFetcher(salad.NewDefaultFetcher(salad.WithCacheDir(""))))

	_, err := l.LoadDocument(t.Context(), src, fileURL(f.valid, "main.cwl"))
	if err != nil {
		t.Fatalf("LoadDocument: %v", err)
	}

	writeFixture(t, filepath.Join(f.valid, "main.cwl"), string(src))

	_, err = l.LoadFile(t.Context(), filepath.Join(f.valid, "main.cwl"))
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}

	if reached := f.hits.Load() > 0; reached != (c.where == schemeHTTP && c.form.fetches) {
		t.Errorf("the server saw %d requests", f.hits.Load())
	}
}

func TestAMemoryFetcherServesEveryForm(t *testing.T) {
	t.Parallel()

	f := newFetchFixture(t)

	// Serve the real targets, from memory, under both the server's and the canary directory's URLs, so
	// a load that succeeds read neither the server nor the disk.
	served := make(memFetcher, 2*len(fetchTargets))

	for name, body := range fetchTargets {
		served[f.server.URL+"/"+name] = body
		served[fileURL(f.canaries, name)] = body
	}

	for _, c := range f.cells(f.canaries, fetchVersions...) {
		t.Run(c.label(), func(t *testing.T) {
			t.Parallel()

			checkServedFromMemory(t, f, served, &c)
		})
	}
}

// checkServedFromMemory loads c through a recorded served fetcher: the load succeeds, every fetch goes
// through the fetcher, and nothing reaches the server.
func checkServedFromMemory(t *testing.T, f *fetchFixture, served memFetcher, c *fetchCell) {
	t.Helper()

	rec := &recordingFetcher{next: served}

	_, err := testLoader(t, WithFetcher(rec)).Load(t.Context(), c.src, fileURL(f.canaries, "main.cwl"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if c.form.fetches && len(rec.recorded()) == 0 {
		t.Error("the load fetched nothing through the loader's fetcher")
	}

	checkUntouched(t, f, err)
}

// TestLoadersDoNotShareFetchedDocuments loads one workflow through two loaders whose fetchers serve
// different tools at the same URL, concurrently and repeatedly: each must see only its own.
func TestLoadersDoNotShareFetchedDocuments(t *testing.T) {
	t.Parallel()

	const target = "http://tools.invalid/tool.cwl"

	toolRunning := func(command string) string {
		return "cwlVersion: v1.2\nclass: CommandLineTool\nbaseCommand: " + command + "\ninputs: []\noutputs: []\n"
	}
	src := []byte(fetchWorkflow(CWLVersionV12) + "inputs: []\noutputs: []\nsteps: {s: {run: \"" + target +
		"\", in: [], out: []}}\n")

	loaders := map[string]*Loader{
		"left":  testLoader(t, WithFetcher(memFetcher{target: toolRunning("left")})),
		"right": testLoader(t, WithFetcher(memFetcher{target: toolRunning("right")})),
	}

	var wg sync.WaitGroup

	for command, l := range loaders {
		for range 8 {
			wg.Go(func() {
				got, err := stepCommand(l, src)
				if err != nil || got != command {
					t.Errorf(
						"the %s loader's step runs %q (%v), want the tool its own fetcher served",
						command,
						got,
						err,
					)
				}
			})
		}
	}

	wg.Wait()
}

// errNotOneStep reports a document that is not a one-step workflow running a one-command tool.
var errNotOneStep = errors.New("the document is not a one-step workflow running a tool with one base command")

// stepCommand loads a one-step workflow and returns the base command of the tool its step runs.
func stepCommand(l *Loader, src []byte) (string, error) {
	process, err := l.Load(context.Background(), src, "file:///wf/main.cwl")
	if err != nil {
		return "", err
	}

	wf, ok := process.(*Workflow)
	if !ok || len(wf.Steps) != 1 {
		return "", errNotOneStep
	}

	run, ok := wf.Steps[0].Run.Process.(*CommandLineTool)
	if !ok || len(run.BaseCommand) != 1 {
		return "", errNotOneStep
	}

	return run.BaseCommand[0], nil
}

func TestWithFetcherRejectsNil(t *testing.T) {
	t.Parallel()

	_, err := NewLoader(WithFetcher(nil))
	if !errors.Is(err, ErrInvalidOption) {
		t.Errorf("NewLoader(WithFetcher(nil)) = %v, want ErrInvalidOption", err)
	}

	fetcher := make(memFetcher)

	l := testLoader(t, WithFetcher(salad.DenyFetcher()), WithFetcher(fetcher))
	if got, ok := l.Fetcher().(memFetcher); !ok || got == nil {
		t.Errorf("Fetcher() = %T, want the last WithFetcher to win", l.Fetcher())
	}

	for _, unbuilt := range []*Loader{nil, {}} {
		_, fetchErr := unbuilt.Fetcher().FetchText("file:///anything")
		if !errors.Is(fetchErr, salad.ErrFetchDenied) {
			t.Errorf("an unbuilt Loader's fetcher read a document: %v", fetchErr)
		}
	}

	_, err = testLoader(t).Fetcher().Exists("file:///anything")
	if !errors.Is(err, salad.ErrFetchDenied) {
		t.Errorf("the fetcher of a loader built without WithFetcher checked a link: %v", err)
	}
}

// TestASameDocumentTypoIsAnUndefinedReference runs a step whose run: names an object the document does not
// declare. Nothing needs fetching to know it is missing, so every loader reports an undefined reference,
// not a denied fetch, without asking its fetcher.
func TestASameDocumentTypoIsAnUndefinedReference(t *testing.T) {
	t.Parallel()

	src := []byte(
		fetchWorkflow(CWLVersionV12) + "inputs: []\noutputs: []\nsteps: {s: {run: \"#nosuch\", in: {}, out: []}}\n",
	)
	recorded := &recordingFetcher{next: salad.DenyFetcher()}

	loaders := make(map[string]*Loader, 3)
	loaders["no fetcher"] = testLoader(t)
	loaders["DenyFetcher"] = testLoader(t, WithFetcher(recorded))
	loaders["built-in fetcher"] = testLoader(t, WithFetcher(salad.NewDefaultFetcher(salad.WithCacheDir(""))))

	for name, l := range loaders {
		_, loadErr := l.Load(t.Context(), src, "file:///nonexistent/w.cwl")
		_, docErr := l.LoadDocument(t.Context(), src, "file:///nonexistent/w.cwl")

		for entry, err := range map[string]error{"Load": loadErr, "LoadDocument": docErr} {
			if err == nil || errors.Is(err, salad.ErrFetchDenied) ||
				!strings.Contains(errorTree(t, err), "undefined reference") {
				t.Errorf("%s %s = %v, want an undefined reference that is not ErrFetchDenied", name, entry, err)
			}
		}
	}

	if calls := recorded.recorded(); len(calls) != 0 {
		t.Errorf("the fetcher was asked %v for a reference into the document itself", calls)
	}
}

package cwlcore

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Every document a Loader reads goes through the fetcher it was built with, and every File or Directory
// value a run reads goes through the resolver the host configured. These guards type-check the source of
// pkg/salad, pkg/cwlcore and pkg/cwlexec and fail on code that could read around them. The rules are
// about imports and the identity of what is used, never about the name of the function using it:
//
//   - Each package names its I/O files ([ioFiles]): the built-in fetcher (pkg/salad), and the built-in
//     local file system, working directories and executors (pkg/cwlexec). pkg/cwlcore has none.
//   - Every other file imports only what [allowedImports] lists for its package; anything else (os, net,
//     plugin, text/template, archive/zip, net/rpc, crypto/tls, ...) fails.
//   - No file at all imports unsafe, io/ioutil, syscall or plugin, or uses a //go:linkname directive.
//   - The path/filepath functions that read the disk (Abs, Glob, Walk, WalkDir, EvalSymlinks) are called
//     only in I/O files.
//   - Nothing declared in an I/O file (function, method, type, variable or constant) is used from another
//     file, except the entry points [ioEntryPoints] names. A helper an I/O file adds, or a literal of its
//     type, is therefore out of reach until it is named there deliberately.
//   - A fetcher's FetchText, Exists and Normalize are called only through the salad.Fetcher interface,
//     never on another interface or a concrete fetcher, outside the fetcher implementation.
//   - No package-level variable holds a fetcher, except as part of a Loader (which carries the one it
//     was built with), and the library never refers to salad.NewDefaultFetcher.
//
// The I/O code stays inside its packages rather than in packages of its own: cwlexec's local executors
// work on the engine's unexported plan, path map and invocation types, so moving them out would mean
// exporting most of the engine. The cross-file rule gives the same boundary a package would.
//
// Like the API guards they are skipped under -short.

const cwlexecPath = modulePath + "/pkg/cwlexec"

// fetchGuardedPackages are the library packages the guards read, with their directories.
var fetchGuardedPackages = map[string]string{
	saladPath:   filepath.Join(moduleRoot, "pkg", "salad"),
	cwlcorePath: ".",
	cwlexecPath: filepath.Join(moduleRoot, "pkg", "cwlexec"),
}

// ioFiles are, per package, the only files that may reach the file system or the network.
var ioFiles = map[string][]string{
	saladPath:   {fetcherFile, "httpcache.go"},
	cwlcorePath: nil,
	cwlexecPath: {"resolver_local.go", writefsFile, "invocation_local.go", "clt_exec.go", "executor_docker.go"},
}

// commonImports are the imports every guarded package's non-I/O files may have.
var commonImports = []string{
	"bytes", "embed", "errors", "fmt", "io", "io/fs", "iter", "maps", "math", "net/url", "path", "path/filepath",
	"regexp", "slices", "strconv", "strings", "sync", "unicode/utf8",
}

// allowedImports are, per package, the only imports its files other than the I/O files may have:
// [commonImports] and these. None of them reaches the file system, the network or the kernel; adding one
// is a deliberate, one-line change.
var allowedImports = map[string][]string{
	saladPath: {
		"math/big", "github.com/goccy/go-yaml", "github.com/goccy/go-yaml/ast", "github.com/goccy/go-yaml/parser",
		"github.com/goccy/go-yaml/token", "gopkg.in/yaml.v3",
	},
	cwlcorePath: {
		"cmp", "context", "crypto/sha256", "encoding/hex", "encoding/json", "encoding/xml", "reflect", "time",
		"github.com/dop251/goja", saladPath,
	},
	cwlexecPath: {
		"cmp", "context", "crypto/rand", "crypto/sha1", "encoding/hex", "encoding/json", "log/slog", "reflect",
		"time", cwlcorePath, saladPath,
	},
}

// bannedEverywhere are the imports no file of the guarded packages may have, I/O files included.
var bannedEverywhere = []string{"unsafe", "io/ioutil", "syscall", "plugin"}

// bannedFuncs are functions of allowed imports that read files, which no file may use: go-yaml's decode
// options that load anchors from files and directories.
var bannedFuncs = []string{
	"github.com/goccy/go-yaml.ReferenceFiles", "github.com/goccy/go-yaml.ReferenceDirs",
	"github.com/goccy/go-yaml.RecursiveDir",
}

// ioFuncs are the functions of allowed imports that read the disk (or the working directory).
var ioFuncs = []string{
	"path/filepath.Abs", "path/filepath.Glob", "path/filepath.Walk", "path/filepath.WalkDir",
	"path/filepath.EvalSymlinks",
}

// ioEntryPoints are the only things declared in an I/O file that other files may use, keyed by package
// path + " " + the name as [qualifiedName] writes it. Each takes no document-controlled path, or reaches
// the disk only through a value the host chose.
var ioEntryPoints = map[string]bool{
	// The engine's own working directories, under Config.OutDir and Config.TmpDirPrefix or fresh
	// temporary ones: never a path a document or a job order names.
	cwlexecPath + " newLocalInvocation": true,
	cwlexecPath + " localWorkDirs":      true,
	cwlexecPath + " localOutputDir":     true,
	cwlexecPath + " makeLocalDir":       true,
	cwlexecPath + " removeLocalDir":     true,
	// The output directory a caller of CollectOutputs or LoadOutputJSON passes, when it passes no FS.
	cwlexecPath + " outdirFS": true,
	// This host's PATH, which a tool inherits.
	cwlexecPath + " hostPath": true,
}

// Stand-in file names.
const (
	writefsFile   = "writefs.go"
	fetcherFile   = "fetcher_default.go"
	violationFile = "a.go"
	extraFile     = "joborder_extra.go"
)

// fetcherMethods are the methods of salad.Fetcher.
var fetcherMethods = []string{"FetchText", "Exists", "Normalize"}

// guardedSource is one package's non-test source, type-checked.
type guardedSource struct {
	path  string
	fset  *token.FileSet
	files map[string]*ast.File // by base name
	info  *types.Info
	pkg   *types.Package
}

// loadGuardedSource parses and type-checks the non-test files of the package at path in dir.
func loadGuardedSource(t *testing.T, path, dir string) *guardedSource {
	t.Helper()

	names, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatalf("listing %s: %v", dir, err)
	}

	src := make(map[string]string, len(names))

	for _, name := range names {
		if !strings.HasSuffix(name, "_test.go") {
			src[filepath.Base(name)] = name
		}
	}

	return checkGuardedSource(t, path, src, nil)
}

// checkGuardedSource type-checks files (base name to path) as package path. A non-nil text map supplies
// a file's content instead of reading it.
func checkGuardedSource(t *testing.T, path string, files, text map[string]string) *guardedSource {
	t.Helper()

	var out *guardedSource

	withSourceImporter(t, func(fset *token.FileSet, imp types.ImporterFrom) {
		out = &guardedSource{path: path, fset: fset, files: make(map[string]*ast.File, len(files)), info: nil, pkg: nil}
		parsed := make([]*ast.File, 0, len(files))

		for name, file := range files {
			var content any
			if body, ok := text[name]; ok {
				content = body
			}

			f, err := parser.ParseFile(fset, file, content, parser.SkipObjectResolution|parser.ParseComments)
			if err != nil {
				t.Fatalf("parsing %s: %v", file, err)
			}

			out.files[name] = f
			parsed = append(parsed, f)
		}

		out.info = &types.Info{
			Types:      make(map[ast.Expr]types.TypeAndValue),
			Defs:       make(map[*ast.Ident]types.Object),
			Uses:       make(map[*ast.Ident]types.Object),
			Selections: make(map[*ast.SelectorExpr]*types.Selection),
		}

		pkg, err := (&types.Config{Importer: imp}).Check(path, fset, parsed, out.info)
		if err != nil {
			t.Fatalf("type-checking %s: %v", path, err)
		}

		out.pkg = pkg
	})

	return out
}

// fetchRules checks source against the rules.
type fetchRules struct {
	iface *types.Interface // salad.Fetcher's method set
}

// isNamed reports whether t is the named type path.name. It goes by name because each guarded package is
// type-checked on its own, so its types are not identical to the importer's.
func isNamed(t types.Type, path, name string) bool {
	named, ok := types.Unalias(t).(*types.Named)

	return ok && named.Obj().Name() == name && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == path
}

// newFetchRules looks up the types the rules need.
func newFetchRules(t *testing.T) fetchRules {
	t.Helper()

	iface, ok := importSource(t, saladPath).Scope().Lookup("Fetcher").Type().Underlying().(*types.Interface)
	if !ok {
		t.Fatal("salad.Fetcher is not an interface")
	}

	return fetchRules{iface: iface}
}

// violations applies every rule to one package.
func (r fetchRules) violations(src *guardedSource) []string {
	var found []string

	found = append(found, importViolations(src)...)
	found = append(found, src.useViolations()...)
	found = append(found, src.bannedCalls()...)
	found = append(found, r.fetchCallViolations(src)...)
	found = append(found, r.fetcherVariables(src)...)

	return found
}

// isIOFile reports whether name may reach the file system in src's package.
func (src *guardedSource) isIOFile(name string) bool {
	return slices.Contains(ioFiles[src.path], name)
}

// ioFilesPhrase names the files of src's package that may do I/O, for a message.
func (src *guardedSource) ioFilesPhrase() string {
	if len(ioFiles[src.path]) == 0 {
		return "no file of this package"
	}

	return "only " + strings.Join(ioFiles[src.path], ", ")
}

// importViolations reports imports outside the package's allowlist in its non-I/O files, banned imports
// anywhere, and //go:linkname directives anywhere.
func importViolations(src *guardedSource) []string {
	var found []string

	for name, file := range src.files {
		for _, spec := range file.Imports {
			imported, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				continue
			}

			if problem := src.importProblem(name, imported); problem != "" {
				found = append(found, name+" imports "+imported+", "+problem)
			}
		}

		if usesLinkname(file) {
			found = append(found, name+" uses a //go:linkname directive")
		}
	}

	return found
}

// importProblem says why file name may not import imported, or "" if it may.
func (src *guardedSource) importProblem(name, imported string) string {
	switch {
	case slices.Contains(bannedEverywhere, imported):
		return "which nothing in the library may use"
	case src.isIOFile(name) || slices.Contains(commonImports, imported) ||
		slices.Contains(allowedImports[src.path], imported):
		return ""
	default:
		return "which is not on " + src.path + "'s import allowlist for files that do no I/O"
	}
}

// usesLinkname reports whether file has a //go:linkname directive.
func usesLinkname(file *ast.File) bool {
	return slices.ContainsFunc(file.Comments, func(group *ast.CommentGroup) bool {
		return slices.ContainsFunc(group.List, func(comment *ast.Comment) bool {
			return strings.HasPrefix(comment.Text, "//go:linkname")
		})
	})
}

// useViolations reports, in the package's non-I/O files, disk-reading path/filepath calls and uses of
// anything declared in an I/O file other than an entry point.
func (src *guardedSource) useViolations() []string {
	var found []string

	for name, file := range src.files {
		if src.isIOFile(name) {
			continue
		}

		ast.Inspect(file, func(n ast.Node) bool {
			if site := src.ioUse(n); site.what != "" {
				found = append(found, name+" uses "+site.what+" at "+site.at+"; "+src.ioFilesPhrase()+
					" may read the disk, and only their entry points may be used elsewhere")
			}

			return true
		})
	}

	return found
}

// bannedCalls reports, in every file, uses of [bannedFuncs].
func (src *guardedSource) bannedCalls() []string {
	var found []string

	for name, file := range src.files {
		ast.Inspect(file, func(n ast.Node) bool {
			ident, ok := n.(*ast.Ident)
			if !ok {
				return true
			}

			fn, isFunc := src.info.Uses[ident].(*types.Func)
			if isFunc && fn.Pkg() != nil && slices.Contains(bannedFuncs, fn.Pkg().Path()+"."+fn.Name()) {
				found = append(found, name+" uses "+fn.Pkg().Path()+"."+fn.Name()+" at "+
					src.fset.Position(ident.Pos()).String()+", which reads files and nothing in the library may use")
			}

			return true
		})
	}

	return found
}

// guardSite is what a rule found and where.
type guardSite struct {
	what string
	at   string
}

// ioUse returns what n refers to, and where, when it is a disk-reading function or something an I/O file
// declares that is not an entry point; a zero site otherwise.
func (src *guardedSource) ioUse(n ast.Node) guardSite {
	ident, ok := n.(*ast.Ident)
	if !ok {
		return guardSite{}
	}

	obj := src.info.Uses[ident]
	if obj == nil || obj.Pkg() == nil {
		return guardSite{}
	}

	at := src.fset.Position(ident.Pos()).String()

	if fn, isFunc := obj.(*types.Func); isFunc && slices.Contains(ioFuncs, fn.Pkg().Path()+"."+fn.Name()) {
		return guardSite{what: fn.Pkg().Path() + "." + fn.Name(), at: at}
	}

	if obj.Pkg().Path() != src.path || !src.isIOFile(filepath.Base(src.fset.Position(obj.Pos()).Filename)) {
		return guardSite{}
	}

	name := qualifiedName(obj)
	if ioEntryPoints[src.path+" "+name] {
		return guardSite{}
	}

	return guardSite{what: name + ", declared in an I/O file", at: at}
}

// qualifiedName names a package-level object, or a method as (*T).M or T.M, or a field as T.f.
func qualifiedName(obj types.Object) string {
	fn, isFunc := obj.(*types.Func)
	if !isFunc {
		return obj.Name()
	}

	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() == nil {
		return fn.Name()
	}

	recv := sig.Recv().Type()
	if ptr, isPtr := recv.(*types.Pointer); isPtr {
		if named, isNamed := ptr.Elem().(*types.Named); isNamed {
			return "(*" + named.Obj().Name() + ")." + fn.Name()
		}
	}

	if named, isNamed := recv.(*types.Named); isNamed {
		return named.Obj().Name() + "." + fn.Name()
	}

	return fn.Name()
}

// fetchCallViolations reports a call to a method named like a fetcher's on anything but the salad.Fetcher
// interface, outside the fetcher implementation.
func (r fetchRules) fetchCallViolations(src *guardedSource) []string {
	var found []string

	for name, file := range src.files {
		if src.path == saladPath && src.isIOFile(name) {
			continue
		}

		ast.Inspect(file, func(n ast.Node) bool {
			if site := src.foreignFetch(n); site.what != "" {
				found = append(found, name+" calls a fetcher method on "+site.what+" at "+site.at+
					"; fetch only through a salad.Fetcher")
			}

			return true
		})
	}

	return found
}

// foreignFetch returns the receiver type, and where, when n selects a fetcher method on anything but the
// salad.Fetcher interface; a zero site otherwise.
func (src *guardedSource) foreignFetch(n ast.Node) guardSite {
	sel, ok := n.(*ast.SelectorExpr)
	if !ok || !slices.Contains(fetcherMethods, sel.Sel.Name) {
		return guardSite{}
	}

	selection := src.info.Selections[sel]
	if selection == nil || selection.Kind() == types.FieldVal || isNamed(selection.Recv(), saladPath, "Fetcher") {
		return guardSite{}
	}

	return guardSite{what: selection.Recv().String(), at: src.fset.Position(sel.Pos()).String()}
}

// fetcherVariables reports package-level variables that hold a fetcher, and any library reference to
// salad.NewDefaultFetcher.
func (r fetchRules) fetcherVariables(src *guardedSource) []string {
	var found []string

	scope := src.pkg.Scope()
	for _, name := range scope.Names() {
		v, ok := scope.Lookup(name).(*types.Var)
		if ok && r.holdsFetcher(v.Type(), make(map[types.Type]bool)) {
			found = append(found, src.path+"."+name+" is a package-level variable holding a fetcher; a loader's "+
				"fetcher comes only from WithFetcher or salad.NewLoader")
		}
	}

	for ident, obj := range src.info.Uses {
		if obj.Name() == "NewDefaultFetcher" && obj.Pkg() != nil && obj.Pkg().Path() == saladPath {
			found = append(found, "salad.NewDefaultFetcher is used at "+src.fset.Position(ident.Pos()).String()+
				"; only a caller may choose the built-in fetcher")
		}
	}

	return found
}

// holdsFetcher reports whether a value of type t is or carries a fetcher, through pointers, containers,
// function results and every field of this module's structs, except inside a Loader.
func (r fetchRules) holdsFetcher(t types.Type, seen map[types.Type]bool) bool {
	t = types.Unalias(t)
	if ptr, ok := t.(*types.Pointer); ok && (isNamed(ptr.Elem(), saladPath, "Loader") ||
		isNamed(ptr.Elem(), cwlcorePath, "Loader")) {
		return false
	}

	if types.Implements(t, r.iface) || !types.IsInterface(t) && types.Implements(types.NewPointer(t), r.iface) {
		return true
	}

	if seen[t] {
		return false
	}

	seen[t] = true

	inner := carried(t)
	if s, ok := t.(*types.Struct); ok {
		inner = nil

		for field := range s.Fields() {
			inner = append(inner, field.Type())
		}
	}

	return slices.ContainsFunc(inner, func(it types.Type) bool { return r.holdsFetcher(it, seen) })
}

func TestNothingReadsAroundTheFetcherOrTheResolver(t *testing.T) {
	t.Parallel()

	rules := newFetchRules(t)

	for path, dir := range fetchGuardedPackages {
		src := loadGuardedSource(t, path, dir)

		if len(src.files) < 5 {
			t.Fatalf("%s: read only %d files; the walk is broken", path, len(src.files))
		}

		for _, violation := range rules.violations(src) {
			t.Errorf("%s: %s", path, violation)
		}
	}
}

// fetchViolation is a stand-in file that breaks a rule.
type fetchViolation struct {
	name string
	path string
	file string
	src  string
	// more are further files of the stand-in package, by name; they break no rule themselves.
	more map[string]string
}

// fetchViolations are the stand-ins TestTheFetchRulesCatchAViolation feeds the rules: one per way of
// reading around the fetcher or the resolver, each of which an earlier version of the guard let through.
var fetchViolations = []fetchViolation{
	{name: "ioutil in cwlcore", path: cwlcorePath, file: violationFile, src: `package cwlcore

import "io/ioutil"

func read(p string) { _, _ = ioutil.ReadFile(p) }
`},
	{name: "filepath.Glob and EvalSymlinks in cwlcore", path: cwlcorePath, file: violationFile, src: `package cwlcore

import "path/filepath"

func find(p string) {
	_, _ = filepath.Glob(p)
	_, _ = filepath.EvalSymlinks(p)
}
`},
	{name: "syscall in cwlcore", path: cwlcorePath, file: violationFile, src: `package cwlcore

import "syscall"

func open(p string) { _, _ = syscall.Open(p, 0, 0) }
`},
	{name: "ioutil in salad outside the fetcher", path: saladPath, file: "resolve_extra.go", src: `package salad

import "io/ioutil"

func read(p string) { _, _ = ioutil.ReadFile(p) }
`},
	{name: "a fetch through another interface", path: cwlcorePath, file: violationFile, src: `package cwlcore

import "github.com/yardrail/cwl-go/pkg/salad"

func fetchAround(f salad.Fetcher) {
	var tf interface{ FetchText(u string) ([]byte, error) } = f
	_, _ = tf.FetchText("x")
}
`},
	{name: "os.Stat in cwlexec", path: cwlexecPath, file: extraFile, src: `package cwlexec

import "os"

func exists(path string) bool { _, err := os.Stat(path); return err == nil }
`},
	{name: "os.DirFS in cwlexec", path: cwlexecPath, file: extraFile, src: `package cwlexec

import "os"

func open(dir, name string) { _, _ = os.DirFS(dir).Open(name) }
`},
	{name: "ioutil in cwlexec", path: cwlexecPath, file: extraFile, src: `package cwlexec

import "io/ioutil"

func read(path string) { _, _ = ioutil.ReadFile(path) }
`},
	{
		name: "a document read in a function named like a run-data reader", path: cwlexecPath, file: "file_digest.go",
		src: `package cwlexec

import "os"

func outHead(local string) { f, _ := os.Open(local); _ = f.Close() }
`,
	},
	{
		name: "a local file system built outside the I/O files",
		path: cwlexecPath,
		file: violationFile,
		src: `package cwlexec

func list(dir string) { _ = NewLocalDirFS(dir) }
`,
		more: map[string]string{writefsFile: `package cwlexec

type LocalDirFS struct{ root string }

func NewLocalDirFS(root string) *LocalDirFS { return &LocalDirFS{root: root} }
`},
	},
	{name: "a package-level fetcher", path: cwlcorePath, file: violationFile, src: `package cwlcore

import "github.com/yardrail/cwl-go/pkg/salad"

var shared = struct{ f salad.Fetcher }{f: salad.DenyFetcher()}
`},
	{name: "the built-in fetcher picked inside", path: cwlcorePath, file: violationFile, src: `package cwlcore

import "github.com/yardrail/cwl-go/pkg/salad"

func pick() any { return salad.NewDefaultFetcher() }
`},
	{name: "HTTP in cwlexec", path: cwlexecPath, file: violationFile, src: `package cwlexec

import "net/http"

func get() { _, _ = http.Get("http://x") }
`},
	{name: "the working directory in cwlcore", path: cwlcorePath, file: violationFile, src: `package cwlcore

import "path/filepath"

func abs(p string) { _, _ = filepath.Abs(p) }
`},
}

// helperInIOFile is an I/O file of the stand-in cwlexec package holding a helper that reads any path, a
// helper type with a method that does, and the local FS type.
var helperInIOFile = map[string]string{writefsFile: `package cwlexec

import "os"

type LocalDirFS struct{ root string }

func (d *LocalDirFS) Open(name string) (*os.File, error) { return os.Open(d.root + "/" + name) }

func readAny(p string) ([]byte, error) { return os.ReadFile(p) }

type opener struct{}

func (opener) open(p string) (*os.File, error) { return os.Open(p) }
`}

// reviewStandIns are the second review's ways around the guard: helpers of the I/O files reached from
// other files, and imports and directives the denylist did not name.
var reviewStandIns = []fetchViolation{
	{name: "an I/O helper called from another file", path: cwlexecPath, file: extraFile, src: `package cwlexec

func readDoc(p string) { _, _ = readAny(p) }
`, more: helperInIOFile},
	{
		name: "the fetcher file's helper called from another file", path: saladPath, file: "resolve_extra.go",
		src: `package salad

func readDoc(p string) { _, _ = readAny(p) }
`, more: map[string]string{fetcherFile: `package salad

import "os"

func readAny(p string) ([]byte, error) { return os.ReadFile(p) }
`},
	},
	{name: "a method value of an I/O helper type", path: cwlexecPath, file: extraFile, src: `package cwlexec

func openDoc(p string) { open := opener{}.open; _, _ = open(p) }
`, more: helperInIOFile},
	{name: "a literal of the local FS type", path: cwlexecPath, file: extraFile, src: `package cwlexec

func openDoc(p string) { _, _ = (&LocalDirFS{root: "/"}).Open(p) }
`, more: helperInIOFile},
	{name: "plugin", path: cwlcorePath, file: violationFile, src: `package cwlcore

import "plugin"

func load(p string) { _, _ = plugin.Open(p) }
`},
	{name: "text/template", path: cwlcorePath, file: violationFile, src: `package cwlcore

import "text/template"

func parse(p string) { _, _ = template.ParseFiles(p) }
`},
	{name: "archive/zip", path: cwlcorePath, file: violationFile, src: `package cwlcore

import "archive/zip"

func open(p string) { _, _ = zip.OpenReader(p) }
`},
	{name: "net/rpc", path: cwlcorePath, file: violationFile, src: `package cwlcore

import "net/rpc"

func dial(a string) { _, _ = rpc.Dial("tcp", a) }
`},
	{name: "crypto/tls", path: cwlcorePath, file: violationFile, src: `package cwlcore

import "crypto/tls"

func dial(a string) { _, _ = tls.Dial("tcp", a, nil) }
`},
	{name: "go:linkname", path: cwlcorePath, file: violationFile, src: `package cwlcore

import _ "unsafe"

//go:linkname open syscall.Open
func open(path string, mode int, perm uint32) (int, error)
`},
	{name: "go-yaml decoding with file references", path: saladPath, file: "yaml_extra.go", src: `package salad

import "github.com/goccy/go-yaml"

func decodeWith(src []byte, dir string) {
	var v any
	_ = yaml.UnmarshalWithOptions(src, &v, yaml.ReferenceDirs(dir), yaml.RecursiveDir(true), yaml.ReferenceFiles(dir))
}
`},
	{name: "go-yaml file references in an I/O file", path: saladPath, file: fetcherFile, src: `package salad

import "github.com/goccy/go-yaml"

var option = yaml.ReferenceFiles("x.yml")
`},
	{name: "go:linkname alone", path: cwlexecPath, file: writefsFile, src: `package cwlexec

//go:linkname open syscall.Open
func open(path string, mode int, perm uint32) (int, error)
`},
}

// TestTheFetchRulesCatchAViolation runs the rules over the stand-ins, so a walk that silently checks
// nothing cannot pass, and over a clean file, so a rule that flags everything cannot either.
func TestTheFetchRulesCatchAViolation(t *testing.T) {
	t.Parallel()

	rules := newFetchRules(t)

	for _, tc := range append(slices.Clone(fetchViolations), reviewStandIns...) {
		files, text := map[string]string{tc.file: tc.file}, map[string]string{tc.file: tc.src}
		for name, body := range tc.more {
			files[name], text[name] = name, body
		}

		src := checkGuardedSource(t, tc.path, files, text)

		if found := rules.violations(src); len(found) == 0 {
			t.Errorf("%s: the rules found nothing", tc.name)
		}
	}

	clean := checkGuardedSource(
		t,
		cwlcorePath,
		map[string]string{violationFile: violationFile},
		map[string]string{violationFile: `package cwlcore

import (
	"path/filepath"

	"github.com/yardrail/cwl-go/pkg/salad"
)

func pass(f salad.Fetcher) (salad.Fetcher, string) {
	_, _ = f.FetchText("x")

	return f, filepath.Join("a", "b")
}
`},
	)

	if found := rules.violations(clean); len(found) != 0 {
		t.Errorf("the rules flag code that only uses a fetcher it was given: %v", found)
	}
}

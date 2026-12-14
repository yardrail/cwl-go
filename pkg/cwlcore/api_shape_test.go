package cwlcore

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"slices"
	"strings"
	"testing"
)

// Processes and documents must come only from a Loader, so they cannot decode with fewer extensions than
// the load had. These tests walk the exported API of every library package in the module (all but the
// commands and pkg/salad, which knows nothing of CWL) and this package's own source, and fail on code that
// opens another way in, naming it and saying where it belongs.
//
// "Decoded" below means a Process (or a type implementing it), a *Document or a *Loader, or a value that
// carries one: a pointer, slice, array, map or channel of one, a function returning one, or a struct of
// this module with an exported field holding one.
//
// Out of scope: an exported function that takes a decoded value and returns one (an accessor, such as
// StepContainer.WorkflowSteps) is not checked for what it does with it, and a package other than cwlcore
// may build a loader of its own with NewLoader; whether that loader has the right extensions is a review
// question the types cannot answer.

// shapeAllowlist names exported API allowed to break a rule, with the reason. Keys are
// [types.Func.FullName] values, or package path + "." + name for variables.
var shapeAllowlist = map[string]string{
	cwlcorePath + ".NewLoader": "the one constructor of a Loader",
	"(*" + cwlcorePath + ".ProcessBase).Loader": "reports the loader that decoded the process (the base loader " +
		"for one built in code), so later decoding on its behalf uses the same extensions",
	cwlcorePath + ".Upgrade": "maps a salad tree to a salad tree; nothing it returns can be decoded without Adopt",
}

// shapeTypes holds the types the rules talk about.
type shapeTypes struct {
	process  *types.Interface
	document types.Type
	loader   types.Type
	option   types.Type
	saladDoc types.Type
}

// loadShapeTypes looks up the types the rules need.
func loadShapeTypes(t *testing.T) shapeTypes {
	t.Helper()

	core := importSource(t, cwlcorePath)
	salad := importSource(t, saladPath)

	process, ok := core.Scope().Lookup("Process").Type().Underlying().(*types.Interface)
	if !ok {
		t.Fatal("cwlcore.Process is not an interface")
	}

	return shapeTypes{
		process:  process,
		document: types.NewPointer(core.Scope().Lookup("Document").Type()),
		loader:   types.NewPointer(core.Scope().Lookup("Loader").Type()),
		option:   core.Scope().Lookup("LoaderOption").Type(),
		saladDoc: types.NewPointer(salad.Scope().Lookup("Document").Type()),
	}
}

// isDecoded reports whether t itself is a decoded value.
func (s shapeTypes) isDecoded(t types.Type) bool {
	return types.Identical(t, s.document) || types.Identical(t, s.loader) || types.Implements(t, s.process)
}

// mentions reports whether t is, or carries, a value match accepts: through pointers, containers,
// function results and the exported fields of this module's structs.
func mentions(t types.Type, match func(types.Type) bool) bool {
	return mentionsSeen(t, match, make(map[types.Type]bool))
}

func mentionsSeen(t types.Type, match func(types.Type) bool, seen map[types.Type]bool) bool {
	t = types.Unalias(t)
	if match(t) {
		return true
	}

	if seen[t] {
		return false
	}

	seen[t] = true

	return slices.ContainsFunc(carried(t), func(inner types.Type) bool { return mentionsSeen(inner, match, seen) })
}

// carried lists the types a value of type t carries: element, key, result and exported field types, and
// the underlying type of one of this module's named types.
func carried(t types.Type) []types.Type {
	switch u := t.(type) {
	case *types.Named:
		if obj := u.Obj(); obj.Pkg() == nil || !strings.HasPrefix(obj.Pkg().Path(), modulePath) {
			return nil
		}

		return []types.Type{u.Underlying()}
	case *types.Map:
		return []types.Type{u.Key(), u.Elem()}
	case interface{ Elem() types.Type }: // pointer, slice, array, channel
		return []types.Type{u.Elem()}
	case *types.Signature:
		return signatureTypes(u).results
	case *types.Struct:
		return exportedFieldTypes(u)
	default:
		return nil
	}
}

// exportedFieldTypes lists the types of a struct's exported fields.
func exportedFieldTypes(s *types.Struct) []types.Type {
	var fields []types.Type

	for field := range s.Fields() {
		if field.Exported() {
			fields = append(fields, field.Type())
		}
	}

	return fields
}

// sigTypes are a signature's parameter and result types.
type sigTypes struct {
	params  []types.Type
	results []types.Type
}

// signatureTypes lists a signature's parameter and result types.
func signatureTypes(sig *types.Signature) sigTypes {
	var out sigTypes

	for param := range sig.Params().Variables() {
		out.params = append(out.params, param.Type())
	}

	for result := range sig.Results().Variables() {
		out.results = append(out.results, result.Type())
	}

	return out
}

// apiObject is one exported function, method or variable.
type apiObject struct {
	name    string // the allowlist key
	pkg     string
	recv    types.Type // nil unless a method
	params  []types.Type
	results []types.Type
}

// exportedAPI lists the exported functions and variables of pkg and the exported methods of its exported
// types, promoted methods included.
func exportedAPI(pkg *types.Package) []apiObject {
	var out []apiObject

	scope := pkg.Scope()
	for _, name := range scope.Names() {
		obj := scope.Lookup(name)
		if !obj.Exported() {
			continue
		}

		switch obj := obj.(type) {
		case *types.Func:
			out = append(out, funcObject(pkg, obj, nil))
		case *types.Var:
			out = append(out, apiObject{
				name: pkg.Path() + "." + name, pkg: pkg.Path(), recv: nil, params: nil,
				results: []types.Type{obj.Type()},
			})
		case *types.TypeName:
			out = append(out, exportedMethods(pkg, obj)...)
		default:
		}
	}

	return out
}

// exportedMethods lists the exported methods of a named type's pointer method set (or an interface's).
func exportedMethods(pkg *types.Package, obj *types.TypeName) []apiObject {
	named, ok := obj.Type().(*types.Named)
	if !ok {
		return nil
	}

	recv := types.Type(types.NewPointer(named))
	if types.IsInterface(named) {
		recv = named
	}

	set := types.NewMethodSet(recv)
	out := make([]apiObject, 0, set.Len())

	for selection := range set.Methods() {
		fn, isFunc := selection.Obj().(*types.Func)
		if isFunc && fn.Exported() {
			out = append(out, funcObject(pkg, fn, recv))
		}
	}

	return out
}

// funcObject describes a function or method.
func funcObject(pkg *types.Package, fn *types.Func, recv types.Type) apiObject {
	object := apiObject{name: fn.FullName(), pkg: pkg.Path(), recv: recv, params: nil, results: nil}

	if sig, ok := fn.Type().(*types.Signature); ok {
		parts := signatureTypes(sig)
		object.params, object.results = parts.params, parts.results
	}

	return object
}

// shapeViolations applies the rules to one exported function, method or variable.
func (s shapeTypes) shapeViolations(api *apiObject) []string {
	if _, allowed := shapeAllowlist[api.name]; allowed {
		return nil
	}

	inputs := slices.Clone(api.params)
	if api.recv != nil {
		inputs = append(inputs, api.recv)
	}

	anyMentions := func(ts []types.Type, match func(types.Type) bool) bool {
		return slices.ContainsFunc(ts, func(t types.Type) bool { return mentions(t, match) })
	}

	var found []string

	if anyMentions(api.results, s.isDecoded) && !anyMentions(inputs, s.isDecoded) {
		found = append(found, "produces a Process, Document or Loader from nothing decoded; only Loader and "+
			"Document methods (and NewLoader) may, so the loader's extensions travel with it")
	}

	if anyMentions(api.results, s.isSaladDoc) || slices.ContainsFunc(api.params, s.isOutParam) {
		found = append(found, "hands out a *salad.Document or decoded value through a result or out-parameter; "+
			"a Document keeps its tree, and only Loader.Adopt turns a salad tree into one")
	}

	if anyMentions(api.params, s.isOption) {
		found = append(found, "takes a LoaderOption; options belong to NewLoader, never to a single call")
	}

	if api.pkg == cwlcorePath && slices.ContainsFunc(api.params, s.isLoaderParam) {
		found = append(found, "takes a *Loader, which could rebind a process or document to another loader")
	}

	return found
}

func (s shapeTypes) isSaladDoc(t types.Type) bool { return types.Identical(t, s.saladDoc) }

func (s shapeTypes) isOption(t types.Type) bool { return types.Identical(t, s.option) }

func (s shapeTypes) isLoaderParam(t types.Type) bool { return mentions(t, s.isLoaderType) }

func (s shapeTypes) isLoaderType(t types.Type) bool { return types.Identical(t, s.loader) }

// isOutParam reports a pointer to a non-struct value carrying a decoded value or a salad tree (for
// example **salad.Document or *Process), through which a function could hand one out.
func (s shapeTypes) isOutParam(t types.Type) bool {
	ptr, ok := types.Unalias(t).(*types.Pointer)
	if !ok {
		return false
	}

	if _, isStruct := ptr.Elem().Underlying().(*types.Struct); isStruct {
		return false
	}

	return mentions(ptr.Elem(), func(t types.Type) bool { return s.isDecoded(t) || s.isSaladDoc(t) })
}

// libraryPackages lists the module packages the shape rules walk: every one but the commands and salad.
func libraryPackages(t *testing.T) []*types.Package {
	t.Helper()

	var pkgs []*types.Package

	for _, path := range modulePackages(t) {
		if path == saladPath {
			continue
		}

		pkg := importSource(t, path)
		if pkg.Name() != "main" {
			pkgs = append(pkgs, pkg)
		}
	}

	return pkgs
}

func TestOnlyLoaderAndDocumentProduceProcesses(t *testing.T) {
	t.Parallel()

	shape := loadShapeTypes(t)
	checked := 0

	for _, pkg := range libraryPackages(t) {
		for _, api := range exportedAPI(pkg) {
			checked++

			for _, violation := range shape.shapeViolations(&api) {
				t.Errorf("%s %s", api.name, violation)
			}
		}
	}

	if checked < 100 {
		t.Fatalf("checked only %d exported functions, methods and variables; the walk is broken", checked)
	}
}

// stubLoader is the Loader type, as the stubs spell it.
const stubLoader = "*cwlcore.Loader"

// TestTheRulesCatchAViolation runs the rules over stand-in declarations, one per way of opening a door,
// so a walk that silently checks nothing cannot pass.
func TestTheRulesCatchAViolation(t *testing.T) {
	t.Parallel()

	shape := loadShapeTypes(t)

	tests := []struct {
		name   string
		decl   string
		recv   string // the receiver type, or ""
		breaks bool
	}{
		{name: "decode from a node", decl: "func(salad.Node) (cwlcore.Process, error)", breaks: true},
		{name: "concrete process", decl: "func() *cwlcore.Workflow", breaks: true},
		{name: "default loader", decl: "func() " + stubLoader, breaks: true},
		{name: "exported variable", decl: stubLoader, breaks: true},
		{name: "function result", decl: "func() func(salad.Node) (cwlcore.Process, error)", breaks: true},
		{name: "map of processes", decl: "func(salad.Node) map[string]cwlcore.Process", breaks: true},
		{name: "struct result", decl: "func(salad.Node) (*struct{ P cwlcore.Process }, error)", breaks: true},
		{name: "salad tree out", decl: "func() *salad.Document", recv: "*cwlcore.Document", breaks: true},
		{name: "salad tree out-param", decl: "func(**salad.Document)", recv: "*cwlcore.Document", breaks: true},
		{
			name: "per-call options", decl: "func([]byte, ...cwlcore.LoaderOption) (cwlcore.Process, error)",
			recv: stubLoader, breaks: true,
		},
		{name: "rebind", decl: "func(*cwlcore.Document, *cwlcore.Loader)", breaks: true},
		{name: "loader method", decl: "func(salad.Node) (cwlcore.Process, error)", recv: stubLoader},
		{name: "accessor", decl: "func(cwlcore.Process) *cwlcore.RequirementScope"},
		{name: "decoded input", decl: "func(cwlcore.Process) []cwlcore.WorkflowStep"},
	}

	for _, tc := range tests {
		api := stubAPI(t, tc.decl, tc.recv)

		if got := len(shape.shapeViolations(&api)) > 0; got != tc.breaks {
			t.Errorf("%s: breaks a rule = %t, want %t (%v)", tc.name, got, tc.breaks, shape.shapeViolations(&api))
		}
	}
}

// stubAPI type-checks a declaration written against cwlcore and salad into an apiObject in cwlcore: a
// function or method when decl is a func type, otherwise a variable.
func stubAPI(t *testing.T, decl, recv string) apiObject {
	t.Helper()

	src := renderSnippet("var subject "+decl+"\n\nvar receiver "+orNone(recv), "")

	var api apiObject

	withSourceImporter(t, func(fset *token.FileSet, imp types.ImporterFrom) {
		file, err := parser.ParseFile(fset, "stub.go", src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parsing %q: %v", decl, err)
		}

		pkg, err := (&types.Config{Importer: imp}).Check("snippet", fset, []*ast.File{file}, nil)
		if err != nil {
			t.Fatalf("type-checking %q: %v", decl, err)
		}

		var receiver types.Type
		if recv != "" {
			receiver = pkg.Scope().Lookup("receiver").Type()
		}

		api = stubObject(pkg.Scope().Lookup("subject").Type(), receiver)
	})

	return api
}

// stubObject describes a stub declaration of type typ, a method of recv unless recv is nil.
func stubObject(typ, recv types.Type) apiObject {
	api := apiObject{name: "stub", pkg: cwlcorePath, recv: recv, params: nil, results: []types.Type{typ}}

	if sig, ok := typ.(*types.Signature); ok {
		parts := signatureTypes(sig)
		api.params, api.results = parts.params, parts.results
	}

	return api
}

// orNone returns typ, or a type no rule mentions.
func orNone(typ string) string {
	if typ == "" {
		return "struct{}"
	}

	return typ
}

// TestBaseLoaderStaysInternal checks that the base loader, which has no extensions, is reached only by a
// process built in code and by the SchemaDefRequirement resolver, so no Loader method or exported
// variable can decode with it in place of the loader it was asked to use.
func TestBaseLoaderStaysInternal(t *testing.T) {
	t.Parallel()

	core := loadCoreSource(t)
	allowed := []string{"(*ProcessBase).Loader", "(*schemaDefResolver).byName"}

	var sites []string

	for _, file := range core.files {
		forEachUse(file, func(where string, ident *ast.Ident) {
			obj := core.info.Uses[ident]
			if obj != nil && obj.Name() == "baseLoader" && obj.Pkg() != nil && obj.Pkg().Path() == cwlcorePath &&
				obj.Parent() == obj.Pkg().Scope() && !slices.Contains(allowed, where) {
				sites = append(sites, where)
			}
		})
	}

	if len(sites) != 0 {
		t.Errorf("baseLoader is used in %v; only %v may use it", sites, allowed)
	}
}

// TestOneDecoderConstructor checks that a decoder is built, copied or rewired in exactly one place,
// (*Loader).decoder, so every decode runs with its loader's extensions. It goes by type, so an alias or
// a copy of the struct is found too.
func TestOneDecoderConstructor(t *testing.T) {
	t.Parallel()

	core := loadCoreSource(t)
	decoderType := core.lookupType(t, "decoder")

	var sites []string

	for _, file := range core.files {
		forEachNode(file, func(where string, n ast.Node) {
			if core.buildsDecoder(n, decoderType) && where != "(*Loader).decoder" {
				sites = append(sites, where+" at "+core.fset.Position(n.Pos()).String())
			}
		})
	}

	if len(sites) != 0 {
		t.Errorf("a decoder is built, copied or rewired in %v; do it only in (*Loader).decoder", sites)
	}
}

// lookupType returns the named type this package declares as name.
func (c *coreSource) lookupType(t *testing.T, name string) types.Type {
	t.Helper()

	for ident, obj := range c.info.Defs {
		if typeName, ok := obj.(*types.TypeName); ok && ident.Name == name && !typeName.IsAlias() {
			return typeName.Type()
		}
	}

	t.Fatalf("the package declares no type %s", name)

	return nil
}

// buildsDecoder reports whether n makes a decoder value or changes one's wiring: a composite literal,
// new, a copy through *, a variable of the value type or a package-level variable of either type, or an
// assignment to one of its fields.
func (c *coreSource) buildsDecoder(n ast.Node, decoderType types.Type) bool {
	switch node := n.(type) {
	case *ast.CompositeLit:
		return c.isDecoderValue(node, decoderType)
	case *ast.StarExpr:
		return c.isDecoderValue(node, decoderType)
	case *ast.CallExpr:
		return c.newsDecoder(node, decoderType)
	case *ast.ValueSpec:
		return slices.ContainsFunc(node.Names, func(name *ast.Ident) bool {
			return c.declaresDecoder(name, decoderType)
		})
	case *ast.AssignStmt:
		return slices.ContainsFunc(node.Lhs, func(lhs ast.Expr) bool {
			sel, ok := lhs.(*ast.SelectorExpr)

			return ok && c.isDecoderish(sel.X, decoderType) &&
				slices.Contains([]string{"loader", "schema", "declared"}, sel.Sel.Name)
		})
	default:
		return false
	}
}

// newsDecoder reports whether call is new(decoder).
func (c *coreSource) newsDecoder(call *ast.CallExpr, decoderType types.Type) bool {
	fun, ok := call.Fun.(*ast.Ident)

	return ok && fun.Name == "new" && len(call.Args) == 1 && c.isDecoderValue(call.Args[0], decoderType)
}

// isDecoderValue reports whether e is a decoder value (not a pointer to one).
func (c *coreSource) isDecoderValue(e ast.Expr, decoderType types.Type) bool {
	typ := c.info.TypeOf(e)

	return typ != nil && types.Identical(typ, decoderType)
}

// isDecoderish reports whether e is a decoder or a pointer to one.
func (c *coreSource) isDecoderish(e ast.Expr, decoderType types.Type) bool {
	typ := c.info.TypeOf(e)
	if ptr, ok := typ.(*types.Pointer); ok {
		typ = ptr.Elem()
	}

	return typ != nil && types.Identical(typ, decoderType)
}

// declaresDecoder reports whether name declares a decoder value, or a package-level decoder or pointer.
func (c *coreSource) declaresDecoder(name *ast.Ident, decoderType types.Type) bool {
	obj := c.info.Defs[name]
	if obj == nil {
		return false
	}

	if types.Identical(obj.Type(), decoderType) {
		return true
	}

	return obj.Pkg() != nil && obj.Parent() == obj.Pkg().Scope() && c.isDecoderish(name, decoderType)
}

// forEachNode calls fn for every node of file, with the name of the declaration it sits in.
func forEachNode(file *ast.File, fn func(where string, n ast.Node)) {
	for _, decl := range file.Decls {
		where := declName(decl)

		ast.Inspect(decl, func(n ast.Node) bool {
			if n != nil {
				fn(where, n)
			}

			return true
		})
	}
}

// forEachUse calls fn for every identifier of file, with the name of the declaration it sits in.
func forEachUse(file *ast.File, fn func(where string, ident *ast.Ident)) {
	forEachNode(file, func(where string, n ast.Node) {
		if ident, ok := n.(*ast.Ident); ok {
			fn(where, ident)
		}
	})
}

// declName names a top-level declaration: "(*T).name", "(T).name", "name", or "var"/"const"/"type".
func declName(decl ast.Decl) string {
	fn, ok := decl.(*ast.FuncDecl)
	if !ok {
		if gen, isGen := decl.(*ast.GenDecl); isGen {
			return strings.ToLower(gen.Tok.String()) + " declaration"
		}

		return "declaration"
	}

	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}

	recv := fn.Recv.List[0].Type
	if star, isStar := recv.(*ast.StarExpr); isStar {
		if ident, isIdent := star.X.(*ast.Ident); isIdent {
			return "(*" + ident.Name + ")." + fn.Name.Name
		}
	}

	if ident, isIdent := recv.(*ast.Ident); isIdent {
		return "(" + ident.Name + ")." + fn.Name.Name
	}

	return fn.Name.Name
}

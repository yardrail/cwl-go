package cwlcore

import (
	"bytes"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// The API guard tests (api_nocompile_test.go, api_shape_test.go) type-check Go source against this
// module's packages, read from source, so they see the exported API exactly as a caller does. They share
// one source importer, which type-checks each package and its dependencies once per test binary; the
// first use costs a few seconds. The guards are skipped under -short, and when the test binary runs
// outside the module's source tree (go test -c, then run elsewhere), since they have no source to read.

const (
	modulePath  = "github.com/yardrail/cwl-go"
	cwlcorePath = modulePath + "/pkg/cwlcore"
	saladPath   = modulePath + "/pkg/salad"
)

// moduleRoot is the module's root directory, relative to this package's directory.
var moduleRoot = filepath.Join("..", "..")

// sourceTypes is the shared source importer. It is not safe for concurrent use, so every use holds mu.
var sourceTypes = struct {
	mu       sync.Mutex
	fset     *token.FileSet
	importer types.ImporterFrom
	core     *coreSource
}{
	mu:       sync.Mutex{},
	fset:     token.NewFileSet(),
	importer: nil,
	core:     nil,
}

// requireGuards skips the calling test under -short or outside the module's source tree.
func requireGuards(t *testing.T) {
	t.Helper()

	if testing.Short() {
		t.Skip("the API guards type-check the module from source; run without -short")
	}

	mod, err := os.ReadFile(filepath.Join(moduleRoot, "go.mod"))
	if err != nil || !bytes.Contains(mod, []byte("module "+modulePath+"\n")) {
		t.Skipf("the API guards need the %s source tree; %s/go.mod is not it", modulePath, moduleRoot)
	}
}

// withSourceImporter runs fn with the shared importer and its file set, creating them on first use.
func withSourceImporter(t *testing.T, fn func(fset *token.FileSet, imp types.ImporterFrom)) {
	t.Helper()
	requireGuards(t)

	sourceTypes.mu.Lock()
	defer sourceTypes.mu.Unlock()

	if sourceTypes.importer == nil {
		imp, ok := importer.ForCompiler(sourceTypes.fset, "source", nil).(types.ImporterFrom)
		if !ok {
			t.Fatal("the source importer does not implement types.ImporterFrom")
		}

		sourceTypes.importer = imp
	}

	fn(sourceTypes.fset, sourceTypes.importer)
}

// importSource type-checks the package at path from source.
func importSource(t *testing.T, path string) *types.Package {
	t.Helper()

	var pkg *types.Package

	withSourceImporter(t, func(_ *token.FileSet, imp types.ImporterFrom) {
		var err error

		pkg, err = imp.Import(path)
		if err != nil {
			t.Fatalf("type-checking %s from source: %v", path, err)
		}
	})

	return pkg
}

// modulePackages lists the import paths of every package in the module.
func modulePackages(t *testing.T) []string {
	t.Helper()
	requireGuards(t)

	cmd := exec.CommandContext(t.Context(), "go", "list", "./...")
	cmd.Dir = moduleRoot

	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("listing the module's packages: %v", err)
	}

	return strings.Fields(string(out))
}

// typeCheck type-checks one file of package snippet and returns the errors it reports.
func typeCheck(t *testing.T, src string) []types.Error {
	t.Helper()

	var errs []types.Error

	withSourceImporter(t, func(fset *token.FileSet, imp types.ImporterFrom) {
		file, err := parser.ParseFile(fset, "snippet.go", src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parsing the snippet: %v\n%s", err, src)
		}

		conf := types.Config{
			Importer: imp,
			Error: func(err error) {
				if typeErr, ok := err.(types.Error); ok { //nolint:errorlint // types.Config.Error passes types.Error.
					errs = append(errs, typeErr)
				}
			},
		}

		// The errors are collected by conf.Error; Check returns only the first of them.
		_, _ = conf.Check("snippet", fset, []*ast.File{file}, nil) //nolint:errcheck // Collected above.
	})

	return errs
}

// coreSource is this package's own non-test source, parsed and type-checked, for the source rules.
type coreSource struct {
	fset  *token.FileSet
	files []*ast.File
	info  *types.Info
}

// loadCoreSource parses and type-checks this package's non-test files once per test binary.
func loadCoreSource(t *testing.T) *coreSource {
	t.Helper()

	var core *coreSource

	withSourceImporter(t, func(fset *token.FileSet, imp types.ImporterFrom) {
		if sourceTypes.core != nil {
			core = sourceTypes.core

			return
		}

		files := parseCoreFiles(t, fset)

		info := &types.Info{
			Types: make(map[ast.Expr]types.TypeAndValue),
			Defs:  make(map[*ast.Ident]types.Object),
			Uses:  make(map[*ast.Ident]types.Object),
		}

		conf := types.Config{Importer: imp}

		_, err := conf.Check(cwlcorePath, fset, files, info)
		if err != nil {
			t.Fatalf("type-checking the package source: %v", err)
		}

		sourceTypes.core = &coreSource{fset: fset, files: files, info: info}
		core = sourceTypes.core
	})

	return core
}

// parseCoreFiles parses this package's non-test files.
func parseCoreFiles(t *testing.T, fset *token.FileSet) []*ast.File {
	t.Helper()

	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("listing the package source: %v", err)
	}

	files := make([]*ast.File, 0, len(paths))

	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}

		file, parseErr := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if parseErr != nil {
			t.Fatalf("parsing %s: %v", path, parseErr)
		}

		files = append(files, file)
	}

	return files
}

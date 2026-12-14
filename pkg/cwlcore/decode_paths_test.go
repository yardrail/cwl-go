package cwlcore

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/yardrail/cwl-go/pkg/salad"
)

// Every way of getting a process out of a document must decode with the loader's extensions. The test is
// the product of the paths below, the loaders below, and two fixtures: a workflow whose step declares a
// cwltool:Loop (testdata/paths/loop*.cwl) and a host class that extends Workflow (testdata/paths/host*.cwl).

// pathFixture names one fixture under testdata/paths.
type pathFixture string

const (
	fixtureLoop pathFixture = "loop"
	fixtureHost pathFixture = "host"
)

// file is the fixture's single-process document.
func (f pathFixture) file() string {
	return pathsFixture(string(f) + ".cwl")
}

// pathsFixture returns the absolute path of a testdata/paths document.
func pathsFixture(name string) string {
	abs, err := filepath.Abs(filepath.Join("testdata", "paths", name))
	if err != nil {
		panic(err)
	}

	return abs
}

// decodePath obtains the fixture's process through one entry point. It returns the process the fixture
// describes and every process the path produced, so the test can check all of them.
type decodePath struct {
	name   string
	decode func(ctx context.Context, l *Loader, f pathFixture) (Process, error)
	// validates is false for the one path that does not validate (Adopt).
	validates bool
}

var decodePaths = []decodePath{
	{name: "load", validates: true, decode: func(ctx context.Context, l *Loader, f pathFixture) (Process, error) {
		src, err := os.ReadFile(f.file())
		if err != nil {
			return nil, err
		}

		return l.Load(ctx, src, "file://"+f.file())
	}},
	{name: "load file", validates: true, decode: func(ctx context.Context, l *Loader, f pathFixture) (Process, error) {
		return l.LoadFile(ctx, f.file())
	}},
	{
		name:      "document decode",
		validates: true,
		decode: func(ctx context.Context, l *Loader, f pathFixture) (Process, error) {
			src, err := os.ReadFile(f.file())
			if err != nil {
				return nil, err
			}

			doc, err := l.LoadDocument(ctx, src, "file://"+f.file())
			if err != nil {
				return nil, err
			}

			return doc.Decode()
		},
	},
	{
		name:      "document decode all",
		validates: true,
		decode: func(ctx context.Context, l *Loader, f pathFixture) (Process, error) {
			doc, err := l.LoadFileDocument(ctx, f.file())
			if err != nil {
				return nil, err
			}

			all, err := doc.DecodeAll()
			if err != nil {
				return nil, err
			}

			return onlyProcess(all)
		},
	},
	{name: "node", validates: true, decode: func(ctx context.Context, l *Loader, f pathFixture) (Process, error) {
		doc, err := l.LoadFileDocument(ctx, f.file())
		if err != nil {
			return nil, err
		}

		return doc.DecodeNode(doc.Root())
	}},
	{name: "adopt", validates: false, decode: func(_ context.Context, l *Loader, f pathFixture) (Process, error) {
		doc, err := resolveWithoutValidating(l, f.file())
		if err != nil {
			return nil, err
		}

		adopted, err := l.Adopt(doc)
		if err != nil {
			return nil, err
		}

		return adopted.Decode()
	}},
	{
		name:      "external run",
		validates: true,
		decode: func(ctx context.Context, l *Loader, f pathFixture) (Process, error) {
			parent, err := l.LoadFile(ctx, pathsFixture("parent_"+string(f)+".cwl"))
			if err != nil {
				return nil, err
			}

			return runOfOnlyStep(parent)
		},
	},
	{
		name:      "graph member",
		validates: true,
		decode: func(ctx context.Context, l *Loader, f pathFixture) (Process, error) {
			return l.LoadFile(ctx, pathsFixture(string(f)+"_graph.cwl")+"#main")
		},
	},
}

// pathLoader is one loader configuration and what it makes of each fixture.
type pathLoader struct {
	name string
	exts func(host *salad.LoadedSchema) []Extension
	// loop: the loader lifts the loop. Validation also needs it.
	loop bool
	// host: the loader's schema describes the host class.
	host bool
}

var pathLoaders = []pathLoader{
	{name: "none", exts: func(*salad.LoadedSchema) []Extension { return nil }},
	{name: "loop", loop: true, exts: func(*salad.LoadedSchema) []Extension { return []Extension{Loop()} }},
	{
		name: "host",
		host: true,
		exts: func(h *salad.LoadedSchema) []Extension { return []Extension{SchemaExtension(h)} },
	},
	{
		name: "loop then host", loop: true, host: true,
		exts: func(h *salad.LoadedSchema) []Extension { return []Extension{Loop(), SchemaExtension(h)} },
	},
	{
		name: "host then loop", loop: true, host: true,
		exts: func(h *salad.LoadedSchema) []Extension { return []Extension{SchemaExtension(h), Loop()} },
	},
}

func TestEveryPathHonorsTheLoader(t *testing.T) {
	t.Parallel()

	host := loadExtensionSchema(t)

	for _, loader := range pathLoaders {
		l := testLoader(t, WithExtensions(loader.exts(host)...), Strict(true))

		for _, path := range decodePaths {
			t.Run(loader.name+"/"+path.name+"/loop", func(t *testing.T) {
				t.Parallel()

				process, err := path.decode(t.Context(), l, fixtureLoop)
				checkLoopCell(
					t,
					l,
					cellOutcome{loads: loader.loop, applies: loader.loop},
					process,
					err,
				)
			})

			t.Run(loader.name+"/"+path.name+"/host", func(t *testing.T) {
				t.Parallel()

				process, err := path.decode(t.Context(), l, fixtureHost)
				checkHostCell(
					t,
					l,
					cellOutcome{loads: loader.host || !path.validates, applies: loader.host},
					process,
					err,
				)
			})
		}
	}
}

// cellOutcome is what one path and loader should make of a fixture.
type cellOutcome struct {
	// loads: the path produces a process (a validating path refuses what the loader's schema lacks).
	loads bool
	// applies: the loader enables the extension the fixture needs.
	applies bool
}

// checkLoopCell checks the loop fixture's process: lifted when the loader has the extension, otherwise
// refused on every path (by validation, or through Adopt by the decoder, since the loader lacks Loop).
func checkLoopCell(t *testing.T, l *Loader, want cellOutcome, process Process, err error) {
	t.Helper()

	if !want.loads {
		if err == nil {
			t.Fatal("loaded a loop without the extension enabled")
		}

		return
	}

	if err != nil {
		t.Fatalf("decode: %v", err)
	}

	assertBoundTo(t, l, process)

	assertLift(t, onlyStep(t, process), want.applies)
}

// assertLift checks that step's loop was lifted, or kept as its only (raw) requirement.
func assertLift(t *testing.T, step *WorkflowStep, lifted bool) {
	t.Helper()

	classes := requirementClasses(step.Requirements)

	switch {
	case lifted && (step.Loop == nil || slices.Contains(classes, ClassLoop)):
		t.Errorf("Loop = %+v, requirements = %v; want the loop lifted", step.Loop, classes)
	case !lifted && (step.Loop != nil || !slices.Equal(classes, []string{ClassLoop})):
		t.Errorf("Loop = %+v, requirements = %v; want the loop kept as a raw requirement", step.Loop, classes)
	default:
	}
}

// requirementClasses lists the classes of requirements, in order.
func requirementClasses(requirements []ProcessRequirement) []string {
	classes := make([]string, 0, len(requirements))
	for _, requirement := range requirements {
		classes = append(classes, requirement.Class())
	}

	return classes
}

// checkHostCell checks the host fixture's process: an *ExtensionWorkflow when the loader's schema
// describes the class, otherwise a *RawProcess (only reachable through Adopt).
func checkHostCell(t *testing.T, l *Loader, want cellOutcome, process Process, err error) {
	t.Helper()

	if !want.loads {
		if err == nil {
			t.Fatal("loaded a host class the loader's schema does not describe")
		}

		return
	}

	if err != nil {
		t.Fatalf("decode: %v", err)
	}

	assertBoundTo(t, l, process)

	_, isExt := process.(*ExtensionWorkflow)
	_, isRaw := process.(*RawProcess)

	if want.applies != isExt || want.applies == isRaw {
		t.Errorf("process is %T, want an *ExtensionWorkflow: %t", process, want.applies)
	}
}

// assertBoundTo checks that p and every process under its steps report l as their loader.
func assertBoundTo(t *testing.T, l *Loader, p Process) {
	t.Helper()

	if p == nil {
		return
	}

	if p.Loader() != l {
		t.Errorf("%s reports another loader", describeProcess(p))
	}

	sc, ok := p.(StepContainer)
	if !ok {
		return
	}

	steps := sc.WorkflowSteps()
	for i := range steps {
		assertBoundTo(t, l, steps[i].Run.Process)
	}
}

// onlyStep returns the single step of a workflow process.
func onlyStep(t *testing.T, p Process) *WorkflowStep {
	t.Helper()

	sc, ok := p.(StepContainer)
	if !ok || len(sc.WorkflowSteps()) != 1 {
		t.Fatalf("process = %#v, want a workflow with one step", p)
	}

	return &sc.WorkflowSteps()[0]
}

// onlyProcess returns the one process of a single-process document.
func onlyProcess(all map[string]Process) (Process, error) {
	for _, process := range all {
		if len(all) == 1 {
			return process, nil
		}
	}

	return nil, errNoDocument
}

// runOfOnlyStep returns the process the only step of parent runs.
func runOfOnlyStep(parent Process) (Process, error) {
	sc, ok := parent.(StepContainer)
	if !ok || len(sc.WorkflowSteps()) != 1 {
		return nil, errNoDocument
	}

	return sc.WorkflowSteps()[0].Run.Process, nil
}

// resolveWithoutValidating resolves a document with the loader's v1.2 schema, as a caller that validates
// on its own would before handing the tree to Adopt.
func resolveWithoutValidating(l *Loader, path string) (*salad.Document, error) {
	src, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	parsed, err := salad.Parse("file://"+path, src)
	if err != nil {
		return nil, err
	}

	loaded, err := l.Schema(CWLVersionV12)
	if err != nil {
		return nil, err
	}

	return loaded.NewLoader(nil).LoadNode(parsed, "file://"+path)
}

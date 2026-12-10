package cwlcore

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/yardrail/cwl-go/pkg/salad"
)

// The identifiers the loop document template resolves to, under loopBase.
const (
	loopBase = "file:///loop.cwl"
	loopStep = loopBase + "#iter"
	loopIn1  = loopStep + "/i1"
	loopIn2  = loopStep + "/i2"
	loopOut1 = loopStep + "/o1"
	loopOut2 = loopStep + "/o2"
)

// The loop requirement body lines the tables share.
const (
	loopCondition  = "$(inputs.i1 < 10)"
	lineLoopWhen   = keyLoopWhen + ": " + loopCondition
	lineLoopI1O1   = "loop: {i1: o1}"
	lineMethodAll  = "outputMethod: all"
	lineOutputSrc  = "loop: {i1: {outputSource: o1}}"
	methodFirst    = "first"
	exprAlwaysTrue = "$(true)"
	wantInRequired = "requirements"
	symbolAll      = "all"
)

// loopDoc is the variable parts of the loop document template.
type loopDoc struct {
	version      string // cwlVersion; empty means v1.2
	workflowReqs string // extra entries of the Workflow's requirements list
	stepExtra    string // extra step fields (when, scatter)
	stepReqs     string // the step's requirements list entries
	stepHints    string // the step's hints list entries
	toolReqs     string // the inline tool's requirements list entries
}

// render renders the document: a Workflow with one ExpressionTool step taking i1 and i2 and producing
// o1 and o2. List entries are indented to sit under the key they belong to.
func (d *loopDoc) render() []byte {
	version := d.version
	if version == "" {
		version = CWLVersionV12
	}

	parts := []string{
		"cwlVersion: " + version + "\nclass: Workflow\n",
		"$namespaces:\n  cwltool: \"http://commonwl.org/cwltool#\"\n",
		"requirements:\n  - class: InlineJavascriptRequirement\n" + d.workflowReqs,
		"inputs:\n  i1: int\n  i2: int\noutputs:\n  final:\n    type: int\n    outputSource: iter/o1\n",
		"steps:\n  iter:\n" + d.stepExtra,
		"    in: {i1: i1, i2: i2}\n    out: [o1, o2]\n",
		section("    requirements:\n", d.stepReqs),
		section("    hints:\n", d.stepHints),
		"    run:\n      class: ExpressionTool\n",
		section("      requirements:\n", d.toolReqs),
		"      inputs: {i1: int, i2: int}\n      outputs: {o1: int, o2: int}\n",
		"      expression: \"$({'o1': inputs.i1 + 1, 'o2': inputs.i2})\"\n",
	}

	return []byte(strings.Join(parts, ""))
}

// section renders a keyed block, or nothing when it has no entries.
func section(key, entries string) string {
	if entries == "" {
		return ""
	}

	return key + entries
}

// loopReq renders a cwltool:Loop list entry at the given indent from its YAML body lines.
func loopReq(indent string, body ...string) string {
	lines := make([]string, 0, len(body)+1)
	lines = append(lines, indent+"- class: cwltool:Loop\n")

	for _, line := range body {
		lines = append(lines, indent+"  "+line+"\n")
	}

	return strings.Join(lines, "")
}

// stepLoopReq is a loop under the step's requirements.
func stepLoopReq(body ...string) string {
	return loopReq("      ", body...)
}

// loadLoopDoc loads doc with the loop extension and strict validation, plus any extra options.
func loadLoopDoc(t *testing.T, doc *loopDoc, opts ...LoadOption) (Process, error) {
	t.Helper()

	all := append([]LoadOption{WithLoopExtension(), Strict(true)}, opts...)

	return Load(t.Context(), doc.render(), loopBase, all...)
}

// loopStepOf returns the only step of a decoded loop document.
func loopStepOf(t *testing.T, process Process) *WorkflowStep {
	t.Helper()

	workflow, ok := process.(*Workflow)
	if !ok || len(workflow.Steps) != 1 {
		t.Fatalf("decoded %T, want a Workflow with one step", process)
	}

	return &workflow.Steps[0]
}

// comparableLoop renders a StepLoop with its default nodes as plain values, for comparison.
func comparableLoop(loop *StepLoop) map[string]any {
	if loop == nil {
		return nil
	}

	entries := make([]map[string]any, 0, len(loop.Inputs))

	for index := range loop.Inputs {
		entry := &loop.Inputs[index]
		entries = append(entries, map[string]any{
			"default":   salad.ToAny(entry.Default),
			"id":        entry.ID,
			"valueFrom": entry.ValueFrom,
			"linkMerge": entry.LinkMerge,
			"pickValue": entry.PickValue,
			"source":    entry.Source,
		})
	}

	return map[string]any{"when": loop.When, "outputMethod": loop.OutputMethod, "entries": entries}
}

// loopEntry builds one expected loop entry.
func loopEntry(id string, sources ...string) LoopInput {
	return LoopInput{ID: id, Source: sources}
}

// assertLiftedLoop checks that step carries want as its loop, and that no Loop is left in its requirements.
func assertLiftedLoop(t *testing.T, step *WorkflowStep, want *StepLoop) {
	t.Helper()

	if got, expected := comparableLoop(step.Loop), comparableLoop(want); !reflect.DeepEqual(got, expected) {
		t.Fatalf("Loop = %#v\nwant %#v", got, expected)
	}

	for _, requirement := range step.Requirements {
		if requirement.Class() == ClassLoop {
			t.Fatalf("the Loop requirement was left in the step's requirements: %#v", step.Requirements)
		}
	}
}

func TestLoadLoop(t *testing.T) {
	t.Parallel()

	shorthand := []LoopInput{loopEntry(loopIn1, loopOut1)}
	last := StepLoop{When: loopCondition, OutputMethod: LoopLastIteration, Inputs: shorthand}
	all := StepLoop{When: loopCondition, OutputMethod: LoopAllIterations, Inputs: shorthand}

	cases := []struct {
		name string
		body []string
		want StepLoop
	}{
		{name: "map shorthand", body: []string{lineLoopWhen, lineLoopI1O1, "outputMethod: last"}, want: last},
		{name: "outputMethod omitted", body: []string{lineLoopWhen, lineLoopI1O1}, want: last},
		{name: "outputMethod all", body: []string{lineLoopWhen, lineLoopI1O1, lineMethodAll}, want: all},
		{
			name: "alias last_iteration",
			body: []string{lineLoopWhen, lineLoopI1O1, "outputMethod: last_iteration"},
			want: last,
		},
		{
			name: "alias all_iterations",
			body: []string{lineLoopWhen, lineLoopI1O1, "outputMethod: all_iterations"},
			want: all,
		},
		{
			name: "object entry",
			body: []string{
				lineLoopWhen,
				"loop: {i1: {loopSource: [o1, o2], linkMerge: merge_flattened, pickValue: first_non_null, " +
					"valueFrom: $(self), default: 5}}",
			},
			want: StepLoop{When: loopCondition, OutputMethod: LoopLastIteration, Inputs: []LoopInput{{
				Default:   salad.NewIntNode(salad.SourceLine{}, 5),
				ID:        loopIn1,
				ValueFrom: "$(self)",
				LinkMerge: LinkMergeFlattened,
				PickValue: PickFirstNonNull,
				Source:    []string{loopOut1, loopOut2},
			}}},
		},
		{name: "list form", body: []string{lineLoopWhen, "loop: [{id: i1, loopSource: o1}]"}, want: last},
		{
			name: "valueFrom only",
			body: []string{lineLoopWhen, "loop: {i1: {valueFrom: $(inputs.i1 + 1)}}"},
			want: StepLoop{When: loopCondition, OutputMethod: LoopLastIteration, Inputs: []LoopInput{{
				ID: loopIn1, ValueFrom: "$(inputs.i1 + 1)",
			}}},
		},
		{
			name: "empty loop field",
			body: []string{lineLoopWhen, "loop: []"},
			want: StepLoop{When: loopCondition, OutputMethod: LoopLastIteration, Inputs: make([]LoopInput, 0)},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			process, err := loadLoopDoc(t, &loopDoc{stepReqs: stepLoopReq(tc.body...)})
			if err != nil {
				t.Fatalf("Load: %v", err)
			}

			assertLiftedLoop(t, loopStepOf(t, process), &tc.want)
		})
	}
}

func TestLoadWithoutALoopLeavesTheStepAlone(t *testing.T) {
	t.Parallel()

	process, err := loadLoopDoc(t, &loopDoc{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	step := loopStepOf(t, process)
	if step.Loop != nil || step.Requirements != nil {
		t.Fatalf("Loop = %+v, Requirements = %+v; want neither", step.Loop, step.Requirements)
	}
}

func TestLoadLoopKeepsTheStepsOtherRequirements(t *testing.T) {
	t.Parallel()

	reqs := "      - class: StepInputExpressionRequirement\n" + stepLoopReq(lineLoopWhen, lineLoopI1O1)

	process, err := loadLoopDoc(t, &loopDoc{stepReqs: reqs})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	step := loopStepOf(t, process)
	if step.Loop == nil || len(step.Requirements) != 1 ||
		step.Requirements[0].Class() != ClassStepInputExpressionRequirement {
		t.Fatalf(
			"Loop = %+v, Requirements = %+v; want the loop lifted and the other kept",
			step.Loop,
			step.Requirements,
		)
	}
}

// loadRejectCase is one document [Load] must refuse.
type loadRejectCase struct {
	wantIs   error
	name     string
	wantText string
	doc      loopDoc
	noExt    bool
	lenient  bool
}

// loadRejectCases is the table for [TestLoadLoopRejects].
func loadRejectCases() []loadRejectCase {
	valid := stepLoopReq(lineLoopWhen, lineLoopI1O1)

	return []loadRejectCase{
		{name: "extension not enabled", doc: loopDoc{stepReqs: valid}, noExt: true, wantText: ClassLoop},
		{name: "v1.1 document", doc: loopDoc{version: CWLVersionV11, stepReqs: valid}},
		{name: "missing loopWhen", doc: loopDoc{stepReqs: stepLoopReq(lineLoopI1O1)}, wantText: keyLoopWhen},
		{
			name: "with when", doc: loopDoc{stepExtra: "    when: " + exprAlwaysTrue + "\n", stepReqs: valid},
			wantIs: ErrInvalidLoop, wantText: keyWhen,
		},
		{
			name: "with scatter", doc: loopDoc{stepExtra: "    scatter: i1\n", stepReqs: valid},
			wantIs: ErrInvalidLoop, wantText: keyScatter,
		},
		{
			name: "under step hints", doc: loopDoc{stepHints: valid},
			wantIs: ErrInvalidLoop, wantText: wantInRequired,
		},
		{
			// A loopSource here would name no output of anything, and fail link resolution first.
			name: "on the workflow",
			doc: loopDoc{
				workflowReqs: loopReq("  ", lineLoopWhen, "loop: {i1: {valueFrom: $(1)}}"),
			},
			wantIs: ErrInvalidLoop, wantText: wantInRequired,
		},
		{
			name: "on the workflow, with a loopSource",
			doc:  loopDoc{workflowReqs: loopReq("  ", lineLoopWhen, lineLoopI1O1)},
		},
		{
			name: "on the run tool", doc: loopDoc{toolReqs: loopReq("        ", lineLoopWhen, lineLoopI1O1)},
			wantIs: ErrInvalidLoop, wantText: wantInRequired,
		},
		{
			name: "two loops on a step", doc: loopDoc{stepReqs: valid + valid},
			wantIs: ErrInvalidLoop, wantText: "only one",
		},
		{
			name:   "unknown loop input",
			doc:    loopDoc{stepReqs: stepLoopReq(lineLoopWhen, "loop: {nope: o1}")},
			wantIs: ErrInvalidLoop, wantText: "nope",
		},
		{
			name:     "unknown loopSource",
			doc:      loopDoc{stepReqs: stepLoopReq(lineLoopWhen, "loop: {i1: nope}")},
			wantText: "nope",
		},
		{
			name:   "empty entry",
			doc:    loopDoc{stepReqs: stepLoopReq(lineLoopWhen, "loop: {i1: {}}")},
			wantIs: ErrInvalidLoop, wantText: "i1",
		},
		{
			name:     "bad outputMethod",
			doc:      loopDoc{stepReqs: stepLoopReq(lineLoopWhen, lineLoopI1O1, "outputMethod: "+methodFirst)},
			wantText: keyOutputMethod,
		},
		{
			name:     "outputSource in entry, strict",
			doc:      loopDoc{stepReqs: stepLoopReq(lineLoopWhen, lineOutputSrc)},
			wantText: "outputSource",
		},
		{
			name:    "outputSource in entry, not strict",
			doc:     loopDoc{stepReqs: stepLoopReq(lineLoopWhen, lineOutputSrc)},
			lenient: true,
			wantIs:  ErrInvalidLoop,
		},
	}
}

func TestLoadLoopRejects(t *testing.T) {
	t.Parallel()

	for _, tc := range loadRejectCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			opts := []LoadOption{WithLoopExtension(), Strict(!tc.lenient)}
			if tc.noExt {
				opts = []LoadOption{Strict(true)}
			}

			_, err := Load(t.Context(), tc.doc.render(), loopBase, opts...)
			assertLoadRejected(t, err, tc.wantIs, tc.wantText)
		})
	}
}

// assertLoadRejected checks that err is set, wraps wantIs (when set), and mentions wantText somewhere in its tree.
func assertLoadRejected(t *testing.T, err, wantIs error, wantText string) {
	t.Helper()

	if err == nil {
		t.Fatal("Load accepted the document")
	}

	if wantIs != nil && !errors.Is(err, wantIs) {
		t.Errorf("error = %v, want one wrapping %v", err, wantIs)
	}

	if rendered := explainLoopError(err); !strings.Contains(rendered, wantText) {
		t.Errorf("error does not mention %q:\n%s", wantText, rendered)
	}
}

// explainLoopError renders every message in an error tree, so a test can find text in a nested leaf.
func explainLoopError(err error) string {
	if tree, ok := errors.AsType[*salad.Error](err); ok {
		return tree.Pretty()
	}

	return err.Error()
}

// validLoopStep is a typed loop step that passes [CheckStepLoop].
func validLoopStep() WorkflowStep {
	return WorkflowStep{
		ID:  loopStep,
		In:  []WorkflowStepInput{{ID: loopIn1}, {ID: loopIn2}},
		Out: []WorkflowStepOutput{{ID: loopOut1}},
		Loop: &StepLoop{
			When:         loopCondition,
			OutputMethod: LoopAllIterations,
			Inputs:       []LoopInput{loopEntry(loopIn1, loopOut1)},
		},
	}
}

func TestCheckStepLoop(t *testing.T) {
	t.Parallel()

	cases := []struct {
		wantErr error
		mutate  func(*WorkflowStep)
		name    string
	}{
		{name: "nil loop", mutate: func(s *WorkflowStep) { s.Loop = nil }},
		{name: "valid", mutate: func(*WorkflowStep) {}},
		{name: "method unset", mutate: func(s *WorkflowStep) { s.Loop.OutputMethod = "" }},
		{name: "default only", mutate: func(s *WorkflowStep) {
			s.Loop.Inputs = []LoopInput{{ID: loopIn2, Default: salad.NewIntNode(salad.SourceLine{}, 1)}}
		}},
		{name: "empty When", mutate: func(s *WorkflowStep) { s.Loop.When = "  " }, wantErr: ErrInvalidLoop},
		{name: "When on step", mutate: func(s *WorkflowStep) { s.When = exprAlwaysTrue }, wantErr: ErrInvalidLoop},
		{
			name:    "Scatter on step",
			mutate:  func(s *WorkflowStep) { s.Scatter = []string{loopIn1} },
			wantErr: ErrInvalidLoop,
		},
		{
			name:    "unknown input id",
			mutate:  func(s *WorkflowStep) { s.Loop.Inputs[0].ID = loopStep + "/nope" },
			wantErr: ErrInvalidLoop,
		},
		{
			name:    "duplicate input id",
			mutate:  func(s *WorkflowStep) { s.Loop.Inputs = append(s.Loop.Inputs, loopEntry(loopIn1, loopOut1)) },
			wantErr: ErrInvalidLoop,
		},
		{
			name:    "unknown source id",
			mutate:  func(s *WorkflowStep) { s.Loop.Inputs[0].Source = []string{loopStep + "/nope"} },
			wantErr: ErrInvalidLoop,
		},
		{
			name:    "source is an input",
			mutate:  func(s *WorkflowStep) { s.Loop.Inputs[0].Source = []string{loopIn2} },
			wantErr: ErrInvalidLoop,
		},
		{name: "empty entry", mutate: func(s *WorkflowStep) { s.Loop.Inputs[0].Source = nil }, wantErr: ErrInvalidLoop},
		{
			// cwltool accepts an entry whose only field is default: null; it sets the input to null.
			name: "null default only",
			mutate: func(s *WorkflowStep) {
				s.Loop.Inputs[0] = LoopInput{ID: loopIn1, Default: salad.NewNullNode(salad.SourceLine{})}
			},
		},
		{
			name:    "unknown OutputMethod",
			mutate:  func(s *WorkflowStep) { s.Loop.OutputMethod = methodFirst },
			wantErr: ErrInvalidLoop,
		},
		{
			name:    "cwltool symbol in the typed model",
			mutate:  func(s *WorkflowStep) { s.Loop.OutputMethod = "all" },
			wantErr: ErrInvalidLoop,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			step := validLoopStep()
			tc.mutate(&step)

			err := CheckStepLoop(&step)
			if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil) != (err == nil) {
				t.Fatalf("CheckStepLoop = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestLoopOutputMethodSymbols(t *testing.T) {
	t.Parallel()

	cases := map[string]LoopOutputMethod{
		"":                                       LoopLastIteration,
		"last":                                   LoopLastIteration,
		"all":                                    LoopAllIterations,
		"last_iteration":                         LoopLastIteration,
		"all_iterations":                         LoopAllIterations,
		cwltoolNamespace + "LoopOutputModes/all": LoopAllIterations,
		methodFirst:                              methodFirst,
	}

	for symbol, want := range cases {
		if got := loopOutputMethod(symbol); got != want {
			t.Errorf("loopOutputMethod(%q) = %q, want %q", symbol, got, want)
		}
	}
}

func TestLoopExtensionSchemaMergesWithOthers(t *testing.T) {
	t.Parallel()

	loop, err := LoopExtensionSchema()
	if err != nil {
		t.Fatalf("LoopExtensionSchema: %v", err)
	}

	merged, err := MergeExtensionSchemas([]*salad.LoadedSchema{loop, loadExtensionSchema(t)})
	if err != nil {
		t.Fatalf("MergeExtensionSchemas: %v", err)
	}

	doc := &loopDoc{stepReqs: stepLoopReq(lineLoopWhen, lineLoopI1O1)}

	process, err := Load(t.Context(), doc.render(), loopBase,
		WithPremergedSchema(merged), WithLoopExtension(), Strict(true))
	if err != nil {
		t.Fatalf("Load with the premerged schema: %v", err)
	}

	if loopStepOf(t, process).Loop == nil {
		t.Fatal("the premerged schema loaded the document but the loop was not lifted")
	}

	// The extension fixture's own classes still validate against the same merged schema.
	_, err = Load(t.Context(), fixtureSource(t, "extension_process.cwl"), fixturePath("extension_process.cwl"),
		WithPremergedSchema(merged), Strict(true))
	if err != nil {
		t.Fatalf("Load of the other extension's document: %v", err)
	}
}

func TestLoopExtensionComposesWithAnotherExtension(t *testing.T) {
	t.Parallel()

	doc := &loopDoc{stepReqs: stepLoopReq(lineLoopWhen, lineLoopI1O1)}

	process, err := loadLoopDoc(t, doc, WithExtensionSchema(loadExtensionSchema(t)))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if loopStepOf(t, process).Loop == nil {
		t.Fatal("the loop was not lifted")
	}
}

func TestLoopSchemaIsVendoredWithItsLicense(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"schema-ext/cwltool-loop.yml", "schema-ext/LICENSE.txt", "schema-ext/README.md"} {
		data, err := schemaExtFS.ReadFile(name)
		if err != nil || len(data) == 0 {
			t.Errorf("embedded %s: %d bytes, %v", name, len(data), err)
		}
	}
}

func TestLoopHintsLoadWithoutTheExtension(t *testing.T) {
	t.Parallel()

	stepHint := &loopDoc{stepHints: stepLoopReq(lineLoopWhen, lineLoopI1O1)}
	toolHint := &loopDoc{}
	src := strings.Replace(string(toolHint.render()), "      class: ExpressionTool\n",
		"      class: ExpressionTool\n      hints:\n"+loopReq("        ", lineLoopWhen, "loop: []"), 1)

	for name, doc := range map[string][]byte{"step hint": stepHint.render(), "tool hint": []byte(src)} {
		assertLoadsWithoutLifting(t, name, doc)
	}

	process, err := Load(t.Context(), stepHint.render(), loopBase)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	hints := loopStepOf(t, process).Hints
	if len(hints) != 1 {
		t.Fatalf("hints = %#v, want the Loop kept", hints)
	}

	if raw, ok := hints[0].(*RawHint); !ok || raw.ClassIRI != ClassLoop {
		t.Errorf("hint = %#v, want a RawHint of %s", hints[0], ClassLoop)
	}
}

// assertLoadsWithoutLifting loads doc without the extension, strict and not, and checks nothing was lifted.
func assertLoadsWithoutLifting(t *testing.T, name string, doc []byte) {
	t.Helper()

	for _, strict := range []bool{false, true} {
		process, err := Load(t.Context(), doc, loopBase, Strict(strict))
		if err != nil {
			t.Fatalf("%s, strict %v: Load without the extension: %v", name, strict, err)
		}

		if step := loopStepOf(t, process); step.Loop != nil {
			t.Errorf("%s: a loop was lifted without the extension", name)
		}
	}
}

func TestLoopIsLiftedOnlyWhenTheExtensionIsEnabled(t *testing.T) {
	t.Parallel()

	loop, err := LoopExtensionSchema()
	if err != nil {
		t.Fatalf("LoopExtensionSchema: %v", err)
	}

	merged, err := MergeExtensionSchemas([]*salad.LoadedSchema{loop})
	if err != nil {
		t.Fatalf("MergeExtensionSchemas: %v", err)
	}

	doc := &loopDoc{stepReqs: stepLoopReq(lineLoopWhen, lineLoopI1O1)}

	// A host schema that already accepts the class does not opt the load in.
	process, err := Load(t.Context(), doc.render(), loopBase, WithPremergedSchema(merged), Strict(true))
	if err != nil {
		t.Fatalf("Load with a host schema: %v", err)
	}

	step := loopStepOf(t, process)
	if step.Loop != nil || len(step.Requirements) != 1 || step.Requirements[0].Class() != ClassLoop {
		t.Fatalf("Loop = %+v, Requirements = %#v; want the requirement left in place", step.Loop, step.Requirements)
	}

	process, err = Load(t.Context(), doc.render(), loopBase,
		WithPremergedSchema(merged), WithLoopExtension(), Strict(true))
	if err != nil {
		t.Fatalf("Load with a host schema and the extension: %v", err)
	}

	if loopStepOf(t, process).Loop == nil {
		t.Fatal("the extension was enabled but the loop was not lifted")
	}
}

func TestLoopInAnExternalRunIsLifted(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	child := `cwlVersion: v1.2
class: Workflow
$namespaces: {cwltool: "http://commonwl.org/cwltool#"}
inputs: {i1: int}
outputs: {o1: {type: int, outputSource: iter/o1}}
steps:
  iter:
    in: {i1: i1}
    out: [o1]
    requirements:
` + stepLoopReq(lineLoopWhen, lineLoopI1O1) + `    run:
      class: ExpressionTool
      inputs: {i1: int}
      outputs: {o1: int}
      expression: "$({'o1': inputs.i1 + 1})"
`
	parent := `cwlVersion: v1.2
class: Workflow
requirements: {SubworkflowFeatureRequirement: {}}
inputs: {i1: int}
outputs: {o1: {type: int, outputSource: outer/o1}}
steps:
  outer:
    run: child.cwl
    in: {i1: i1}
    out: [o1]
`

	writeFixture(t, filepath.Join(dir, "child.cwl"), child)
	writeFixture(t, filepath.Join(dir, "parent.cwl"), parent)

	process, err := LoadFile(t.Context(), filepath.Join(dir, "parent.cwl"), WithLoopExtension(), Strict(true))
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}

	inner, ok := loopStepOf(t, process).Run.Process.(*Workflow)
	if !ok || len(inner.Steps) != 1 || inner.Steps[0].Loop == nil {
		t.Fatalf("the external run's loop was not lifted: %#v", loopStepOf(t, process).Run.Process)
	}
}

// writeFixture writes a test document.
func writeFixture(t *testing.T, path, content string) {
	t.Helper()

	err := os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
}

func TestCheckStepLoopNamesTheTypedOutputMethods(t *testing.T) {
	t.Parallel()

	step := validLoopStep()
	step.Loop.OutputMethod = "last"

	err := CheckStepLoop(&step)
	if err == nil || !strings.Contains(err.Error(), string(LoopLastIteration)) ||
		!strings.Contains(err.Error(), string(LoopAllIterations)) {
		t.Fatalf("CheckStepLoop = %v, want it to name %s and %s", err, LoopLastIteration, LoopAllIterations)
	}
}

func TestLoadLoopAcceptsANullDefaultEntry(t *testing.T) {
	t.Parallel()

	process, err := loadLoopDoc(t, &loopDoc{stepReqs: stepLoopReq(lineLoopWhen, "loop: {i2: {default: null}}")})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	entries := loopStepOf(t, process).Loop.Inputs
	if len(entries) != 1 || entries[0].Default == nil || !salad.IsNull(entries[0].Default) {
		t.Fatalf("entries = %#v, want one whose default is an explicit null", entries)
	}
}

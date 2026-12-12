package cwlexec

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// The steps of the nested suspend/resume fixtures.
const (
	stepReview = "review"
	stepWork   = "work"
	stepBump   = "bump"
	stepRefine = "refine"
	stepJoin   = "join"
	stepA      = "a"
	stepB      = "b"
	stepC      = "c"

	// inL and inR are the two inputs of a step joining two values.
	inL = "l"
	inR = "r"

	// whenXBelow3 is the condition of the loop over a suspending body.
	whenXBelow3 = "$(inputs.x < 3)"
)

// The listed paths the nested suspend/resume fixtures produce.
const (
	pathTwoLevels   = "nested/inner/inner"
	pathRefine1     = "refine#1/review"
	pathRefine2     = "refine#2/review"
	pathRefine3     = "refine#3/review"
	pathNestedLeft  = "nested/left"
	pathNestedRight = "nested/right"
	pathAReview     = "a/review"
	pathWork1       = "nested[1]/work"

	// valueFlat is what a flat answer to a subworkflow step gives it.
	valueFlat = "flat"
)

// reviewPath is the path of the review of shard of F3.
func reviewPath(shard int) string {
	return fmt.Sprintf("nested[%d]/review", shard)
}

// shardPath is the path of the leaf inner in shard of a scatter of nested over a workflow; iteration, when
// positive, is that of the loop inner of that workflow, which the leaf runs in.
func shardPath(shard, iteration int) string {
	if iteration > 0 {
		return fmt.Sprintf("nested[%d]/inner#%d/inner", shard, iteration)
	}

	return fmt.Sprintf("nested[%d]/inner", shard)
}

// chainBody is a workflow taking x through the named steps in turn, each reading the previous one's a, and
// publishing the last one's a.
func chainBody(steps ...string) *cwlcore.Workflow {
	spec := &wfSpec{inputs: []string{subIn}, steps: make([]stepSpec, 0, len(steps))}
	source := subIn

	for _, name := range steps {
		spec.steps = append(spec.steps, leafSpec(name, source))
		source = name + "/" + portA
	}

	spec.outputs = []outSpec{{name: portA, sources: []string{source}}}

	return buildWorkflow(spec)
}

// joinSpec is a step joining the a of two steps as l and r.
func joinSpec(name, left, right string) stepSpec {
	return stepSpec{
		name: name,
		in: []inSpec{
			{name: inL, sources: []string{left + "/" + portA}},
			{name: inR, sources: []string{right + "/" + portA}},
		},
		out: []string{portA},
	}
}

// subStepSpec is a step running sub over x, read from source.
func subStepSpec(name, source string, sub cwlcore.Process) stepSpec {
	return stepSpec{name: name, run: sub, in: []inSpec{{name: subIn, sources: []string{source}}}, out: []string{portA}}
}

// chainRule is the value most fixture leaves answer a with: x + 1 for bump, l+r for a join, x otherwise.
func chainRule(call *StepCall) any {
	if left, joins := call.Inputs[inL]; joins {
		return fmt.Sprintf("%v+%v", left, call.Inputs[inR])
	}

	if call.StepID == stepBump {
		return intOf(call.Inputs[subIn]) + 1
	}

	return call.Inputs[subIn]
}

// countRule answers a = x + 1.
func countRule(call *StepCall) any {
	return intOf(call.Inputs[subIn]) + 1
}

// nestedFixture is a document of the nested suspend/resume tests: the steps whose invocations suspend, the
// value every leaf answers with (a suspended one carries it as its payload, and is answered with it), and
// the inputs it runs on.
type nestedFixture struct {
	spec   *wfSpec
	inputs map[string]any
	rule   func(*StepCall) any
	// only, when set, narrows the gates to the calls it accepts.
	only  func(*StepCall) bool
	name  string
	gates []string
}

// handler returns a handler recording every call in recorder, suspending the calls of the fixture's gates
// and answering every other call by its rule.
func (f *nestedFixture) handler(recorder *callRecorder) func(context.Context, *StepCall) (Result, error) {
	return recorder.wrap(func(_ context.Context, call *StepCall) (Result, error) {
		value := f.rule(call)
		if !slices.Contains(f.gates, call.StepID) || (f.only != nil && !f.only(call)) {
			return Success(object(portA, value))
		}

		payload, err := json.Marshal(value)
		if err != nil {
			return PermanentFail(err)
		}

		return call.Suspend(leafToken, payload)
	})
}

// runner builds a runner over the fixture under cfg, recording every handler call.
func (f *nestedFixture) runner(t *testing.T, cfg *Config) (*Runner, *callRecorder) {
	t.Helper()

	recorder := &callRecorder{}

	return mustRunner(t, f.spec, testRegistry(f.handler(recorder)), cfg), recorder
}

// runOutcome is what a run of a fixture produced: its final output and every handler call, sorted.
type runOutcome struct {
	final any
	calls []string
}

// unsuspended is the outcome of the fixture run with no gate.
func (f *nestedFixture) unsuspended(t *testing.T) runOutcome {
	t.Helper()

	open := *f
	open.gates = nil

	runner, recorder := open.runner(t, &Config{})
	result := mustRun(t, runner, f.inputs)

	return runOutcome{final: integral(result.Outputs[portFinal]), calls: recorder.sorted()}
}

// oneLevel is F1: nested → inner, inner suspending.
func oneLevel() nestedFixture {
	return nestedFixture{
		name: "F1, one level", spec: outerSpec(subWorkflow(subURI, nil), nil), inputs: object(subIn, valueOne),
		rule: chainRule, gates: []string{subStep},
	}
}

// twoLevels is F2: nested → inner → inner, the innermost suspending.
func twoLevels() nestedFixture {
	return nestedFixture{
		name:   "F2, two levels",
		spec:   outerSpec(subWorkflow(midURI, subWorkflow(innerURI, nil)), nil),
		inputs: object(subIn, valueOne),
		rule:   chainRule,
		gates:  []string{subStep},
	}
}

// scatterReview is F3: nested, scattered over width values, runs review → work; review suspends.
func scatterReview(width int) nestedFixture {
	values := make([]any, 0, width)
	for index := range width {
		values = append(values, fmt.Sprintf("x%d", index))
	}

	return nestedFixture{
		name:   fmt.Sprintf("F3, scatter of %d", width),
		spec:   outerSpec(chainBody(stepReview, stepWork), []string{subIn}),
		inputs: object(subIn, values),
		rule:   chainRule,
		gates:  []string{stepReview},
	}
}

// loopBody is F4: refine loops x ← a while x < 3 over work → review → bump, from x = 0; review suspends.
func loopBody(method cwlcore.LoopOutputMethod) nestedFixture {
	spec := &wfSpec{
		inputs: []string{subIn},
		steps:  []stepSpec{subStepSpec(stepRefine, subIn, chainBody(stepWork, stepReview, stepBump))},
		outputs: []outSpec{
			{name: portFinal, sources: []string{stepRefine + "/" + portA}},
		},
	}
	spec.steps[0].loop = whileLoop(whenXBelow3, method, sourceRule(subIn, portA))

	return nestedFixture{
		name: "F4, loop over a body", spec: spec, inputs: object(subIn, int64(0)), rule: chainRule,
		gates: []string{stepReview},
	}
}

// scatterLoop is F5: nested, scattered over x, runs a workflow whose step inner loops x ← a while x < 4
// over a workflow whose step inner answers x + 1 and suspends.
func scatterLoop() nestedFixture {
	middle := subWorkflow(midURI, subWorkflow(innerURI, nil))
	middle.Steps[0].Loop = whileLoop(whenXBelow4, cwlcore.LoopAllIterations, cwlcore.LoopInput{
		ID:     midURI + "/" + subStep + "/" + subIn,
		Source: []string{midURI + "/" + subStep + "/" + portA},
	})

	return nestedFixture{
		name: "F5, scatter over a loop over a workflow", spec: outerSpec(middle, []string{subIn}),
		inputs: object(subIn, list(int64(1), int64(3))), rule: countRule, gates: []string{subStep},
	}
}

// twoLeaves is F6: nested runs left and right, which both suspend, then joins them.
func twoLeaves() nestedFixture {
	body := buildWorkflow(&wfSpec{
		inputs: []string{subIn},
		steps: []stepSpec{
			leafSpec(stepLeft, subIn),
			leafSpec(stepRight, subIn),
			joinSpec(stepJoin, stepLeft, stepRight),
		},
		outputs: []outSpec{{name: portA, sources: []string{stepJoin + "/" + portA}}},
	})

	return nestedFixture{
		name: "F6, two leaves", spec: outerSpec(body, nil), inputs: object(subIn, valueOne), rule: chainRule,
		gates: []string{stepLeft, stepRight},
	}
}

// mixed is F7: gate (a leaf that suspends), then nested (F1), then tail joining both.
func mixed() nestedFixture {
	spec := &wfSpec{
		inputs: []string{subIn},
		steps: []stepSpec{
			leafSpec(stepGate, subIn),
			subStepSpec(stepNested, subIn, subWorkflow(subURI, nil)),
			joinSpec(stepTail, stepGate, stepNested),
		},
		outputs: []outSpec{{name: portFinal, sources: []string{stepTail + "/" + portA}}},
	}

	return nestedFixture{
		name: "F7, mixed", spec: spec, inputs: object(subIn, valueOne), rule: chainRule,
		gates: []string{stepGate, subStep},
	}
}

// lateMount is F8: a (a workflow reading b), b (a leaf), c (a workflow reading x), in that plan order; the
// leaves of both workflows suspend, and c is mounted before a.
func lateMount() nestedFixture {
	spec := &wfSpec{
		inputs: []string{subIn},
		steps: []stepSpec{
			subStepSpec(stepA, stepB+"/"+portA, subWorkflow(subURI, nil)),
			leafSpec(stepB, subIn),
			subStepSpec(stepC, subIn, subWorkflow(midURI, nil)),
		},
		outputs: []outSpec{{name: portFinal, sources: []string{stepA + "/" + portA, stepC + "/" + portA}}},
	}

	return nestedFixture{
		name: "F8, late mount", spec: spec, inputs: object(subIn, valueOne), rule: chainRule, gates: []string{subStep},
	}
}

// siblings is F9: a (a workflow running body) and b (a leaf), independent; b and the gates of body suspend.
func siblings(body *cwlcore.Workflow, gates ...string) nestedFixture {
	spec := &wfSpec{
		inputs:  []string{subIn},
		steps:   []stepSpec{subStepSpec(stepA, subIn, body), leafSpec(stepB, subIn)},
		outputs: []outSpec{{name: portFinal, sources: []string{stepA + "/" + portA}}},
	}

	return nestedFixture{
		name: "F9, siblings", spec: spec, inputs: object(subIn, valueOne), rule: chainRule,
		gates: append([]string{stepB}, gates...),
	}
}

// listedPaths renders a result's suspensions as their paths, in order.
func listedPaths(result *RunResult) []string {
	paths := make([]string, 0, len(result.Suspensions))
	for index := range result.Suspensions {
		paths = append(paths, result.Suspensions[index].Path().String())
	}

	return paths
}

// cancelledPaths renders a result's cancelled suspensions as their paths, in order.
func cancelledPaths(result *RunResult) []string {
	paths := make([]string, 0, len(result.Cancelled))
	for index := range result.Cancelled {
		paths = append(paths, result.Cancelled[index].Path().String())
	}

	return paths
}

// assertPaths reports a mismatch between two lists of paths; nil and empty are the same.
func assertPaths(t *testing.T, label string, got, want []string) {
	t.Helper()

	if !slices.Equal(got, want) {
		t.Errorf("%s = %q, want %q", label, got, want)
	}
}

// answer resumes a suspension with success and the value it carries as its payload.
func answer(t *testing.T, waiting *Suspension) ResumedStep {
	t.Helper()

	var value any

	err := json.Unmarshal(waiting.Payload, &value)
	if err != nil {
		t.Fatalf("decoding the payload of %s: %v", waiting.Path(), err)
	}

	return waiting.Resumed(StatusSuccess, object(portA, value))
}

// answerAll answers every listed suspension, in order.
func answerAll(t *testing.T, result *RunResult) []ResumedStep {
	t.Helper()

	answers := make([]ResumedStep, 0, len(result.Suspensions))
	for index := range result.Suspensions {
		answers = append(answers, answer(t, &result.Suspensions[index]))
	}

	return answers
}

// mustResume resumes state through JSON with answers, failing the test on an error.
func mustResume(t *testing.T, runner *Runner, state RunState, answers []ResumedStep) RunResult {
	t.Helper()

	result, err := runner.Resume(t.Context(), roundTrip(t, state), answers)
	if err != nil {
		t.Fatalf("Resume(%v): %v", resumedPaths(answers), err)
	}

	return result
}

// resumedPaths renders resumed steps as their paths, in order.
func resumedPaths(answers []ResumedStep) []string {
	paths := make([]string, 0, len(answers))
	for index := range answers {
		paths = append(paths, answers[index].Path().String())
	}

	return paths
}

// driven is a run resumed to its end: the final result, and the paths listed by each suspended result.
type driven struct {
	last   RunResult
	listed [][]string
}

// driveAll resumes a run with an answer for every suspension until it ends.
func driveAll(t *testing.T, runner *Runner, first *RunResult) driven {
	t.Helper()

	result := *first

	var listed [][]string

	for round := 0; result.Status == StatusSuspended; round++ {
		if round > 50 {
			t.Fatalf("still suspended after %d resumes: %v", round, listedPaths(&result))
		}

		listed = append(listed, listedPaths(&result))
		result = mustResume(t, runner, result.State, answerAll(t, &result))
	}

	return driven{last: result, listed: listed}
}

// hasNested reports whether any invocation record of state holds a nested state.
func hasNested(state *RunState) bool {
	for _, recorded := range state.steps {
		for index := range recorded.Jobs {
			if recorded.Jobs[index].Nested != nil {
				return true
			}
		}
	}

	return false
}

// nestedOf returns the nested state recorded on the index-th invocation of step, failing the test if
// there is none.
func nestedOf(t *testing.T, state *RunState, step string, index int) *RunState {
	t.Helper()

	recorded := state.steps[step]
	if recorded == nil || index >= len(recorded.Jobs) || recorded.Jobs[index].Nested == nil {
		t.Fatalf("no nested state on %s[%d]", step, index)
	}

	return recorded.Jobs[index].Nested
}

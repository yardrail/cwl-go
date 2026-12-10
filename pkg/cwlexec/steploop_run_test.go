package cwlexec

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// loopRunCase is one row of [TestLoopRuns].
type loopRunCase struct {
	wantErr     error
	wantOutputs map[string]any
	spec        func() *wfSpec
	handler     loopHandler
	cfg         *Config
	inputs      map[string]any
	check       func(t *testing.T, log *callLog, result *RunResult)
	name        string
	wantStatus  Status
	wantCalls   int
}

func TestLoopRuns(t *testing.T) {
	t.Parallel()

	cases := slices.Concat(
		loopRunCountCases(), loopRunRuleCases(), loopRunLimitCases(), loopRunErrorCases(), loopRunEmptyCases(),
	)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			log := &callLog{}
			handler := tc.handler

			if handler == nil {
				handler = countUp
			}

			inputs := tc.inputs
			if inputs == nil {
				inputs = object(inN, int64(1))
			}

			result, err := runLoopFixture(t, tc.spec(), logged(log, handler), tc.cfg, inputs)
			assertLoopRun(t, &tc, log, &result, err)
		})
	}
}

// assertLoopRun checks one [TestLoopRuns] outcome.
func assertLoopRun(t *testing.T, tc *loopRunCase, log *callLog, result *RunResult, err error) {
	t.Helper()

	if tc.wantErr != nil {
		assertErrorIs(t, "Run", err, tc.wantErr)
	} else if err != nil {
		t.Fatalf("Run: %v", err)
	}

	want := cmpOr(tc.wantStatus, StatusSuccess)
	if result.Status != want {
		t.Fatalf("status = %q, want %q", result.Status, want)
	}

	if tc.wantOutputs != nil {
		assertDeepEqual(t, "outputs", result.Outputs, tc.wantOutputs)
	}

	if got := len(log.of(stepIter)); tc.wantCalls >= 0 && got != tc.wantCalls {
		t.Errorf("iter ran %d times, want %d", got, tc.wantCalls)
	}

	if tc.check != nil {
		tc.check(t, log, result)
	}
}

// cmpOr returns status, or fallback when status is empty.
func cmpOr(status, fallback Status) Status {
	if status == "" {
		return fallback
	}

	return status
}

// countingFrom2 returns the ints 2..to, as the int64 values the counter fixtures produce from n = 1.
func countingFrom2(to int64) []any {
	values := make([]any, 0, to)
	for value := int64(2); value <= to; value++ {
		values = append(values, value)
	}

	return values
}

// loopRunCountCases are the counter loop under both output methods.
func loopRunCountCases() []loopRunCase {
	spec := func(loop *cwlcore.StepLoop) func() *wfSpec {
		return func() *wfSpec { return loopSpec(loop) }
	}

	return []loopRunCase{
		{
			name: "false at start, last", spec: spec(countLoop("$(inputs.n < 1)", cwlcore.LoopLastIteration)),
			wantOutputs: object(portFinal, nil), wantCalls: 0,
			check: func(t *testing.T, _ *callLog, result *RunResult) {
				t.Helper()

				if status := result.State.steps[stepIter].Status; status != StatusSkipped {
					t.Errorf("step status = %q, want %q", status, StatusSkipped)
				}
			},
		},
		{
			name: "false at start, all", spec: spec(countLoop("$(inputs.n < 1)", cwlcore.LoopAllIterations)),
			wantOutputs: object(portFinal, make([]any, 0)), wantCalls: 0,
		},
		{
			name: "counter, last", spec: spec(countLoop(whenBelow10, cwlcore.LoopLastIteration)),
			wantOutputs: object(portFinal, int64(10)), wantCalls: 9,
		},
		{
			name: "counter, all", spec: spec(countLoop(whenBelow10, cwlcore.LoopAllIterations)),
			wantOutputs: object(portFinal, countingFrom2(10)), wantCalls: 9,
		},
		{
			name: "method unset is last", spec: spec(countLoop(whenBelow10, "")),
			wantOutputs: object(portFinal, int64(10)), wantCalls: 9,
		},
		{
			name: "under MaxParallel 1 beside another step", spec: withSibling(countLoop(whenBelow4, "")),
			cfg: &Config{MaxParallel: 1}, handler: siblingOrCountUp,
			wantOutputs: object(portFinal, int64(4), portSeen, valueTwo), wantCalls: 3,
		},
	}
}

// loopRunEmptyCases are loops with no loop entries, which run like a step conditional on loopWhen, as in cwltool.
func loopRunEmptyCases() []loopRunCase {
	spec := func(when string, method cwlcore.LoopOutputMethod) func() *wfSpec {
		return func() *wfSpec { return loopSpec(whileLoop(when, method)) }
	}

	return []loopRunCase{
		{
			name: "empty loop runs once, last", spec: spec(whenBelow10, cwlcore.LoopLastIteration),
			wantOutputs: object(portFinal, int64(2)), wantCalls: 1,
		},
		{
			name: "empty loop runs once, all", spec: spec(whenBelow10, cwlcore.LoopAllIterations),
			wantOutputs: object(portFinal, int64(2)), wantCalls: 1,
		},
		{
			name: "empty loop false at start", spec: spec("$(inputs.n < 1)", cwlcore.LoopAllIterations),
			wantOutputs: object(portFinal, nil), wantCalls: 0,
		},
	}
}

// withSibling adds an independent step, sibling, publishing seen.
func withSibling(loop *cwlcore.StepLoop) func() *wfSpec {
	return func() *wfSpec {
		spec := loopSpec(loop)
		spec.steps = append(spec.steps, stepSpec{name: stepSibling, out: []string{portSeen}})
		spec.outputs = append(spec.outputs, outSpec{name: portSeen, sources: []string{stepSibling + "/" + portSeen}})

		return spec
	}
}

// siblingOrCountUp answers the sibling step with seen = two and every other step with countUp.
func siblingOrCountUp(log *callLog, call *StepCall) (Result, error) {
	if call.StepID == stepSibling {
		return Success(object(portSeen, valueTwo))
	}

	return countUp(log, call)
}

// loopRunRuleCases exercise the loop rules end to end.
func loopRunRuleCases() []loopRunCase {
	cases := []loopRunCase{
		{
			name: "valueFrom reads previous inputs",
			spec: func() *wfSpec {
				return loopSpec(whileLoop(whenBelow10, "", valueFromRule(inN, "$(inputs.n + 1)")))
			},
			handler: func(_ *callLog, call *StepCall) (Result, error) {
				return Success(object(portA, intOf(call.Inputs[inN])+intOf(call.Inputs[inK])))
			},
			inputs:      object(inN, int64(1), inK, int64(1)),
			wantOutputs: object(portFinal, int64(10)), wantCalls: 9,
		},
		{
			name: "valueFrom with self",
			spec: func() *wfSpec {
				return loopSpec(whileLoop(whenBelow20, "", valueFromRule(inN, "$(self * 2)", portA)))
			},
			wantOutputs: object(portFinal, int64(11)), wantCalls: 3,
			check: func(t *testing.T, log *callLog, _ *RunResult) {
				t.Helper()
				assertDeepEqual(t, "n per iteration", inputsSeen(log, inN), list(int64(1), int64(4), int64(10)))
			},
		},
		parameterReferenceCase(),
		unlistedInputCase(),
		loopOnlyVariableCase(),
		pickValueSourceCase(),
		linkMergeSourceCase(),
		loopDefaultCase(),
		downstreamCase(),
	}

	return cases
}

// inputsSeen lists the value of one input across the recorded calls to iter.
func inputsSeen(log *callLog, name string) []any {
	calls := log.of(stepIter)
	seen := make([]any, 0, len(calls))

	for _, call := range calls {
		seen = append(seen, call.Inputs[name])
	}

	return seen
}

// parameterReferenceCase loops on a boolean the step itself produces.
func parameterReferenceCase() loopRunCase {
	const goOn = "go"

	return loopRunCase{
		name: "parameter-reference condition",
		spec: func() *wfSpec {
			spec := loopSpec(whileLoop("$(inputs.go)", "", sourceRule(goOn, portA)))
			spec.inputs = append(spec.inputs, goOn)
			spec.steps[0].in = append(spec.steps[0].in, inSpec{name: goOn, sources: []string{goOn}})

			return spec
		},
		handler: func(log *callLog, _ *StepCall) (Result, error) {
			return Success(object(portA, len(log.of(stepIter)) < 3))
		},
		inputs:      object(inN, int64(1), goOn, true),
		wantOutputs: object(portFinal, false), wantCalls: 3,
	}
}

// unlistedInputCase keeps an input with no loop entry at the value its step-level valueFrom gave it once.
func unlistedInputCase() loopRunCase {
	return loopRunCase{
		name: "unlisted input keeps its initial value",
		spec: func() *wfSpec {
			spec := loopSpec(countLoop(whenBelow4, cwlcore.LoopAllIterations))
			spec.steps[0].in[1].valueFrom = "$(inputs.n * 10)"
			spec.steps[0].out = []string{portA, portB}
			spec.outputs = append(spec.outputs, outSpec{name: portB, sources: []string{stepIter + "/" + portB}})

			return spec
		},
		handler: func(_ *callLog, call *StepCall) (Result, error) {
			return Success(object(portA, intOf(call.Inputs[inN])+1, portB, call.Inputs[inK]))
		},
		wantOutputs: object(portFinal, countingFrom2(4), portB, list(int64(10), int64(10), int64(10))),
		wantCalls:   3,
	}
}

// loopOnlyVariableCase iterates on a step input the run process does not declare.
func loopOnlyVariableCase() loopRunCase {
	const counter = "counter"

	return loopRunCase{
		name: "loop-only variable",
		spec: func() *wfSpec {
			spec := loopSpec(whileLoop("$(inputs.counter < 3)", cwlcore.LoopAllIterations,
				valueFromRule(counter, "$(inputs.counter + 1)")))
			spec.steps[0].in = append(spec.steps[0].in, inSpec{name: counter, def: 0})
			spec.steps[0].run = newOperation(wfID(stepIter)+"/run", []string{inN, inK}, []string{portA}, nil)

			return spec
		},
		handler: func(_ *callLog, call *StepCall) (Result, error) {
			if _, leaked := call.Inputs[counter]; leaked {
				return PermanentFail(fmt.Errorf("%w: the handler saw %q", errIteration, counter))
			}

			return Success(object(portA, "x"))
		},
		wantOutputs: object(portFinal, list("x", "x", "x")), wantCalls: 3,
	}
}

// smallBigSpec is the loop fixture with out ports small and big, both published, merged flattened.
func smallBigSpec(loop *cwlcore.StepLoop) *wfSpec {
	spec := loopSpec(loop)
	spec.steps[0].out = []string{portSmall, portBig}
	spec.outputs = []outSpec{{
		name:      portFinal,
		sources:   []string{stepIter + "/" + portSmall, stepIter + "/" + portBig},
		linkMerge: cwlcore.LinkMergeFlattened,
		pickValue: cwlcore.PickAllNonNull,
	}}

	return spec
}

// pickValueSourceCase picks the one non-null of two loop sources.
func pickValueSourceCase() loopRunCase {
	return loopRunCase{
		name: "pickValue in a loop source",
		spec: func() *wfSpec {
			return smallBigSpec(whileLoop(whenBelow20, cwlcore.LoopAllIterations,
				pickRule(inN, "", cwlcore.PickTheOnlyNonNull, portSmall, portBig)))
		},
		handler: smallOrBig,
		wantOutputs: object(portFinal, list(int64(2), int64(3), int64(4), int64(5),
			int64(8), int64(11), int64(14), int64(17), int64(20))),
		wantCalls: 9,
	}
}

// linkMergeSourceCase flattens two loop sources into an array input.
func linkMergeSourceCase() loopRunCase {
	const xs = "xs"

	return loopRunCase{
		name: "linkMerge in a loop source",
		spec: func() *wfSpec {
			spec := loopSpec(whileLoop("$(inputs.xs.length < 3)", "",
				pickRule(xs, cwlcore.LinkMergeFlattened, "", portB, portA)))
			spec.inputs = append(spec.inputs, xs)
			spec.steps[0].in = append(spec.steps[0].in, inSpec{name: xs, sources: []string{xs}})
			spec.steps[0].out = []string{portA, portB}

			return spec
		},
		handler: func(_ *callLog, call *StepCall) (Result, error) {
			seen, ok := call.Inputs[xs].([]any)
			if !ok {
				return PermanentFail(fmt.Errorf("%w: xs is %T", errIteration, call.Inputs[xs]))
			}

			return Success(object(portB, seen, portA, list(int64(len(seen)))))
		},
		inputs:    object(inN, int64(1), xs, list(int64(0))),
		wantCalls: 2,
		check: func(t *testing.T, log *callLog, _ *RunResult) {
			t.Helper()
			assertDeepEqual(t, "xs per iteration", inputsSeen(log, xs), list(list(int64(0)), list(int64(0), int64(1))))
		},
	}
}

// loopDefaultCase replaces a null loop source with the entry's default.
func loopDefaultCase() loopRunCase {
	return loopRunCase{
		name: "loop default",
		spec: func() *wfSpec {
			spec := smallBigSpec(whileLoop(whenBelow20, cwlcore.LoopAllIterations, defaultRule(inN, 5, portBig)))
			spec.outputs = []outSpec{{name: portFinal, sources: []string{stepIter + "/" + portBig}}}

			return spec
		},
		handler:     smallOrBig,
		wantOutputs: object(portFinal, list(nil, int64(8), int64(11), int64(14), int64(17), int64(20))),
		wantCalls:   6,
	}
}

// downstreamCase checks that a step reading an all loop's port receives the whole array.
func downstreamCase() loopRunCase {
	return loopRunCase{
		name: "downstream sees the array",
		spec: func() *wfSpec {
			spec := loopSpec(countLoop(whenBelow4, cwlcore.LoopAllIterations))
			spec.steps = append(spec.steps, stepSpec{
				name: stepAfter, in: []inSpec{{name: portA, sources: []string{portIter}}}, out: []string{portSeen},
			})
			spec.outputs = []outSpec{{name: portSeen, sources: []string{stepAfter + "/" + portSeen}}}

			return spec
		},
		handler: func(log *callLog, call *StepCall) (Result, error) {
			if call.StepID == stepAfter {
				return Success(object(portSeen, call.Inputs[portA]))
			}

			return countUp(log, call)
		},
		wantOutputs: object(portSeen, countingFrom2(4)), wantCalls: 3,
	}
}

// loopRunLimitCases exercise the iteration cap.
func loopRunLimitCases() []loopRunCase {
	spec := func(when string) func() *wfSpec {
		return func() *wfSpec { return loopSpec(countLoop(when, "")) }
	}

	return []loopRunCase{
		{
			name: "cap reached", spec: spec(whenAlways), cfg: &Config{MaxLoopIterations: 3},
			wantStatus: StatusPermanentFail, wantErr: ErrLoopLimit, wantCalls: 3,
		},
		{
			name: "cap exactly met", spec: spec(whenBelow4), cfg: &Config{MaxLoopIterations: 3},
			wantOutputs: object(portFinal, int64(4)), wantCalls: 3,
		},
		{
			name: "default cap", spec: spec(whenAlways),
			wantStatus: StatusPermanentFail, wantErr: ErrLoopLimit, wantCalls: DefaultMaxLoopIterations,
		},
		{
			name: "no cap", spec: spec("$(inputs.n < 1500)"), cfg: &Config{MaxLoopIterations: -1},
			wantOutputs: object(portFinal, int64(1500)), wantCalls: 1499,
		},
	}
}

// loopRunErrorCases exercise failures of the condition, the rules and the iteration.
func loopRunErrorCases() []loopRunCase {
	spec := func(loop *cwlcore.StepLoop) func() *wfSpec {
		return func() *wfSpec { return loopSpec(loop) }
	}

	return []loopRunCase{
		{
			name: "condition not boolean at start", spec: spec(countLoop("$(inputs.n)", "")),
			wantStatus: StatusPermanentFail, wantErr: ErrWhenNotBoolean, wantCalls: 0,
		},
		{
			name: "condition not boolean later", spec: spec(countLoop(`$(inputs.n == 1 ? true : "no")`, "")),
			wantStatus: StatusPermanentFail, wantErr: ErrWhenNotBoolean, wantCalls: 1,
		},
		{
			name: "condition throws", spec: spec(countLoop(`${ throw new Error("boom"); }`, "")),
			wantStatus: StatusPermanentFail, wantErr: cwlcore.ErrExpressionEval, wantCalls: 0,
		},
		{
			name: "iteration fails", spec: spec(countLoop(whenBelow10, "")),
			handler: func(log *callLog, call *StepCall) (Result, error) {
				if intOf(call.Inputs[inN]) == 3 {
					return PermanentFail(errIteration)
				}

				return countUp(log, call)
			},
			wantStatus: StatusPermanentFail, wantErr: errIteration, wantCalls: 3,
		},
		{
			name:       "loop valueFrom fails",
			spec:       spec(whileLoop(whenBelow10, "", valueFromRule(inN, "$(inputs.missing.x)"))),
			wantStatus: StatusPermanentFail,
			wantErr:    ErrValueFrom,
			wantCalls:  1,
		},
	}
}

func TestLoopIterationIdentity(t *testing.T) {
	t.Parallel()

	spec := loopSpec(countLoop(whenBelow4, ""))
	spec.steps = append(spec.steps, stepSpec{name: stepSibling, out: []string{portSeen}})

	log := &callLog{}
	outDir := t.TempDir()

	_, err := runLoopFixture(t, spec, logged(log, siblingOrCountUp), &Config{OutDir: outDir}, object(inN, int64(1)))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	assertDeepEqual(t, "iterations", log.iterations(), []int{1, 2, 3})

	dirs := make(map[string]bool, 3)

	for _, call := range log.of(stepIter) {
		if len(call.ScatterIndex) != 0 {
			t.Errorf("iteration %d has ScatterIndex %v, want none", call.Iteration, call.ScatterIndex)
		}

		if !strings.Contains(filepath.Base(call.OutDir), stepIter) {
			t.Errorf("iteration %d OutDir %q does not name the step", call.Iteration, call.OutDir)
		}

		dirs[call.OutDir] = true
	}

	if len(dirs) != 3 {
		t.Errorf("the three iterations share output directories: %v", dirs)
	}

	sibling := log.of(stepSibling)
	if len(sibling) != 1 || sibling[0].Iteration != 0 || sibling[0].OutDir != filepath.Join(outDir, stepSibling) {
		t.Errorf("sibling call = %+v, want Iteration 0 in its usual directory", sibling)
	}
}

func TestLoopUnderExecuteFunc(t *testing.T) {
	t.Parallel()

	log := &callLog{}
	rounds := 0
	ids := make(map[int]bool)

	executor := func(loop *DispatchLoop) error {
		for {
			pending := loop.Pending()
			if len(pending) == 0 && loop.InFlight() == 0 {
				return nil
			}

			rounds++

			for _, invocation := range pending {
				ids[invocation.ID()] = true

				result, err := invocation.Run(t.Context())
				loop.Complete(invocation.ID(), result, err)
			}
		}
	}

	result, err := runLoopFixture(t, loopSpec(countLoop(whenBelow4, cwlcore.LoopAllIterations)),
		logged(log, countUp), &Config{ExecuteFunc: executor}, object(inN, int64(1)))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	assertDeepEqual(t, "outputs", result.Outputs, object(portFinal, countingFrom2(4)))
	assertInt(t, "dispatch rounds", rounds, 3)
	assertInt(t, "distinct invocation ids", len(ids), 3)
	assertDeepEqual(t, "iterations", log.iterations(), []int{1, 2, 3})
}

func TestPlanRejectsAnInvalidLoop(t *testing.T) {
	t.Parallel()

	cases := []struct {
		wantErr error
		mutate  func(*wfSpec)
		name    string
	}{
		{
			name:    "loop with when",
			mutate:  func(s *wfSpec) { s.steps[0].when = whenAlways },
			wantErr: cwlcore.ErrInvalidLoop,
		},
		{
			name:    "loop with scatter",
			mutate:  func(s *wfSpec) { s.steps[0].scatter = []string{inN} },
			wantErr: cwlcore.ErrInvalidLoop,
		},
		{
			name:    "unknown loop input",
			mutate:  func(s *wfSpec) { s.steps[0].loop.Inputs[0].ID = "nope" },
			wantErr: cwlcore.ErrInvalidLoop,
		},
		{
			name:    "unknown loop source",
			mutate:  func(s *wfSpec) { s.steps[0].loop.Inputs[0].Source = []string{"nope"} },
			wantErr: cwlcore.ErrInvalidLoop,
		},
		{
			name: "empty rule", mutate: func(s *wfSpec) { s.steps[0].loop.Inputs[0].Source = nil },
			wantErr: cwlcore.ErrInvalidLoop,
		},
		{
			name:    "empty condition",
			mutate:  func(s *wfSpec) { s.steps[0].loop.When = "" },
			wantErr: cwlcore.ErrInvalidLoop,
		},
		{
			name:    "bad output method",
			mutate:  func(s *wfSpec) { s.steps[0].loop.OutputMethod = bogusOutputMethod },
			wantErr: cwlcore.ErrInvalidLoop,
		},
		{
			name: "several sources, no feature",
			mutate: func(s *wfSpec) {
				s.noFeatures = true
				s.steps[0].reqs = []cwlcore.ProcessRequirement{&cwlcore.InlineJavascriptRequirement{}}
				s.steps[0].out = []string{portA, portB}
				s.steps[0].loop.Inputs[0].Source = []string{portA, portB}
			},
			wantErr: ErrRequirementNotInScope,
		},
		{
			name: "valueFrom, no feature",
			mutate: func(s *wfSpec) {
				s.noFeatures = true
				s.steps[0].reqs = []cwlcore.ProcessRequirement{&cwlcore.InlineJavascriptRequirement{}}
				s.steps[0].loop.Inputs[0].ValueFrom = "$(self)"
			},
			wantErr: ErrRequirementNotInScope,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			spec := loopSpec(countLoop(whenBelow4, ""))
			tc.mutate(spec)

			_, err := NewRunner(t.Context(), buildWorkflow(spec), NewRegistry(), nil)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("NewRunner = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestPlanRefusesARawLoopRequirement(t *testing.T) {
	t.Parallel()

	// A typed model built without the decoder may leave the requirement in place; the fail-closed
	// unknown-requirement gate refuses it rather than running the step once.
	workflow := buildWorkflow(loopSpec(nil))
	workflow.Requirements = append(workflow.Requirements, &cwlcore.RawRequirement{ClassIRI: cwlcore.ClassLoop})

	_, err := NewRunner(t.Context(), workflow, NewRegistry(), nil)
	if err == nil {
		t.Fatal("NewRunner accepted a raw cwltool:Loop requirement")
	}

	assertNames(t, err, cwlcore.ClassLoop)
}

func TestPlanAcceptsALoop(t *testing.T) {
	t.Parallel()

	spec := loopSpec(whileLoop(whenBelow4, cwlcore.LoopAllIterations, sourceRule(inN, portA), defaultRule(inK, 3)))

	step := mustRunner(t, spec, NewRegistry(), nil).plan.byID[stepIter]
	if step.loop == nil {
		t.Fatal("the planned step carries no loop")
	}

	names := make([]string, 0, len(step.loop.rules))
	sources := make([][]string, 0, len(step.loop.rules))

	for index := range step.loop.rules {
		names = append(names, step.loop.rules[index].name)
		sources = append(sources, shortNames(step.loop.rules[index].wiring.Sources))
	}

	assertDeepEqual(t, "rule names", names, []string{inN, inK})
	assertDeepEqual(t, "rule sources", sources, [][]string{{portA}, {}})
	assertDeepEqual(t, "method", step.loop.method, cwlcore.LoopAllIterations)

	// A loop source is the step's own output, so it adds no dependency edge.
	if len(step.deps) != 0 {
		t.Errorf("deps = %v, want none", step.deps)
	}
}

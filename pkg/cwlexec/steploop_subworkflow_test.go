package cwlexec

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// The nested-loop fixtures loop the outer step "nested" over subWorkflow(subURI, nil): x <- a while x < 4.
const whenXBelow4 = "$(inputs.x < 4)"

// nestedLoopSpec is the outer fixture with a loop on its subworkflow step.
func nestedLoopSpec(method cwlcore.LoopOutputMethod) *wfSpec {
	spec := outerSpec(subWorkflow(subURI, nil), nil)
	spec.steps[0].loop = whileLoop(whenXBelow4, method, sourceRule(subIn, portA))

	return spec
}

// leafCountUp answers the nested leaf with a = x + 1.
func leafCountUp(_ *callLog, call *StepCall) (Result, error) {
	return Success(object(portA, intOf(call.Inputs[subIn])+1))
}

func TestLoopOverInlineSubworkflow(t *testing.T) {
	t.Parallel()

	cases := []struct {
		wantFinal any
		name      string
		method    cwlcore.LoopOutputMethod
	}{
		{name: "last", method: cwlcore.LoopLastIteration, wantFinal: int64(4)},
		{name: "all", method: cwlcore.LoopAllIterations, wantFinal: countingFrom2(4)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			log := &callLog{}
			cfg := &Config{OutDir: t.TempDir()}

			result, err := runLoopFixture(t, nestedLoopSpec(tc.method), logged(log, leafCountUp), cfg,
				object(subIn, int64(1)))
			if err != nil {
				t.Fatalf("Run: %v", err)
			}

			assertDeepEqual(t, "final", result.Outputs[portFinal], tc.wantFinal)
			assertNestedLeafCalls(t, log)
		})
	}
}

// assertNestedLeafCalls checks the leaf ran once per outer iteration, as a step that is not a loop, each
// time in a directory of its own.
func assertNestedLeafCalls(t *testing.T, log *callLog) {
	t.Helper()

	leaves := log.of(subStep)
	assertInt(t, "leaf calls", len(leaves), 3)

	dirs := make(map[string]bool, len(leaves))

	for _, leaf := range leaves {
		if leaf.Iteration != 0 {
			t.Errorf("leaf call has Iteration %d: the loop propagated into the subworkflow", leaf.Iteration)
		}

		dirs[leaf.OutDir] = true
	}

	assertInt(t, "distinct leaf output directories", len(dirs), 3)
}

// endlessLoopWorkflow is subWorkflow(base, nil) with its step looping while true: x <- a.
func endlessLoopWorkflow(base string) *cwlcore.Workflow {
	sub := subWorkflow(base, nil)
	sub.Steps[0].Loop = whileLoop(whenAlways, "", cwlcore.LoopInput{
		ID:     base + "/" + subStep + "/" + subIn,
		Source: []string{base + "/" + subStep + "/" + portA},
	})

	return sub
}

// TestNestedLoopLimitIsInherited pins where a nested run's MaxLoopIterations comes from: the runner that
// started it, at any depth, unless the context overrides the nested config with WithSubworkflows.
func TestNestedLoopLimitIsInherited(t *testing.T) {
	t.Parallel()

	cases := []struct {
		carried   func(*Registry) context.Context
		sub       *cwlcore.Workflow
		name      string
		wantCalls int
	}{
		{name: "plain context", sub: endlessLoopWorkflow(subURI), wantCalls: 3},
		{
			name: "registry-only override", sub: endlessLoopWorkflow(subURI), wantCalls: 3,
			carried: func(registry *Registry) context.Context { return WithSubworkflows(t.Context(), registry, nil) },
		},
		{
			name: "config override", sub: endlessLoopWorkflow(subURI), wantCalls: 5,
			carried: func(registry *Registry) context.Context {
				return WithSubworkflows(t.Context(), registry, &Config{MaxLoopIterations: 5})
			},
		},
		{
			name:      "config override without a cap",
			sub:       endlessLoopWorkflow(subURI),
			wantCalls: DefaultMaxLoopIterations,
			carried:   func(*Registry) context.Context { return WithSubworkflows(t.Context(), nil, &Config{}) },
		},
		{name: "two levels down", sub: subWorkflow(midURI, endlessLoopWorkflow(innerURI)), wantCalls: 3},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			log := &callLog{}
			registry := logged(log, leafCountUp)
			outer := mustRunner(t, outerSpec(tc.sub, nil), registry, &Config{MaxLoopIterations: 3})

			ctx := t.Context()
			if tc.carried != nil {
				ctx = tc.carried(registry)
			}

			_, err := outer.Run(ctx, object(subIn, int64(1)))
			assertErrorIs(t, "Run", err, ErrLoopLimit)
			assertInt(t, "leaf calls", len(log.of(subStep)), tc.wantCalls)
		})
	}
}

// suspendingLoopCase is a row of TestLoopOverASuspendingBody.
type suspendingLoopCase struct {
	wantFinal  any
	name       string
	method     cwlcore.LoopOutputMethod
	suspendIn  []int // the iterations whose review suspends
	wantListed [][]string
}

// TestLoopOverASuspendingBody pins a loop whose body is a workflow that suspends: each iteration is a nested
// run of its own, listed as refine#k/review while it waits, and the loop continues after each answer, with
// the outputs of a run in which nothing suspended. Every leaf runs once per iteration, in a directory of its
// own, and no nested state is left behind.
func TestLoopOverASuspendingBody(t *testing.T) {
	t.Parallel()

	every := [][]string{{pathRefine1}, {pathRefine2}, {pathRefine3}}
	cases := []suspendingLoopCase{
		{
			name: "every iteration, last", method: cwlcore.LoopLastIteration, suspendIn: []int{1, 2, 3},
			wantListed: every, wantFinal: int64(3),
		},
		{
			name: "every iteration, all", method: cwlcore.LoopAllIterations, suspendIn: []int{1, 2, 3},
			wantListed: every, wantFinal: list(int64(1), int64(2), int64(3)),
		},
		{
			name: "second only", method: cwlcore.LoopAllIterations, suspendIn: []int{2},
			wantListed: [][]string{{pathRefine2}}, wantFinal: list(int64(1), int64(2), int64(3)),
		},
		{
			name: "last only", method: cwlcore.LoopLastIteration, suspendIn: []int{3},
			wantListed: [][]string{{pathRefine3}}, wantFinal: int64(3),
		},
	}

	for _, tc := range cases {
		for _, shape := range defaultAndSerial() {
			t.Run(tc.name+", "+shape.name, func(t *testing.T) {
				t.Parallel()

				checkSuspendingLoop(t, &tc, shape)
			})
		}
	}
}

// checkSuspendingLoop runs one row of TestLoopOverASuspendingBody under shape.
func checkSuspendingLoop(t *testing.T, tc *suspendingLoopCase, shape executorShape) {
	t.Helper()

	fixture := loopBody(tc.method)
	fixture.only = func(call *StepCall) bool { return slices.Contains(tc.suspendIn, call.Parent[0].Iteration) }
	want := fixture.unsuspended(t)

	dirs := &sync.Map{}
	rule := fixture.rule
	fixture.rule = func(call *StepCall) any {
		dirs.Store(call.OutDir, call.Path().String())

		return rule(call)
	}

	runner, recorder, suspended := suspendedAt(t, &fixture, shapeConfig(shape, &Config{OutDir: t.TempDir()}))
	run := driveAll(t, runner, &suspended)

	assertDeepEqual(t, "listed", run.listed, tc.wantListed)
	assertDeepEqual(t, "final", integral(run.last.Outputs[portFinal]), tc.wantFinal)
	assertDeepEqual(t, "final, unsuspended", want.final, tc.wantFinal)
	assertDeepEqual(t, "calls", recorder.sorted(), want.calls)
	assertInt(t, "distinct leaf directories", syncMapLen(dirs), len(want.calls))

	if hasNested(&run.last.State) {
		t.Errorf("nested state left behind: %s", stateJSON(t, run.last.State))
	}
}

// syncMapLen counts the entries of m.
func syncMapLen(m *sync.Map) int {
	count := 0

	m.Range(func(_, _ any) bool {
		count++

		return true
	})

	return count
}

// TestLoopInsideAScatteredNestedRun pins F5 answered last-listed-first: each shard's loop goes on by itself,
// and the shard still waiting keeps its address.
func TestLoopInsideAScatteredNestedRun(t *testing.T) {
	t.Parallel()

	for _, shape := range defaultAndSerial() {
		t.Run(shape.name, func(t *testing.T) {
			t.Parallel()

			fixture := scatterLoop()
			runner, _, result := suspendedAt(t, &fixture, shapeConfig(shape, &Config{}))

			var listed [][]string

			for result.Status == StatusSuspended {
				listed = append(listed, listedPaths(&result))
				result = mustResume(
					t,
					runner,
					result.State,
					[]ResumedStep{answer(t, &result.Suspensions[len(result.Suspensions)-1])},
				)
			}

			assertDeepEqual(t, "listed", listed, [][]string{
				{shardPath(0, 1), shardPath(1, 1)},
				{shardPath(0, 1)},
				{shardPath(0, 2)},
				{shardPath(0, 3)},
			})
			assertDeepEqual(t, "final", integral(result.Outputs[portFinal]),
				list(list(int64(2), int64(3), int64(4)), list(int64(4))))
		})
	}
}

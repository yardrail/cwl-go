package cwlexec

import (
	"context"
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

func TestLoopOverSubworkflowSuspendsPerIteration(t *testing.T) {
	t.Parallel()

	log := &callLog{}
	registry := logged(log, func(log *callLog, call *StepCall) (Result, error) {
		if intOf(call.Inputs[subIn]) == 2 {
			return call.Suspend(leafToken, []byte(leafPayload))
		}

		return leafCountUp(log, call)
	})

	outer := mustRunner(t, nestedLoopSpec(cwlcore.LoopAllIterations), registry, nil)
	suspended := runNested(t, outer, registry, object(subIn, int64(1)))

	if suspended.Status != StatusSuspended || len(suspended.Suspensions) != 1 {
		t.Fatalf("result = %+v, want one suspension", suspended)
	}

	waiting := suspended.Suspensions[0]
	if waiting.StepID != stepNested || waiting.Iteration != 2 || waiting.Token != SubworkflowTag {
		t.Fatalf("suspension = %+v, want iteration 2 of %q as a subworkflow suspension", waiting, stepNested)
	}

	outputs := resumeNestedLeaf(t, registry, waiting.Payload)

	// The nested outputs are injected into the outer run as iteration 2's outcome.
	result, err := outer.Resume(nestedCtx(t, registry), roundTrip(t, suspended.State), []ResumedStep{{
		StepID: stepNested, Iteration: 2, Status: StatusSuccess, Outputs: outputs,
	}})
	if err != nil {
		t.Fatalf("Resume of the outer run: %v", err)
	}

	assertDeepEqual(t, "final", integral(result.Outputs[portFinal]), countingFrom2(4))

	// Iteration 3 was a fresh nested run: the leaf ran for x = 1, 2 (suspending) and 3.
	assertDeepEqual(t, "leaf inputs", integral(leafInputs(log)), list(int64(1), int64(2), int64(3)))
}

// resumeNestedLeaf resumes the nested run a SubworkflowTag payload records, answering its leaf with a = 3,
// the way a host does by hand, and returns the nested run's outputs.
func resumeNestedLeaf(t *testing.T, registry *Registry, payload []byte) map[string]any {
	t.Helper()

	nested, err := DecodeSubworkflowSuspension(payload)
	if err != nil {
		t.Fatalf("DecodeSubworkflowSuspension: %v", err)
	}

	if len(nested.Suspensions) != 1 || nested.Suspensions[0].StepID != subStep || nested.Suspensions[0].Iteration != 0 {
		t.Fatalf("nested suspensions = %+v, want the leaf, which is not a loop", nested.Suspensions)
	}

	inner, err := NewRunner(t.Context(), subWorkflow(subURI, nil), registry, nil)
	if err != nil {
		t.Fatalf("NewRunner over the subworkflow: %v", err)
	}

	resumed, err := inner.Resume(context.WithoutCancel(nestedCtx(t, registry)), nested.State, []ResumedStep{{
		StepID: subStep, Status: StatusSuccess, Outputs: object(portA, int64(3)),
	}})
	if err != nil || resumed.Status != StatusSuccess {
		t.Fatalf("Resume of the nested run = %+v, %v", resumed, err)
	}

	return resumed.Outputs
}

// leafInputs lists the x every leaf call saw, in order.
func leafInputs(log *callLog) []any {
	leaves := log.of(subStep)
	seen := make([]any, 0, len(leaves))

	for _, leaf := range leaves {
		seen = append(seen, leaf.Inputs[subIn])
	}

	return seen
}

// TestNestedLoopLimitComesFromTheContext pins where a nested run's Config, MaxLoopIterations included,
// comes from: the config the run's context carries (see WithSubworkflows), not the outer runner's own.
func TestNestedLoopLimitComesFromTheContext(t *testing.T) {
	t.Parallel()

	sub := subWorkflow(subURI, nil)
	sub.Steps[0].Loop = whileLoop(whenAlways, "", cwlcore.LoopInput{
		ID:     subURI + "/" + subStep + "/" + subIn,
		Source: []string{subURI + "/" + subStep + "/" + portA},
	})

	cases := []struct {
		carried   *Config
		name      string
		wantCalls int
	}{
		{name: "context carries no config", carried: nil, wantCalls: DefaultMaxLoopIterations},
		{name: "context carries the runner's config", carried: &Config{MaxLoopIterations: 3}, wantCalls: 3},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			log := &callLog{}
			registry := logged(log, leafCountUp)
			outer := mustRunner(t, outerSpec(sub, nil), registry, &Config{MaxLoopIterations: 3})

			_, err := outer.Run(WithSubworkflows(t.Context(), registry, tc.carried), object(subIn, int64(1)))
			assertErrorIs(t, "Run", err, ErrLoopLimit)
			assertInt(t, "leaf calls", len(log.of(subStep)), tc.wantCalls)
		})
	}
}

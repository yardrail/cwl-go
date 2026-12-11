package cwlexec

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// TestOnErrorStopTakesEffectWithinAPass pins that a step failing without an invocation (here a nested run
// that cannot be built) stops the run at once under OnErrorStop: no later step of the same Pending is handed
// out, capped or not, under either executor.
func TestOnErrorStopTakesEffectWithinAPass(t *testing.T) {
	t.Parallel()

	spec := &wfSpec{
		inputs: []string{subIn},
		steps: []stepSpec{
			{
				name: stepNested,
				run:  requiringWorkflow(),
				in:   []inSpec{{name: subIn, sources: []string{subIn}}},
				out:  []string{portA},
			},
			leafSpec("queued", subIn),
		},
		outputs: []outSpec{{name: portFinal, sources: []string{"queued/" + portA}}},
	}

	for _, limit := range []int{0, 1} {
		for _, shape := range defaultAndSerial() {
			t.Run(fmt.Sprintf("%s, MaxParallel %d", shape.name, limit), func(t *testing.T) {
				t.Parallel()

				recorder := &callRecorder{}
				cfg := shapeConfig(shape, &Config{MaxParallel: limit})

				_, err := mustRunner(t, spec, testRegistry(recorder.wrap(echoLeafCall)), cfg).Run(t.Context(),
					object(subIn, valueOne))
				if err == nil {
					t.Fatal("Run succeeded, want the nested run's build failure")
				}

				assertDeepEqual(t, "handler calls", recorder.inOrder(), []string(nil))
			})
		}
	}
}

// TestStoppedParentLetsMountedRunsFinish pins the rule for nested runs when a run stops under OnErrorStop:
// a nested run that has handed out an invocation (itself, or a run nested in it) keeps going until it is
// done, starting the steps it still has, as it did when it was a blocking step; a nested run that has
// handed out nothing yet is never started (see TestStoppedParentDoesNotStartAQueuedNestedRun), and nothing
// new is started at the stopped level. A nested run between the two, with a run beneath it dropped this
// way, hands out nothing more and is dropped too, never recorded (see TestCutShortNestedRunsAreNotRecorded).
func TestStoppedParentLetsMountedRunsFinish(t *testing.T) {
	t.Parallel()

	chain := buildWorkflow(&wfSpec{
		inputs:  []string{subIn},
		steps:   []stepSpec{leafSpec("p", subIn), leafSpec("q", "p/"+portA)},
		outputs: []outSpec{{name: portA, sources: []string{"q/" + portA}}},
	})
	spec := &wfSpec{
		inputs: []string{subIn},
		steps: []stepSpec{
			leafSpec(stepBad, subIn),
			{name: stepNested, run: chain, in: []inSpec{{name: subIn, sources: []string{subIn}}}, out: []string{portA}},
			leafSpec("after", stepNested+"/"+portA),
		},
		outputs: []outSpec{{name: portFinal, sources: []string{"after/" + portA}}},
	}

	recorder := &callRecorder{}
	registry := testRegistry(recorder.wrap(func(ctx context.Context, call *StepCall) (Result, error) {
		if call.StepID == stepBad {
			return PermanentFail(errLeafRefused)
		}

		return echoLeafCall(ctx, call)
	}))

	_, err := mustRunner(
		t,
		spec,
		registry,
		&Config{ExecuteFunc: serialExecutor()},
	).Run(t.Context(), object(subIn, valueOne))
	assertErrorIs(t, "Run", err, errLeafRefused)
	assertDeepEqual(t, "handler calls", recorder.inOrder(), []string{stepBad, "nested/p", "nested/q"})
}

// refuseBad fails the step named bad and echoes every other.
func refuseBad(ctx context.Context, call *StepCall) (Result, error) {
	if call.StepID == stepBad {
		return PermanentFail(errLeafRefused)
	}

	return echoLeafCall(ctx, call)
}

// TestStoppedParentDoesNotStartAQueuedNestedRun pins the other half of the rule: a nested run held back by
// MaxParallel, with nothing handed out yet, is left unstarted once the run it is in stops, like a queued
// leaf, and its subworkflow step gets no outcome.
func TestStoppedParentDoesNotStartAQueuedNestedRun(t *testing.T) {
	t.Parallel()

	spec := &wfSpec{
		inputs: []string{subIn},
		steps: []stepSpec{
			leafSpec(stepBad, subIn),
			{
				name: stepNested, run: subWorkflow(midURI, subWorkflow(innerURI, nil)),
				in: []inSpec{{name: subIn, sources: []string{subIn}}}, out: []string{portA},
			},
		},
		outputs: []outSpec{{name: portFinal, sources: []string{stepNested + "/" + portA}}},
	}

	for _, shape := range append(defaultAndSerial(), executorShapes()...) {
		t.Run(shape.name, func(t *testing.T) {
			t.Parallel()

			recorder := &callRecorder{}
			registry := testRegistry(recorder.wrap(refuseBad))

			result, err := mustRunner(t, spec, registry, shapeConfig(shape, &Config{MaxParallel: 1})).Run(t.Context(),
				object(subIn, valueOne))
			assertErrorIs(t, "Run", err, errLeafRefused)
			assertDeepEqual(t, "handler calls", recorder.inOrder(), []string{stepBad})

			if nested := result.State.steps[stepNested]; nested == nil || nested.Status != "" {
				t.Fatalf("subworkflow step = %+v, want it without an outcome", nested)
			}
		})
	}
}

// spinningLoopSpec loops forever over a subworkflow whose only step is skipped, so no iteration hands
// out an invocation.
func spinningLoopSpec() *wfSpec {
	sub := subWorkflow(subURI, nil)
	sub.Steps[0].When = whenNever

	spec := outerSpec(sub, nil)
	spec.steps[0].loop = whileLoop(whenAlways, "", sourceRule(subIn, portA))

	return spec
}

// TestPendingHonoursCancellation pins that a run whose work never reaches the host (a loop over a
// subworkflow that hands out no invocation, uncapped) still ends when its context is cancelled.
func TestPendingHonoursCancellation(t *testing.T) {
	t.Parallel()

	for _, mode := range []dispatchMode{serialExecuteFunc, goroutineLoop} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()

			cfg := &Config{MaxLoopIterations: -1}
			if mode == serialExecuteFunc {
				cfg.ExecuteFunc = serialExecutor()
			}

			runner := mustRunner(t, spinningLoopSpec(), testRegistry(echoLeafCall), cfg)

			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()

			done := make(chan error, 1)

			go func() {
				_, err := runner.Run(ctx, object(subIn, int64(1)))
				done <- err
			}()

			select {
			case err := <-done:
				assertErrorIs(t, "Run", err, context.DeadlineExceeded)
			case <-time.After(executorDeadline):
				t.Fatal("Run kept going after its context was cancelled")
			}
		})
	}
}

// serialExecutorThen is a serial ExecuteFunc that calls after once each invocation is completed.
func serialExecutorThen(after func(*DispatchLoop)) func(*DispatchLoop) error {
	return func(loop *DispatchLoop) error {
		for {
			pending := loop.Pending()
			if len(pending) == 0 && loop.InFlight() == 0 {
				return nil
			}

			for _, invocation := range pending {
				result, err := invocation.Run(context.Background())
				loop.Complete(invocation.ID(), result, err)
				after(loop)
			}
		}
	}
}

// errHeldCompleted reports a dispatch loop that still holds invocations that completed.
var errHeldCompleted = errors.New("the loop holds completed invocations")

// TestCompletedInvocationsAreReleased pins that the dispatch loop holds only the invocations in flight:
// what a completed invocation captured (its call, its inputs) is not kept for the rest of the run.
func TestCompletedInvocationsAreReleased(t *testing.T) {
	t.Parallel()

	var mismatch error

	executor := serialExecutorThen(func(loop *DispatchLoop) {
		if len(loop.completions) != loop.InFlight() && mismatch == nil {
			mismatch = errHeldCompleted
		}
	})

	spec := loopSpec(countLoop(whenBelow4, cwlcore.LoopAllIterations))
	_ = mustRun(t, mustRunner(t, spec, testRegistry(func(_ context.Context, call *StepCall) (Result, error) {
		return countUp(nil, call)
	}), &Config{ExecuteFunc: executor}), object(inN, int64(1)))

	if mismatch != nil {
		t.Fatal(mismatch)
	}
}

// TestCompletingTwiceIsRefused pins that a second Complete for one invocation is a caller error the loop
// reports, not a silent second decrement of InFlight.
func TestCompletingTwiceIsRefused(t *testing.T) {
	t.Parallel()

	var recovered any

	executor := func(loop *DispatchLoop) error {
		pending := loop.Pending()
		result, err := pending[0].Run(context.Background())
		loop.Complete(pending[0].ID(), result, err)

		func() {
			defer func() { recovered = recover() }()

			loop.Complete(pending[0].ID(), result, err)
		}()

		return serialExecutor()(loop)
	}

	_ = mustRun(t, mustRunner(t, linearWorkflow(), testRegistry(suffixHandler()), &Config{ExecuteFunc: executor}),
		object("x", "seed"))

	err, isError := recovered.(error)
	if !isError || !errors.Is(err, ErrUnknownInvocation) {
		t.Fatalf("second Complete recovered %v, want a panic with ErrUnknownInvocation", recovered)
	}
}

// TestNestedPlanReadsDefaultsInPending pins where a nested run's step-input defaults are read: a File
// default is loaded (here: measured) while Pending starts the nested run, on the goroutine that calls
// Pending, before any invocation runs. Changing the file afterwards does not change what the step sees.
func TestNestedPlanReadsDefaultsInPending(t *testing.T) {
	t.Parallel()

	file := filepath.Join(t.TempDir(), "default.txt")

	err := os.WriteFile(file, []byte(stepFirst), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	sub := subWorkflow(subURI, newOperation(subURI+"/"+subStep+"/run", []string{subIn, "doc"}, []string{portA}, nil))
	sub.Steps[0].In = append(sub.Steps[0].In, cwlcore.WorkflowStepInput{
		ID:      subURI + "/" + subStep + "/doc",
		Default: mustNode(map[string]any{"class": "File", "path": file}),
	})

	var seen any

	registry := testRegistry(func(_ context.Context, call *StepCall) (Result, error) {
		seen = call.Inputs["doc"]

		return Success(object(portA, call.Inputs[subIn]))
	})

	executor := func(loop *DispatchLoop) error {
		pending := loop.Pending()

		rewrite := os.WriteFile(file, []byte("second, and longer"), 0o600)
		if rewrite != nil {
			return rewrite
		}

		for _, invocation := range pending {
			result, err := invocation.Run(context.Background())
			loop.Complete(invocation.ID(), result, err)
		}

		return serialExecutor()(loop)
	}

	_ = mustRun(
		t,
		mustRunner(t, outerSpec(sub, nil), registry, &Config{ExecuteFunc: executor}),
		object(subIn, valueOne),
	)

	doc, isFile := seen.(*cwlcore.File)
	if !isFile {
		t.Fatalf("doc = %#v, want a File", seen)
	}

	assertDeepEqual(t, "size the default was measured at", doc.Size.Int(), int64(len(stepFirst)))
}

// segmentRecorder is a serial ExecuteFunc that records, per call, the paths it was handed.
type segmentRecorder struct {
	paths [][]string
}

// executor drives loop serially, recording its paths as one more call.
func (r *segmentRecorder) executor(loop *DispatchLoop) error {
	r.paths = append(r.paths, make([]string, 0))
	call := len(r.paths) - 1

	for {
		pending := loop.Pending()
		if len(pending) == 0 && loop.InFlight() == 0 {
			return nil
		}

		for _, invocation := range pending {
			r.paths[call] = append(r.paths[call], invocation.Path().String())

			result, err := invocation.Run(context.Background())
			loop.Complete(invocation.ID(), result, err)
		}
	}
}

// TestExecuteFuncIsCalledOncePerResume pins one ExecuteFunc call per Resume too, including a Resume whose
// work is a nested run started only then.
func TestExecuteFuncIsCalledOncePerResume(t *testing.T) {
	t.Parallel()

	segments := &segmentRecorder{}

	spec := &wfSpec{
		inputs: []string{subIn},
		steps: []stepSpec{
			leafSpec(stepGate, subIn),
			{
				name: stepNested, run: subWorkflow(midURI, subWorkflow(innerURI, nil)),
				in: []inSpec{{name: subIn, sources: []string{"gate/" + portA}}}, out: []string{portA},
			},
		},
		outputs: []outSpec{{name: portFinal, sources: []string{stepNested + "/" + portA}}},
	}

	registry := testRegistry(func(ctx context.Context, call *StepCall) (Result, error) {
		if call.StepID == stepGate {
			return call.Suspend(stepGate, nil)
		}

		return echoLeafCall(ctx, call)
	})
	runner := mustRunner(t, spec, registry, &Config{ExecuteFunc: segments.executor})

	suspended := mustRun(t, runner, object(subIn, valueOne))

	result, err := runner.Resume(t.Context(), roundTrip(t, suspended.State),
		[]ResumedStep{{StepID: stepGate, Status: StatusSuccess, Outputs: object(portA, valueTwo)}})
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}

	assertDeepEqual(t, "paths per ExecuteFunc call, one for the Run and one for the Resume", segments.paths,
		[][]string{{stepGate}, {"nested/inner/inner"}})
	assertDeepEqual(t, "final", result.Outputs[portFinal], valueTwo)
}

// cutShortSpec is a run whose first step runs a nested workflow that begins with a leaf p1 and then a
// subworkflow step c, wrapped in depth-2 further levels, beside a leaf that fails. The nested workflow's
// output reads reads, c or p1.
func cutShortSpec(depth int, reads string) *wfSpec {
	output := reads + "/" + portA

	var nested cwlcore.Process = buildWorkflow(&wfSpec{
		inputs: []string{subIn},
		steps: []stepSpec{
			leafSpec("p1", subIn),
			{
				name: "c",
				run:  subWorkflow(subURI, nil),
				in:   []inSpec{{name: subIn, sources: []string{subIn}}},
				out:  []string{portA},
			},
		},
		outputs: []outSpec{{name: portA, sources: []string{output}}},
	})

	for range depth - 2 {
		nested = subWorkflow(midURI, nested)
	}

	return &wfSpec{
		inputs: []string{subIn},
		steps: []stepSpec{
			{
				name: stepNested,
				run:  nested,
				in:   []inSpec{{name: subIn, sources: []string{subIn}}},
				out:  []string{portA},
			},
			leafSpec(stepBad, subIn),
		},
		outputs: []outSpec{{name: portFinal, sources: []string{stepNested + "/" + portA}}},
	}
}

// TestCutShortNestedRunsAreNotRecorded pins that a nested run with work cut short by a stop further up is
// never recorded as finished: the run fails with the failing leaf's error, not with an error made up from
// the missing work, and the step running it is not recorded as a success unless all its work ran.
func TestCutShortNestedRunsAreNotRecorded(t *testing.T) {
	t.Parallel()

	cases := cutShortCases()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			checkCutShort(t, cutShortSpec(tc.depth, tc.reads), shapeConfig(tc.shape, &Config{MaxParallel: tc.limit}))
		})
	}
}

// cutShortCase is one row of TestCutShortNestedRunsAreNotRecorded.
type cutShortCase struct {
	shape executorShape
	name  string
	reads string
	depth int
	limit int
}

// cutShortCases are the cut-short spec at depths 2 and 3, reading c or p1, under caps 1-3 and every shape.
func cutShortCases() []cutShortCase {
	var cases []cutShortCase

	for _, depth := range []int{2, 3} {
		for _, reads := range []string{"c", "p1"} {
			for _, limit := range []int{1, 2, 3} {
				for _, shape := range append(defaultAndSerial(), executorShapes()...) {
					name := fmt.Sprintf(
						"depth %d, output reads %s, MaxParallel %d, %s",
						depth,
						reads,
						limit,
						shape.name,
					)
					cases = append(
						cases,
						cutShortCase{shape: shape, name: name, reads: reads, depth: depth, limit: limit},
					)
				}
			}
		}
	}

	return cases
}

// checkCutShort runs spec under cfg and checks the failure and the subworkflow step's outcome.
func checkCutShort(t *testing.T, spec *wfSpec, cfg *Config) {
	t.Helper()

	recorder := &callRecorder{}

	result, err := mustRunner(
		t,
		spec,
		testRegistry(recorder.wrap(refuseBad)),
		cfg,
	).Run(t.Context(), object(subIn, valueOne))
	assertErrorIs(t, "Run", err, errLeafRefused)

	nested := result.State.steps[stepNested]
	if nested == nil || nested.Status != StatusSuccess {
		return
	}

	ranC := slices.ContainsFunc(
		recorder.inOrder(),
		func(path string) bool { return strings.HasSuffix(path, "/c/inner") },
	)
	if !ranC {
		t.Fatalf("step %q recorded as a success, but its step c never ran", stepNested)
	}
}

package cwlexec

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// Names the single-loop fixtures share.
const (
	stepLate         = "late"
	stepGate         = "gate"
	stepFirst        = "first"
	stepSecond       = "second"
	whenNever        = "$(false)"
	shapeDefaultLoop = "default loop"
	pathNestedInner  = "nested/inner"
)

// callRecorder records the path of every handler call. Safe for concurrent use.
type callRecorder struct {
	calls []string
	mu    sync.Mutex
}

// wrap returns a handler that records each call, then answers it with handler.
func (r *callRecorder) wrap(
	handler func(context.Context, *StepCall) (Result, error),
) func(context.Context, *StepCall) (Result, error) {
	return func(ctx context.Context, call *StepCall) (Result, error) {
		r.mu.Lock()

		r.calls = append(r.calls, call.Path().String())

		r.mu.Unlock()

		return handler(ctx, call)
	}
}

// inOrder returns the recorded paths in call order.
func (r *callRecorder) inOrder() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.Clone(r.calls)
}

// sorted returns the recorded paths sorted.
func (r *callRecorder) sorted() []string {
	calls := r.inOrder()
	slices.Sort(calls)

	return calls
}

// shapeConfig is cfg with shape's executor, or the default loop for a shape that builds none.
func shapeConfig(shape executorShape, cfg *Config) *Config {
	if shape.build != nil {
		cfg.ExecuteFunc = shape.build()
	}

	return cfg
}

// defaultAndSerial are the default goroutine loop and a serial ExecuteFunc.
func defaultAndSerial() []executorShape {
	return []executorShape{{name: shapeDefaultLoop, build: nil}, {name: "serial ExecuteFunc", build: inline}}
}

// executorDeadline is how long an executor-shape row may take before it counts as hung.
const executorDeadline = 5 * time.Second

// finishedInvocation is one invocation's outcome on its way back to the executor that dispatched it.
type finishedInvocation struct {
	err    error
	result Result
	id     int
}

// executorShape is a host's way of running invocations, built fresh for each run. Shared resources (a
// pool's slots, a worker) are created once per shape and shared by every ExecuteFunc call it serves.
type executorShape struct {
	build func() func(*DispatchLoop) error
	name  string
}

// channelExecutor drives a loop by handing each invocation to start, which must run it somewhere and send
// its outcome on results, then completing outcomes one at a time.
func channelExecutor(start func(StepInvocation, chan<- finishedInvocation)) func(*DispatchLoop) error {
	return func(loop *DispatchLoop) error {
		results := make(chan finishedInvocation)

		for {
			pending := loop.Pending()
			if len(pending) == 0 && loop.InFlight() == 0 {
				return nil
			}

			for _, invocation := range pending {
				start(invocation, results)
			}

			done := <-results
			loop.Complete(done.id, done.result, done.err)
		}
	}
}

// runOnto runs invocation and sends its outcome on results.
func runOnto(invocation StepInvocation, results chan<- finishedInvocation) {
	result, err := invocation.Run(context.Background())
	results <- finishedInvocation{id: invocation.ID(), result: result, err: err}
}

// sharedPool runs every invocation on its own goroutine, holding one of size slots shared by all the
// ExecuteFunc calls the executor serves, as a host with a global concurrency bound does.
func sharedPool(size int) func() func(*DispatchLoop) error {
	return func() func(*DispatchLoop) error {
		slots := make(chan struct{}, size)

		return channelExecutor(func(invocation StepInvocation, results chan<- finishedInvocation) {
			go func() {
				slots <- struct{}{}

				defer func() { <-slots }()

				runOnto(invocation, results)
			}()
		})
	}
}

// singleWorker runs invocations one at a time on one worker goroutine shared by every ExecuteFunc call.
func singleWorker() func(*DispatchLoop) error {
	queue := make(chan func())

	go func() {
		for work := range queue {
			work()
		}
	}()

	return channelExecutor(func(invocation StepInvocation, results chan<- finishedInvocation) {
		go func() { queue <- func() { runOnto(invocation, results) } }()
	})
}

// unboundedGoroutines runs every invocation on a goroutine of its own.
func unboundedGoroutines() func(*DispatchLoop) error {
	return sharedPool(1 << 20)()
}

// inline runs every invocation on the executor's own goroutine, in batch order.
func inline() func(*DispatchLoop) error {
	return serialExecutor()
}

// executorShapes are the host shapes every nesting fixture must complete under.
func executorShapes() []executorShape {
	return []executorShape{
		{name: "shared pool of 1", build: sharedPool(1)},
		{name: "shared pool of 2", build: sharedPool(2)},
		{name: "single worker", build: singleWorker},
		{name: "unbounded goroutines", build: unboundedGoroutines},
		{name: "inline", build: inline},
	}
}

// nestingFixture is a document with subworkflows and the final output it must produce.
type nestingFixture struct {
	spec      *wfSpec
	inputs    map[string]any
	wantFinal any
	name      string
}

// nestingFixtures nest at least as deep as the largest shared pool in executorShapes.
func nestingFixtures() []nestingFixture {
	return []nestingFixture{
		{
			name: "one level", spec: outerSpec(subWorkflow(subURI, nil), nil),
			inputs: object(subIn, valueOne), wantFinal: valueOne,
		},
		{
			name: "two levels", spec: outerSpec(subWorkflow(midURI, subWorkflow(innerURI, nil)), nil),
			inputs: object(subIn, valueOne), wantFinal: valueOne,
		},
		{
			name:      "three levels",
			spec:      outerSpec(subWorkflow(midURI, subWorkflow(innerURI, subWorkflow(subURI, nil))), nil),
			inputs:    object(subIn, valueOne),
			wantFinal: valueOne,
		},
		{
			name:      "scatter over two levels",
			spec:      outerSpec(subWorkflow(midURI, subWorkflow(innerURI, nil)), []string{subIn}),
			inputs:    object(subIn, list(valueOne, valueTwo)),
			wantFinal: list(valueOne, valueTwo),
		},
	}
}

// echoAfterAWhile answers a = x after a short pause, so that invocations overlap.
func echoAfterAWhile(_ context.Context, call *StepCall) (Result, error) {
	time.Sleep(5 * time.Millisecond)

	return Success(object(portA, call.Inputs[subIn]))
}

// TestExecutorShapesCompleteWithNesting pins that no executor shape deadlocks on nested runs, bounded ones
// included: a subworkflow step must never hold an executor slot while its nested run needs one.
func TestExecutorShapesCompleteWithNesting(t *testing.T) {
	t.Parallel()

	for _, shape := range executorShapes() {
		for _, fixture := range nestingFixtures() {
			for _, limit := range []int{0, 1, 2} {
				t.Run(fmt.Sprintf("%s, %s, MaxParallel %d", shape.name, fixture.name, limit), func(t *testing.T) {
					t.Parallel()

					cfg := &Config{ExecuteFunc: shape.build(), MaxParallel: limit}
					runner := mustRunner(t, fixture.spec, testRegistry(echoAfterAWhile), cfg)
					result := runWithin(t, runner, fixture.inputs)

					assertDeepEqual(t, "final", result.Outputs[portFinal], fixture.wantFinal)
				})
			}
		}
	}
}

// runWithin runs runner, failing the test if the run errs or takes longer than executorDeadline.
func runWithin(t *testing.T, runner *Runner, inputs map[string]any) RunResult {
	t.Helper()

	type outcome struct {
		err    error
		result RunResult
	}

	done := make(chan outcome, 1)

	go func() {
		result, err := runner.Run(context.Background(), inputs)
		done <- outcome{result: result, err: err}
	}()

	select {
	case finished := <-done:
		if finished.err != nil {
			t.Fatalf("Run: %v", finished.err)
		}

		return finished.result
	case <-time.After(executorDeadline):
		t.Fatalf("Run did not finish within %s: the executor deadlocked", executorDeadline)

		return RunResult{}
	}
}

// TestExecuteFuncIsCalledOncePerRunAndSeesOnlyLeaves pins the single dispatch loop: one ExecuteFunc call
// per Run and per Resume, whatever the nesting, handing out only invocations of steps that are not
// subworkflow steps, with IDs unique within the call.
func TestExecuteFuncIsCalledOncePerRunAndSeesOnlyLeaves(t *testing.T) {
	t.Parallel()

	var (
		mu    sync.Mutex
		calls int
		ids   = make(map[int]string)
		paths []string
	)

	record := func(invocation StepInvocation) {
		mu.Lock()
		defer mu.Unlock()

		if previous, taken := ids[invocation.ID()]; taken {
			t.Errorf("ID %d handed out for %s and %s", invocation.ID(), previous, invocation.Path())
		}

		ids[invocation.ID()] = invocation.Path().String()
		paths = append(paths, invocation.Path().String())
	}

	executor := func(loop *DispatchLoop) error {
		mu.Lock()
		calls++
		mu.Unlock()

		for {
			pending := loop.Pending()
			if len(pending) == 0 && loop.InFlight() == 0 {
				return nil
			}

			for _, invocation := range pending {
				record(invocation)

				result, err := invocation.Run(context.Background())
				loop.Complete(invocation.ID(), result, err)
			}
		}
	}

	runner := mustRunner(t, outerSpec(subWorkflow(midURI, subWorkflow(innerURI, nil)), []string{subIn}),
		testRegistry(echoLeafCall), &Config{ExecuteFunc: executor})
	_ = mustRun(t, runner, object(subIn, list(valueOne, valueTwo)))

	assertInt(t, "ExecuteFunc calls", calls, 1)
	assertDeepEqual(t, "dispatched paths", paths, []string{"nested[0]/inner/inner", "nested[1]/inner/inner"})
}

// echoLeafCall answers a = x.
func echoLeafCall(_ context.Context, call *StepCall) (Result, error) {
	return Success(object(portA, call.Inputs[subIn]))
}

// TestPendingStartsStepsToAFixpoint pins that Pending starts every step that became ready while it ran: a
// step listed before a dependency that completes without an invocation (skipped by when) must still run
// when nothing else is in flight.
func TestPendingStartsStepsToAFixpoint(t *testing.T) {
	t.Parallel()

	spec := &wfSpec{
		inputs: []string{"x"},
		steps: []stepSpec{
			{name: stepLate, in: []inSpec{{name: portIn, sources: []string{"gate/" + portA}}}, out: []string{portA}},
			{
				name: stepGate,
				in:   []inSpec{{name: portIn, sources: []string{"x"}}},
				out:  []string{portA},
				when: whenNever,
			},
		},
		outputs: []outSpec{{name: portFinal, sources: []string{"late/" + portA}}},
	}

	for _, mode := range []dispatchMode{serialExecuteFunc, goroutineLoop} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()

			var late atomic.Int64

			registry := testRegistry(func(_ context.Context, call *StepCall) (Result, error) {
				late.Add(1)

				return Success(object(portA, call.Inputs[portIn]))
			})

			cfg := &Config{}
			if mode == serialExecuteFunc {
				cfg.ExecuteFunc = serialExecutor()
			}

			result, err := mustRunner(t, spec, registry, cfg).Run(t.Context(), object("x", valueOne))
			if err != nil || result.Status != StatusSuccess {
				t.Fatalf("Run = %q, %v; want success", result.Status, err)
			}

			assertInt(t, "calls to the late step", int(late.Load()), 1)
		})
	}
}

// TestOnErrorStopHoldsQueuedWork pins that once a step fails under OnErrorStop, work still queued behind
// MaxParallel is not started, under ExecuteFunc as under the default loop.
func TestOnErrorStopHoldsQueuedWork(t *testing.T) {
	t.Parallel()

	spec := &wfSpec{
		inputs: []string{"x"},
		steps: []stepSpec{
			{name: stepBad, in: []inSpec{{name: portIn, sources: []string{"x"}}}, out: []string{portA}},
			{name: "queued", in: []inSpec{{name: portIn, sources: []string{"x"}}}, out: []string{portA}},
		},
		outputs: []outSpec{{name: portFinal, sources: []string{"queued/" + portA}}},
	}

	for _, mode := range []dispatchMode{serialExecuteFunc, goroutineLoop} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()

			var queued atomic.Int64

			registry := testRegistry(func(_ context.Context, call *StepCall) (Result, error) {
				if call.StepID == stepBad {
					return PermanentFail(errLeafRefused)
				}

				queued.Add(1)

				return Success(object(portA, call.Inputs[portIn]))
			})

			cfg := &Config{MaxParallel: 1}
			if mode == serialExecuteFunc {
				cfg.ExecuteFunc = serialExecutor()
			}

			_, err := mustRunner(t, spec, registry, cfg).Run(t.Context(), object("x", valueOne))
			assertErrorIs(t, "Run", err, errLeafRefused)
			assertInt(t, "calls to the queued step", int(queued.Load()), 0)
		})
	}
}

// TestMaxParallelIsOneCapAcrossLevels pins MaxParallel as a cap on the invocations in flight across the
// whole run, nested runs included, not per level. TestCapBelowMountedBreadth checks that work held back by
// the cap still runs.
func TestMaxParallelIsOneCapAcrossLevels(t *testing.T) {
	t.Parallel()

	// A plain step beside a subworkflow step whose nested run scatters over three elements.
	sub := scatteredWorkflow()
	spec := &wfSpec{
		inputs: []string{subIn},
		steps: []stepSpec{
			{name: cltSolo, in: []inSpec{{name: subIn, sources: []string{subIn}}}, out: []string{portA}},
			{name: stepNested, run: sub, in: []inSpec{{name: subIn, sources: []string{subIn}}}, out: []string{portA}},
		},
		outputs: []outSpec{{name: portFinal, sources: []string{stepNested + "/" + portA}}},
	}

	shapes := []executorShape{
		{name: shapeDefaultLoop, build: nil},
		{name: "unbounded goroutines", build: unboundedGoroutines},
	}

	for _, shape := range shapes {
		t.Run(shape.name, func(t *testing.T) {
			t.Parallel()

			probe := &concurrencyProbe{}
			registry := testRegistry(probingLeaf(probe)) // the plain step reads x as the leaves do

			cfg := &Config{MaxParallel: 2}
			if shape.build != nil {
				cfg.ExecuteFunc = shape.build()
			}

			_ = mustRun(t, mustRunner(t, spec, registry, cfg), object(subIn, list(int64(1), int64(2), int64(3))))

			if peak := probe.observed(); peak > 2 {
				t.Fatalf("peak concurrency %d across levels, want at most MaxParallel = 2", peak)
			}
		})
	}
}

// TestRegisteringAWorkflowHandlerIsRejected pins that subworkflow steps are the engine's: a handler for
// the Workflow class cannot be registered.
func TestRegisteringAWorkflowHandlerIsRejected(t *testing.T) {
	t.Parallel()

	defer func() {
		recovered := recover()

		err, isError := recovered.(error)
		if !isError || !errors.Is(err, ErrWorkflowHandler) {
			t.Fatalf("Register(Workflow) recovered %v, want a panic with ErrWorkflowHandler", recovered)
		}
	}()

	NewRegistry().Register(Class(cwlcore.ClassWorkflow), HandlerFunc(echoLeafCall))
}

// TestNestedSuspensionUnderExecuteFunc pins that a nested suspension still reaches the host as one
// SubworkflowTag suspension of the subworkflow step through the single dispatch loop, and resumes flat.
func TestNestedSuspensionUnderExecuteFunc(t *testing.T) {
	t.Parallel()

	registry := testRegistry(func(_ context.Context, call *StepCall) (Result, error) {
		return call.Suspend(leafToken, []byte(leafPayload))
	})
	runner := mustRunner(t, outerSpec(subWorkflow(subURI, nil), []string{subIn}), registry,
		&Config{ExecuteFunc: serialExecutor()})

	suspended := mustRun(t, runner, object(subIn, list(valueOne, valueTwo)))

	got := make([]string, 0, len(suspended.Suspensions))
	for _, waiting := range suspended.Suspensions {
		got = append(got, invocationLabel(waiting.StepID, waiting.ScatterIndex, waiting.Iteration)+" "+waiting.Token)
	}

	assertDeepEqual(t, "suspensions", got, []string{"nested[0] " + SubworkflowTag, "nested[1] " + SubworkflowTag})

	resumed := make([]ResumedStep, 0, 2)
	for _, index := range []int{1, 0} {
		resumed = append(resumed, ResumedStep{
			StepID: stepNested, ScatterIndex: []int{index}, Status: StatusSuccess, Outputs: object(portA, int64(index)),
		})
	}

	result, err := runner.Resume(t.Context(), roundTrip(t, suspended.State), resumed)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}

	assertDeepEqual(t, "final", integral(result.Outputs[portFinal]), list(int64(0), int64(1)))
}

// extensionFlowClass is an extension class whose processes are workflows.
const extensionFlowClass = "https://example.com/ext#Flow"

// extensionFlow is subWorkflow(subURI, nil) as a workflow of extensionFlowClass.
func extensionFlow() *cwlcore.ExtensionWorkflow {
	sub := subWorkflow(subURI, nil)

	return &cwlcore.ExtensionWorkflow{
		ProcessBase: sub.ProcessBase, ClassIRI: extensionFlowClass,
		Steps: sub.Steps, Inputs: sub.Inputs, Outputs: sub.Outputs,
	}
}

// TestExtensionWorkflowStepsAreRunByTheEngine pins that a step running a workflow of an extension class is
// mounted like any subworkflow step, and that a handler registered for that class is refused, not ignored.
func TestExtensionWorkflowStepsAreRunByTheEngine(t *testing.T) {
	t.Parallel()

	spec := outerSpec(extensionFlow(), nil)

	result := mustRun(t, mustRunner(t, spec, testRegistry(echoLeafCall), nil), object(subIn, valueOne))
	assertDeepEqual(t, "final", result.Outputs[portFinal], valueOne)

	registry := testRegistry(echoLeafCall)
	registry.Register(extensionFlowClass, HandlerFunc(echoLeafCall))

	_, err := NewRunner(t.Context(), buildWorkflow(spec), registry, nil)
	assertErrorIs(t, "NewRunner with a handler for the workflow's class", err, ErrWorkflowHandler)
}

// TestWorkflowHandlersAreRefusedAtEveryDepth pins that NewRunner refuses a handler for the class of a
// workflow run two levels down, not only one run by the top-level run's own steps.
func TestWorkflowHandlersAreRefusedAtEveryDepth(t *testing.T) {
	t.Parallel()

	registry := testRegistry(echoLeafCall)
	registry.Register(extensionFlowClass, HandlerFunc(echoLeafCall))

	_, err := NewRunner(t.Context(), buildWorkflow(outerSpec(subWorkflow(midURI, extensionFlow()), nil)), registry, nil)
	assertErrorIs(t, "NewRunner with a handler for a nested workflow's class", err, ErrWorkflowHandler)
}

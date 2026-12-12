package cwlexec

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// noPanic fails the test if fn panics.
func noPanic(t *testing.T, fn func()) {
	t.Helper()

	defer func() {
		if recovered := recover(); recovered != nil {
			t.Fatalf("panicked: %v", recovered)
		}
	}()

	fn()
}

// assertInternal checks that err wraps ErrInternal, keeps the internal-error wording and names path.
func assertInternal(t *testing.T, err error, path string) {
	t.Helper()

	assertErrorIs(t, "error", err, ErrInternal)
	assertNames(t, err, "internal error", path)
}

// faultingExecutor is a serial ExecuteFunc that, after the first Pending, calls breakIt with the loop, then
// records every batch Pending hands out and checks InFlight when it ends.
type faultingExecutor struct {
	t       *testing.T
	breakIt func(*DispatchLoop)
	batches [][]string
}

// run drives loop.
func (e *faultingExecutor) run(loop *DispatchLoop) error {
	first := true

	for {
		pending := loop.Pending()
		if first {
			e.breakIt(loop)

			first = false
		}

		if len(pending) == 0 && loop.InFlight() == 0 {
			return nil
		}

		paths := make([]string, 0, len(pending))

		for _, invocation := range pending {
			paths = append(paths, invocation.Path().String())

			result, err := invocation.Run(context.Background())
			loop.Complete(invocation.ID(), result, err)
		}

		e.batches = append(e.batches, paths)
	}
}

// TestRecordingANestedRunTwiceIsAnError forces the recorded-twice invariant to break in the middle of a
// Run: the run fails with ErrInternal and the state it started from, hands out nothing after the fault, and
// never panics.
func TestRecordingANestedRunTwiceIsAnError(t *testing.T) {
	t.Parallel()

	recorder := &callRecorder{}
	spec := outerSpec(chainBody(stepFirst, stepSecond), nil)
	executor := &faultingExecutor{t: t, breakIt: func(loop *DispatchLoop) {
		mounted := loop.l.jobs[stepNested][0].mounted
		mounted.closed = true
		loop.finish(loop.l, mounted)
	}}
	runner := mustRunner(t, spec, testRegistry(recorder.wrap(echoLeafCall)), &Config{ExecuteFunc: executor.run})

	var (
		result RunResult
		err    error
	)

	noPanic(t, func() {
		result, err = withinDeadline(
			t,
			func() (RunResult, error) { return runner.Run(t.Context(), object(subIn, valueOne)) },
		)
	})

	assertInternal(t, err, "nested")
	assertDeepEqual(t, "status", result.Status, StatusPermanentFail)
	assertDeepEqual(t, "state", stateJSON(t, result.State), stateJSON(t, *newRunState(object(subIn, valueOne))))
	assertDeepEqual(t, "calls", recorder.inOrder(), []string{"nested/first"})
}

// pendingBeforeAHolder is a document whose step c, listed before the subworkflow step a, becomes ready on
// the Resume that answers b, so its invocation is being prepared in the same Pending call that remounts a.
func pendingBeforeAHolder() nestedFixture {
	spec := &wfSpec{
		inputs: []string{subIn},
		steps: []stepSpec{
			leafSpec(stepC, stepB+"/"+portA),
			subStepSpec(stepA, subIn, subWorkflow(subURI, nil)),
			leafSpec(stepB, subIn),
		},
		outputs: []outSpec{{name: portFinal, sources: []string{stepC + "/" + portA}}},
	}

	return nestedFixture{
		name: "pending before a holder", spec: spec, inputs: object(subIn, valueOne), rule: chainRule,
		gates: []string{stepB, subStep},
	}
}

// TestNestedStateWithoutARunIsAnErrorOnRemount forces the restored-run invariant to break where Pending
// remounts a nested run: Resume fails with ErrInternal naming the invocation, returns the state it was
// given, retracts the invocation it was preparing (c) and calls no handler, under a serial ExecuteFunc and
// the default goroutine loop.
func TestNestedStateWithoutARunIsAnErrorOnRemount(t *testing.T) {
	t.Parallel()

	for _, shape := range defaultAndSerial() {
		t.Run(shape.name, func(t *testing.T) {
			t.Parallel()

			fixture := pendingBeforeAHolder()
			runner, recorder, suspended := suspendedAt(t, &fixture, shapeConfig(shape, &Config{}))
			calls := len(recorder.inOrder())
			state := roundTrip(t, suspended.State)
			before := stateJSON(t, state)

			loop, err := runner.restoreRun(t.Context(), state, pick(t, &suspended, stepB))
			if err != nil {
				t.Fatalf("restoreRun: %v", err)
			}

			clear(loop.restored)

			var result RunResult

			noPanic(t, func() {
				result, err = withinDeadline(
					t,
					func() (RunResult, error) { return runner.drive(t.Context(), loop, state) },
				)
			})

			assertInternal(t, err, "nested state without a nested run: a")
			assertDeepEqual(t, "returned state", stateJSON(t, result.State), before)
			assertDeepEqual(t, "given state", stateJSON(t, state), before)
			assertInt(t, "handler calls", len(recorder.inOrder())-calls, 0)
		})
	}
}

// TestNestedStateWithoutARunIsAnErrorOnListing forces the same invariant to break where a result is
// listed: a run stopped by an answered failure never remounts a's nested run, and its listing finds no
// loop for it. Resume fails with ErrInternal and the state it was given.
func TestNestedStateWithoutARunIsAnErrorOnListing(t *testing.T) {
	t.Parallel()

	fixture := stoppedSiblings()
	runner, recorder, suspended := suspendedAt(t, &fixture, &Config{ExecuteFunc: inline()})
	calls := len(recorder.inOrder())
	state := roundTrip(t, suspended.State)
	before := stateJSON(t, state)

	loop, err := runner.restoreRun(t.Context(), state, append(pick(t, &suspended, "a/left"),
		failedAt(t, &suspended, stepB)))
	if err != nil {
		t.Fatalf("restoreRun: %v", err)
	}

	clear(loop.restored)

	var result RunResult

	noPanic(t, func() {
		result, err = withinDeadline(t, func() (RunResult, error) { return runner.drive(t.Context(), loop, state) })
	})

	assertInternal(t, err, "nested state without a nested run: a")
	assertDeepEqual(t, "returned state", stateJSON(t, result.State), before)
	assertPaths(t, "cancelled", cancelledPaths(&result), nil)
	assertInt(t, "handler calls", len(recorder.inOrder())-calls, 0)
}

// TestPendingRetractsAfterAFault pins that Pending, once the loop found a broken invariant, returns nothing
// and leaves nothing counted in flight, so a host loop that waits for InFlight to reach zero ends.
func TestPendingRetractsAfterAFault(t *testing.T) {
	t.Parallel()

	fixture := pendingBeforeAHolder()
	runner, _, suspended := suspendedAt(t, &fixture, &Config{ExecuteFunc: inline()})

	loop, err := runner.restoreRun(t.Context(), suspended.State, pick(t, &suspended, stepB))
	if err != nil {
		t.Fatalf("restoreRun: %v", err)
	}

	clear(loop.restored)

	dispatch := newDispatchLoop(t.Context(), loop)

	noPanic(t, func() {
		assertInt(t, "handed out", len(dispatch.Pending()), 0)
		assertInt(t, "in flight", dispatch.InFlight(), 0)
		assertInt(t, "handed out again", len(dispatch.Pending()), 0)
	})
	assertInternal(t, dispatch.stopped(), "a")
}

// errInnerService is a handler's error that wraps ErrInternal, as an error passed up from an inner Runner
// would.
var errInnerService = fmt.Errorf("the service I call said: %w", ErrInternal)

// TestHandlerErrorWrappingErrInternalIsAStepFailure pins that a broken invariant is told apart from a run's
// error by where the engine records it, not by what the error wraps: a handler's error wrapping ErrInternal
// is an ordinary step failure, at the top level and in a nested run, under both policies.
func TestHandlerErrorWrappingErrInternalIsAStepFailure(t *testing.T) {
	t.Parallel()

	failingAtTheTop := &wfSpec{
		inputs:  []string{subIn},
		steps:   []stepSpec{leafSpec(stepA, subIn), leafSpec(stepB, stepA+"/"+portA), leafSpec(stepC, subIn)},
		outputs: []outSpec{{name: portFinal, sources: []string{stepB + "/" + portA}}},
	}
	failingNested := &wfSpec{
		inputs: []string{subIn},
		steps: []stepSpec{
			leafSpec(
				stepA,
				subIn,
			),
			subStepSpec(stepNested, stepA+"/"+portA, subWorkflow(subURI, nil)),
			leafSpec(stepC, subIn),
		},
		outputs: []outSpec{{name: portFinal, sources: []string{stepNested + "/" + portA}}},
	}

	cases := []struct {
		spec    *wfSpec
		name    string
		failing string
	}{
		{name: "at the top", spec: failingAtTheTop, failing: stepB},
		{name: "in a nested run", spec: failingNested, failing: subStep},
	}

	for _, tc := range cases {
		for _, onError := range []OnError{OnErrorStop, OnErrorContinue} {
			t.Run(
				tc.name+", "+map[OnError]string{OnErrorStop: "stop", OnErrorContinue: "continue"}[onError],
				func(t *testing.T) {
					t.Parallel()

					checkHandlerErrorWrappingErrInternal(t, tc.spec, tc.failing, onError)
				},
			)
		}
	}
}

// checkHandlerErrorWrappingErrInternal runs spec, whose step failing fails with errInnerService and whose
// step c suspends: under OnErrorStop the run fails with that error and cancels c; under OnErrorContinue it
// waits on c, then fails with it once c is answered. Either way the state keeps the run's progress.
func checkHandlerErrorWrappingErrInternal(t *testing.T, spec *wfSpec, failing string, onError OnError) {
	t.Helper()

	handler := func(_ context.Context, call *StepCall) (Result, error) {
		switch call.StepID {
		case failing:
			return PermanentFail(errInnerService)
		case stepC:
			return call.Suspend(leafToken, []byte(`"answered"`))
		default:
			return Success(object(portA, call.Inputs[subIn]))
		}
	}

	runner := mustRunner(t, spec, testRegistry(handler), &Config{ExecuteFunc: inline(), OnError: onError})
	start := stateJSON(t, *newRunState(object(subIn, valueOne)))

	result, err := runner.Run(t.Context(), object(subIn, valueOne))

	if stateJSON(t, result.State) == start {
		t.Fatal("the run's progress was thrown away, as for an engine fault")
	}

	if onError == OnErrorStop {
		assertErrorIs(t, "Run", err, errInnerService)
		assertPaths(t, "cancelled", cancelledPaths(&result), []string{stepC})

		return
	}

	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	assertPaths(t, "listed", listedPaths(&result), []string{stepC})

	// The failure comes back from the state as recorded text, as any persisted failure does.
	failed, err := runner.Resume(t.Context(), roundTrip(t, result.State), answerAll(t, &result))
	assertErrorIs(t, "Resume", err, ErrStepFailed)
	assertNames(t, err, errInnerService.Error())
	assertDeepEqual(t, "status", failed.Status, StatusPermanentFail)
}

// faultLater is a document in which a fault can be made to arise in a later Pending call than the one that
// handed out y: a's nested run continues with z once x is answered, then finishes, while y, which reads g,
// blocks in its handler.
func faultLater() *wfSpec {
	body := buildWorkflow(&wfSpec{
		inputs:  []string{subIn},
		steps:   []stepSpec{leafSpec("x", subIn), leafSpec("z", "x/"+portA)},
		outputs: []outSpec{{name: portA, sources: []string{"z/" + portA}}},
	})

	return &wfSpec{
		inputs: []string{subIn},
		steps: []stepSpec{
			subStepSpec(stepA, subIn, body),
			leafSpec(stepGate, subIn),
			leafSpec("y", stepGate+"/"+portA),
		},
		outputs: []outSpec{{name: portFinal, sources: []string{"y/" + portA}}},
	}
}

// faultLaterHandler suspends x and g and holds y until release is closed.
func faultLaterHandler(release <-chan struct{}) func(context.Context, *StepCall) (Result, error) {
	return func(_ context.Context, call *StepCall) (Result, error) {
		switch call.StepID {
		case "x", stepGate:
			return call.Suspend(leafToken, []byte(`"ok"`))
		case "y":
			<-release
		default:
		}

		return Success(object(portA, call.Inputs[subIn]))
	}
}

// faultLaterLoop restores the run of faultLater with x and g answered, and corrupts a's restored nested
// run: x's record claims a nested state no run holds, so the walk when a's nested run finishes, after z,
// breaks the invariant while y is in flight.
func faultLaterLoop(t *testing.T, runner *Runner) (*runLoop, RunState) {
	t.Helper()

	suspended := mustRun(t, runner, object(subIn, valueOne))
	state := roundTrip(t, suspended.State)

	loop, err := runner.restoreRun(t.Context(), state, answerAll(t, &suspended))
	if err != nil {
		t.Fatalf("restoreRun: %v", err)
	}

	nested := loop.restored[nestedKey{step: stepA, index: 0}]
	nested.loop.state.steps["x"].Jobs[0].Nested = newRunState(nil)

	return loop, state
}

// TestFaultWithInvocationsInFlight pins a fault found while invocations are in the host's hands, under a
// serial-batch ExecuteFunc: the Pending call that finds it returns at once, hands out nothing, and counts
// only the invocation the host still holds; once that one completes, which leaves the run dirty, Pending
// still returns at once with nothing; and the call fails with ErrInternal and the state it was given.
func TestFaultWithInvocationsInFlight(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})

	var (
		report      []int
		releaseOnce sync.Once
	)

	executor := func(loop *DispatchLoop) error {
		first := loop.Pending()

		for _, invocation := range first {
			if invocation.Path().String() == "y" {
				continue // held: y blocks until released
			}

			result, err := invocation.Run(context.Background())
			loop.Complete(invocation.ID(), result, err)
		}

		again := loop.Pending()
		report = append(report, len(first), len(again), loop.InFlight())

		// y completes after the fault, which leaves the run dirty: Pending must still stop at once.
		releaseOnce.Do(func() { close(release) })

		for _, invocation := range first {
			if invocation.Path().String() == "y" {
				result, err := invocation.Run(context.Background())
				loop.Complete(invocation.ID(), result, err)
			}
		}

		report = append(report, len(loop.Pending()), loop.InFlight())

		return nil
	}

	runner := mustRunner(t, faultLater(), testRegistry(faultLaterHandler(release)), &Config{ExecuteFunc: executor})
	loop, state := faultLaterLoop(t, runner)
	before := stateJSON(t, state)
	report = nil // the Run that suspended the fixture went through the executor too

	result, err := withinDeadline(t, func() (RunResult, error) { return runner.drive(t.Context(), loop, state) })

	assertInternal(t, err, "a")
	assertDeepEqual(t, "batches and in flight", report, []int{2, 0, 1, 0, 0})
	assertDeepEqual(t, "returned state", stateJSON(t, result.State), before)
}

// TestDefaultExecutorReturnsOnAFault pins that the default goroutine executor returns as soon as the loop
// finds a fault, without waiting for invocations still running.
func TestDefaultExecutorReturnsOnAFault(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	defer close(release)

	runner := mustRunner(t, faultLater(), testRegistry(faultLaterHandler(release)), nil)
	loop, state := faultLaterLoop(t, runner)

	_, err := withinDeadline(t, func() (RunResult, error) { return runner.drive(t.Context(), loop, state) })
	assertInternal(t, err, "a")
}

// withinDeadline calls run, failing the test if it does not return within executorDeadline.
func withinDeadline(t *testing.T, run func() (RunResult, error)) (RunResult, error) {
	t.Helper()

	type outcome struct {
		err    error
		result RunResult
	}

	done := make(chan outcome, 1)

	go func() {
		result, err := run()
		done <- outcome{err: err, result: result}
	}()

	select {
	case finished := <-done:
		return finished.result, finished.err
	case <-time.After(executorDeadline):
		t.Fatalf("did not return within %s", executorDeadline)

		return RunResult{}, nil
	}
}

// TestNothingIsPreparedAfterAFault pins that once a fault is found, no further invocation is even prepared:
// c and d both become ready when b is answered, c is prepared before a, whose nested run has no loop, is
// remounted, and d, after it in plan order, is not, so its resources are never selected.
func TestNothingIsPreparedAfterAFault(t *testing.T) {
	t.Parallel()

	spec := &wfSpec{
		inputs: []string{subIn},
		steps: []stepSpec{
			leafSpec(stepC, stepB+"/"+portA),
			subStepSpec(stepA, subIn, subWorkflow(subURI, nil)),
			leafSpec("d", stepB+"/"+portA),
			leafSpec(stepB, subIn),
		},
		outputs: []outSpec{{name: portFinal, sources: []string{stepC + "/" + portA}}},
	}
	fixture := nestedFixture{
		name: "around a holder", spec: spec, inputs: object(subIn, valueOne), rule: chainRule,
		gates: []string{stepB, subStep},
	}

	var selected atomic.Int64

	cfg := &Config{
		ExecuteFunc: inline(),
		SelectResources: func(request ResourceRequest, budget ResourceBudget) (Resources, error) {
			selected.Add(1)

			return DefaultSelectResources(request, budget)
		},
	}

	runner, _, suspended := suspendedAt(t, &fixture, cfg)
	state := roundTrip(t, suspended.State)

	loop, err := runner.restoreRun(t.Context(), state, pick(t, &suspended, stepB))
	if err != nil {
		t.Fatalf("restoreRun: %v", err)
	}

	clear(loop.restored)
	selected.Store(0)

	_, err = withinDeadline(t, func() (RunResult, error) { return runner.drive(t.Context(), loop, state) })
	assertInternal(t, err, "a")
	assertInt(t, "resource selections after b was answered", int(selected.Load()), 1)
}

// TestFaultFoundWhileListingIsAnError forces a fault that only the listing finds, after the outcome was
// taken: g, a leaf before a in plan order, is suspended, so the outcome's walk stops there; an answered
// failure of b stops the run before a's nested run is remounted; and the listing of what the failure
// cancelled reaches a, whose nested run has no loop. Resume fails with ErrInternal and the state it was
// given, byte for byte.
func TestFaultFoundWhileListingIsAnError(t *testing.T) {
	t.Parallel()

	spec := &wfSpec{
		inputs: []string{subIn},
		steps: []stepSpec{
			leafSpec(stepGate, subIn), subStepSpec(stepA, subIn, subWorkflow(subURI, nil)), leafSpec(stepB, subIn),
		},
		outputs: []outSpec{{name: portFinal, sources: []string{stepA + "/" + portA}}},
	}
	fixture := nestedFixture{
		name: "listing fault", spec: spec, inputs: object(subIn, valueOne), rule: chainRule,
		gates: []string{stepGate, subStep, stepB},
	}

	runner, recorder, suspended := suspendedAt(t, &fixture, &Config{ExecuteFunc: inline()})
	calls := len(recorder.inOrder())
	state := roundTrip(t, suspended.State)
	before := stateJSON(t, state)

	loop, err := runner.restoreRun(t.Context(), state, []ResumedStep{failedAt(t, &suspended, stepB)})
	if err != nil {
		t.Fatalf("restoreRun: %v", err)
	}

	clear(loop.restored)

	var result RunResult

	noPanic(t, func() {
		result, err = withinDeadline(t, func() (RunResult, error) { return runner.drive(t.Context(), loop, state) })
	})

	assertInternal(t, err, "nested state without a nested run: a")
	assertDeepEqual(t, "returned state", stateJSON(t, result.State), before)
	assertDeepEqual(t, "given state", stateJSON(t, state), before)
	assertInt(t, "handler calls", len(recorder.inOrder())-calls, 0)
}

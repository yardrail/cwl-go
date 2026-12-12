package cwlexec

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// loopAndBatch is a scatter of shards over review → work beside refine, F4's loop over work → review → bump:
// batch first in plan order. Every review suspends.
func loopAndBatch() nestedFixture {
	refine := loopBody(cwlcore.LoopLastIteration).spec.steps[0]
	spec := &wfSpec{
		inputs: []string{subIn, randomList},
		steps: []stepSpec{
			{
				name: stepShards, run: chainBody(stepReview, stepWork), scatter: []string{subIn},
				in: []inSpec{{name: subIn, sources: []string{randomList}}}, out: []string{portA},
			},
			refine,
		},
		outputs: []outSpec{
			{name: portFinal, sources: []string{stepRefine + "/" + portA}},
			{name: portSeen, sources: []string{stepShards + "/" + portA}},
		},
	}

	return nestedFixture{
		name: "loop and batch", spec: spec, inputs: object(subIn, int64(0), randomList, list("p", "q")),
		rule: chainRule, gates: []string{stepReview},
	}
}

// reviewOf answers the review of shard of F3 over three values.
func reviewOf(shard int) ResumedStep {
	return ResumedStep{
		Outputs: object(portA, fmt.Sprintf("x%d", shard)), StepID: stepReview, Status: StatusSuccess,
		Parent: StepPath{{StepID: stepNested, ScatterIndex: []int{shard}}},
	}
}

// orderCaseOf is an ordering fixture over a nested fixture.
func orderCaseOf(name string, fixture nestedFixture) orderCase {
	return orderCase{
		handler: fixture.handler(&callRecorder{}), spec: fixture.spec, inputs: fixture.inputs, name: name,
	}
}

// nestedResumeOrderCases are fixtures with nested runs that suspend, resumed by path. Their goldens pin what
// a replaying host depends on across a Resume: the batches, the order suspensions are listed in, and the
// bytes of the state.
func nestedResumeOrderCases() []orderCase {
	both := orderCaseOf("nested resume", mixed())
	both.resumes = [][]ResumedStep{
		{
			{
				StepID:  subStep,
				Status:  StatusSuccess,
				Outputs: object(portA, valueOne),
				Parent:  StepPath{{StepID: stepNested}},
			},
			{StepID: stepGate, Status: StatusSuccess, Outputs: object(portA, valueOne)},
		},
	}

	partial := orderCaseOf("nested resume partial", scatterReview(3))
	partial.resumes = [][]ResumedStep{{reviewOf(1)}, {reviewOf(2), reviewOf(0)}}

	loop := orderCaseOf("nested resume loop", loopAndBatch())
	loop.answerAll = true

	capped := orderCaseOf("nested resume MaxParallel 1", scatterReview(3))
	capped.parallel = 1
	capped.resumes = [][]ResumedStep{{reviewOf(0), reviewOf(1), reviewOf(2)}}

	return []orderCase{both, partial, loop, capped}
}

// TestNestedResumeDispatchOrder pins dispatch order, suspension order and state across Resumes of nested
// runs, under a serial ExecuteFunc and the default goroutine loop.
func TestNestedResumeDispatchOrder(t *testing.T) {
	t.Parallel()

	for _, tc := range nestedResumeOrderCases() {
		for _, mode := range []dispatchMode{serialExecuteFunc, goroutineLoop} {
			t.Run(tc.name+", "+string(mode), func(t *testing.T) {
				t.Parallel()

				checkOrderCase(t, &tc, mode)
			})
		}
	}
}

// TestSuspensionOrderIsStable pins that what the goldens record does not depend on the order work completes
// in: twenty runs of each nested fixture under the default goroutine loop give the same suspensions and the
// same state in every segment, and a Resume with nothing between two segments changes neither.
func TestSuspensionOrderIsStable(t *testing.T) {
	t.Parallel()

	for _, tc := range append(nestedResumeOrderCases(), nestedOrderCases()...) {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			runner := mustRunner(t, tc.spec, testRegistry(tc.handler), &Config{MaxParallel: tc.parallel})

			var first []string

			for range 20 {
				trace := stableTrace(t, runner, &tc)
				if first == nil {
					first = trace
				}

				assertDeepEqual(t, "segments", trace, first)
			}
		})
	}
}

// stableTrace drives tc through its segments, checking between two that a Resume with nothing changes
// neither the suspensions nor the state, and returns the suspensions and state of every segment.
func stableTrace(t *testing.T, runner *Runner, tc *orderCase) []string {
	t.Helper()

	var (
		trace  []string
		result RunResult
	)

	for index := 0; tc.more(index, &result); index++ {
		result = runSegment(t, runner, tc, index, &result)
		trace = append(trace, fmt.Sprint(listedPaths(&result)), stateJSON(t, result.State))

		if result.Status != StatusSuspended {
			continue
		}

		again := mustResume(t, runner, result.State, nil)
		assertPaths(t, "listed after an empty resume", listedPaths(&again), listedPaths(&result))
		assertDeepEqual(t, "state after an empty resume", stateJSON(t, again.State), stateJSON(t, result.State))
	}

	return trace
}

// segmentLog records, per ExecuteFunc call, the IDs of the invocations it was handed.
type segmentLog struct {
	ids [][]int
}

// executor is a serial ExecuteFunc recording the IDs of each call's invocations.
func (s *segmentLog) executor(loop *DispatchLoop) error {
	s.ids = append(s.ids, nil)

	return serialRun(loop, func(invocation StepInvocation) {
		s.ids[len(s.ids)-1] = append(s.ids[len(s.ids)-1], invocation.ID())
	})
}

// handedOut counts the invocations handed out over every call.
func (s *segmentLog) handedOut() int {
	count := 0
	for _, ids := range s.ids {
		count += len(ids)
	}

	return count
}

// TestExecuteFuncIsCalledOncePerNestedResume pins the single dispatch loop across Resumes of nested runs:
// one ExecuteFunc call per Run and per Resume, handing out only invocations that run a handler, with IDs
// numbered from 0 in each call.
func TestExecuteFuncIsCalledOncePerNestedResume(t *testing.T) {
	t.Parallel()

	for _, fixture := range []nestedFixture{scatterReview(2), scatterLoop()} {
		t.Run(fixture.name, func(t *testing.T) {
			t.Parallel()

			segments := &segmentLog{}
			runner, recorder := fixture.runner(t, &Config{ExecuteFunc: segments.executor})
			run := driveAll(t, runner, new(mustRun(t, runner, fixture.inputs)))

			assertDeepEqual(t, "status", run.last.Status, StatusSuccess)
			assertInt(t, "ExecuteFunc calls", len(segments.ids), len(run.listed)+1)
			assertInt(t, "invocations handed out", segments.handedOut(), len(recorder.inOrder()))

			for segment, ids := range segments.ids {
				for index, id := range ids {
					assertInt(t, fmt.Sprintf("segment %d, invocation %d", segment, index), id, index)
				}
			}
		})
	}
}

// serialRun drives loop like serialExecutor, calling seen with each invocation before running it.
func serialRun(loop *DispatchLoop, seen func(StepInvocation)) error {
	for {
		pending := loop.Pending()
		if len(pending) == 0 && loop.InFlight() == 0 {
			return nil
		}

		for _, invocation := range pending {
			seen(invocation)

			result, err := invocation.Run(context.Background())
			loop.Complete(invocation.ID(), result, err)
		}
	}
}

// TestRestoredRunsRespectMaxParallel pins that nested runs a Resume continues are held to MaxParallel like
// any others, under every executor shape.
func TestRestoredRunsRespectMaxParallel(t *testing.T) {
	t.Parallel()

	for _, shape := range executorShapes() {
		for _, limit := range []int{1, 2, 3} {
			t.Run(fmt.Sprintf("%s, MaxParallel %d", shape.name, limit), func(t *testing.T) {
				t.Parallel()

				probe := &concurrencyProbe{}
				fixture := probed(scatterReview(4), probe)

				runner, _, suspended := suspendedAt(
					t,
					&fixture,
					&Config{ExecuteFunc: shape.build(), MaxParallel: limit},
				)
				result := resumeWithin(t, runner, &suspended)

				assertDeepEqual(t, "final", result.Outputs[portFinal], list("x0", "x1", "x2", "x3"))

				if probe.observed() > limit {
					t.Fatalf("%d invocations in flight at once, want at most %d", probe.observed(), limit)
				}
			})
		}
	}
}

// probed is fixture with every leaf call held open a little while, and observed by probe.
func probed(fixture nestedFixture, probe *concurrencyProbe) nestedFixture {
	rule := fixture.rule
	fixture.rule = func(call *StepCall) any {
		probe.enter()
		defer probe.leave()

		time.Sleep(2 * time.Millisecond)

		return rule(call)
	}

	return fixture
}

// resumeWithin answers every suspension of suspended, failing the test if the Resume errs or takes longer
// than executorDeadline.
func resumeWithin(t *testing.T, runner *Runner, suspended *RunResult) RunResult {
	t.Helper()

	answers := answerAll(t, suspended)
	done := make(chan RunResult, 1)
	failed := make(chan error, 1)

	go func() {
		result, err := runner.Resume(context.Background(), suspended.State, answers)
		if err != nil {
			failed <- err

			return
		}

		done <- result
	}()

	select {
	case result := <-done:
		return result
	case err := <-failed:
		t.Fatalf("Resume: %v", err)
	case <-time.After(executorDeadline):
		t.Fatalf("Resume did not finish within %s", executorDeadline)
	}

	return RunResult{}
}

// failAt fails the calls of step and answers every other call with handler.
func failAt(
	step string,
	handler func(context.Context, *StepCall) (Result, error),
) func(context.Context, *StepCall) (Result, error) {
	return func(ctx context.Context, call *StepCall) (Result, error) {
		if call.StepID == step {
			return PermanentFail(errLeafRefused)
		}

		return handler(ctx, call)
	}
}

// TestStopRulesAcrossAResume pins OnErrorStop across a Resume. An answered failure stops the run before a
// restored nested run is continued; the state keeps that run's progress, answers included; nothing it
// answered is cancelled; and the failed state cannot be resumed.
func TestStopRulesAcrossAResume(t *testing.T) {
	t.Parallel()

	fixture := siblings(chainBody(stepReview, stepWork), stepReview)
	runner, recorder, suspended := suspendedAt(t, &fixture, &Config{ExecuteFunc: inline()})

	failedB := pick(t, &suspended, stepB)[0]
	failedB.Status, failedB.Outputs = StatusPermanentFail, nil

	failed, err := runner.Resume(t.Context(), suspended.State, append(pick(t, &suspended, pathAReview), failedB))
	if err == nil || !errors.Is(err, ErrStepFailed) {
		t.Fatalf("Resume error = %v, want b's failure", err)
	}

	assertDeepEqual(t, "calls", recorder.inOrder(), []string{stepB, pathAReview})

	holder := failed.State.steps[stepA].Jobs[0]
	if holder.Status != "" || holder.Nested == nil || holder.Nested.steps[stepReview].Status != StatusSuccess {
		t.Fatalf("a = %s, want pending with its nested run holding the answer", marshalled(t, &holder))
	}

	assertPaths(t, "cancelled", cancelledPaths(&failed), nil)
	assertResumeStopped(t, runner, &failed)
}

// TestStoppedResumeFinishesWorkInFlight pins that a nested run a Resume continued, which has handed out work
// by the time another step fails, runs to the end and is recorded.
func TestStoppedResumeFinishesWorkInFlight(t *testing.T) {
	t.Parallel()

	fixture := siblings(chainBody(stepReview, stepWork), stepReview)
	fixture.spec.steps = append(fixture.spec.steps, leafSpec(stepC, stepB+"/"+portA))

	recorder := &callRecorder{}
	runner := mustRunner(t, fixture.spec, testRegistry(failAt(stepC, fixture.handler(recorder))),
		&Config{ExecuteFunc: inline(), MaxParallel: 2})
	suspended := mustRun(t, runner, fixture.inputs)

	result, err := runner.Resume(t.Context(), suspended.State, answerAll(t, &suspended))
	assertErrorIs(t, "Resume", err, errLeafRefused)
	assertDeepEqual(t, "a", result.State.steps[stepA].Status, StatusSuccess)
	assertDeepEqual(t, "calls", recorder.inOrder(), []string{stepB, pathAReview, "a/work"})
}

// TestAbandonedRestoredRunsKeepTheirState pins that nested runs a Resume restored but a stop kept from
// handing out work keep their state, answers included, cancel nothing, and that the failed state cannot be
// resumed.
func TestAbandonedRestoredRunsKeepTheirState(t *testing.T) {
	t.Parallel()

	fixture := scatterReview(3)
	fixture.spec.steps = append(fixture.spec.steps, leafSpec(stepB, subIn), leafSpec(stepC, stepB+"/"+portA))
	fixture.gates = append(fixture.gates, stepB)

	recorder := &callRecorder{}
	runner := mustRunner(t, fixture.spec, testRegistry(failAt(stepC, fixture.handler(recorder))),
		&Config{ExecuteFunc: inline(), MaxParallel: 1})
	suspended := mustRun(t, runner, fixture.inputs)

	failed, err := runner.Resume(t.Context(), suspended.State, answerAll(t, &suspended))
	assertErrorIs(t, "Resume", err, errLeafRefused)

	for shard := range 3 {
		job := failed.State.steps[stepNested].Jobs[shard]
		if job.Status != "" || job.Nested == nil || job.Nested.steps[stepReview].Status != StatusSuccess {
			t.Errorf("shard %d = %s, want pending with its answered nested run", shard, marshalled(t, &job))
		}
	}

	assertPaths(t, "cancelled", cancelledPaths(&failed), nil)
	assertInt(t, "work calls", countCalls(recorder, stepWork), 0)
	assertResumeStopped(t, runner, &failed)
}

// countCalls counts the recorded calls of step, at any depth.
func countCalls(recorder *callRecorder, step string) int {
	count := 0

	for _, path := range recorder.inOrder() {
		parsed, err := ParseStepPath(path)
		if err == nil && parsed[len(parsed)-1].StepID == step {
			count++
		}
	}

	return count
}

// TestCancelledResume pins that a Resume cancelled while restored nested runs are in progress returns a
// state that carries their progress: resuming it runs each remaining leaf once.
func TestCancelledResume(t *testing.T) {
	t.Parallel()

	fixture := scatterReview(3)
	ctx, cancel := context.WithCancel(t.Context())

	defer cancel()

	rule := fixture.rule
	fixture.rule = func(call *StepCall) any {
		if call.StepID == stepWork {
			cancel()
		}

		return rule(call)
	}

	runner, recorder, suspended := suspendedAt(t, &fixture, &Config{ExecuteFunc: inline(), MaxParallel: 1})

	cancelled, err := runner.Resume(ctx, suspended.State, answerAll(t, &suspended))
	assertErrorIs(t, "Resume", err, context.Canceled)
	assertInt(t, "work calls before the cancel", countCalls(recorder, stepWork), 1)

	if !hasNested(&cancelled.State) {
		t.Fatal("the cancelled state carries no nested run")
	}

	fixture.rule = rule
	done := mustResume(t, runner, cancelled.State, nil)

	assertDeepEqual(t, "final", done.Outputs[portFinal], list("x0", "x1", "x2"))
	assertInt(t, "work calls", countCalls(recorder, stepWork), 3)
}

// TestInterruptedNestedRunContinues pins that a run cancelled inside a nested run returns a state carrying
// the nested run's finished steps, and that resuming it with nothing runs only the rest.
func TestInterruptedNestedRunContinues(t *testing.T) {
	t.Parallel()

	cases := []struct {
		spec      *wfSpec
		inputs    map[string]any
		name      string
		wantCalls []string
	}{
		{
			name:      "interrupted one level down",
			spec:      outerSpec(chainBody(stepFirst, stepSecond), nil),
			inputs:    object(subIn, valueOne),
			wantCalls: []string{"nested/first", "nested/second"},
		},
		{
			name:      "interrupted two levels down",
			spec:      outerSpec(subWorkflow(midURI, chainBody(stepFirst, stepSecond)), nil),
			inputs:    object(subIn, valueOne),
			wantCalls: []string{"nested/inner/first", "nested/inner/second"},
		},
		{
			name: "interrupted in a shard", spec: outerSpec(chainBody(stepFirst, stepSecond), []string{subIn}),
			inputs:    object(subIn, list("p", "q")),
			wantCalls: []string{"nested[0]/first", "nested[1]/first", "nested[0]/second", "nested[1]/second"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			interrupted, runner, recorder := interruptAtFirst(t, tc.spec, tc.inputs)

			if !hasNested(&interrupted.State) {
				t.Fatalf("the interrupted state carries no nested run: %s", stateJSON(t, interrupted.State))
			}

			done := mustResume(t, runner, interrupted.State, nil)

			assertDeepEqual(t, "status", done.Status, StatusSuccess)
			assertDeepEqual(t, "calls", recorder.inOrder(), tc.wantCalls)
		})
	}
}

// interruptAtFirst runs spec under a serial ExecuteFunc, cancelling the run from the first call of first.
func interruptAtFirst(t *testing.T, spec *wfSpec, inputs map[string]any) (RunResult, *Runner, *callRecorder) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())

	defer cancel()

	var once sync.Once

	recorder := &callRecorder{}
	handler := recorder.wrap(func(_ context.Context, call *StepCall) (Result, error) {
		if call.StepID == stepFirst {
			once.Do(cancel)
		}

		return Success(object(portA, call.Inputs[subIn]))
	})

	runner := mustRunner(t, spec, testRegistry(handler), &Config{ExecuteFunc: inline()})

	interrupted, err := runner.Run(ctx, inputs)
	assertErrorIs(t, "Run", err, context.Canceled)

	return interrupted, runner, recorder
}

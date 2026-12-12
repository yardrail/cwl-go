package cwlexec

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// Paths of the scattered F6 fixture.
const (
	pathShard0Left  = "nested[0]/left"
	pathShard0Right = "nested[0]/right"
	pathShard1Left  = "nested[1]/left"
	pathShard1Right = "nested[1]/right"
)

// scatteredLeaves is F6 scattered over two values: four leaves suspend, two per shard.
func scatteredLeaves() nestedFixture {
	fixture := twoLeaves()
	fixture.name = "F6 scattered"
	fixture.spec.steps[0].scatter = []string{subIn}
	fixture.inputs = object(subIn, list("p", "q"))

	return fixture
}

// failedAt answers the listed suspension at path as permanently failed.
func failedAt(t *testing.T, result *RunResult, path string) ResumedStep {
	t.Helper()

	failed := pick(t, result, path)[0]
	failed.Status, failed.Outputs = StatusPermanentFail, nil

	return failed
}

// answerPlan is one way of answering the suspensions of the scattered F6 fixture: the calls, each a list
// of paths, the one at pathShard0Left answered as failed, every other with success.
type answerPlan struct {
	name  string
	calls [][]string
}

// answerPlans answer every suspension of scatteredLeaves, failing nested[0]/left, in different orders and
// groupings.
func answerPlans() []answerPlan {
	return []answerPlan{
		{
			name:  "failure first",
			calls: [][]string{{pathShard0Left}, {pathShard0Right}, {pathShard1Left, pathShard1Right}},
		},
		{
			name:  "failure last",
			calls: [][]string{{pathShard0Right}, {pathShard1Left, pathShard1Right}, {pathShard0Left}},
		},
		{
			name:  "all in one call",
			calls: [][]string{{pathShard1Right, pathShard0Left, pathShard1Left, pathShard0Right}},
		},
		{
			name:  "failure with its sibling",
			calls: [][]string{{pathShard0Left, pathShard0Right}, {pathShard1Left, pathShard1Right}},
		},
	}
}

// TestFailedAnswerKeepsSiblingSuspensions pins that a failing answer for one leaf of a nested run never
// drops the run's other suspensions, whatever the order of the answers or their grouping into calls. Under
// OnErrorContinue the subworkflow step waits: they stay listed until every one is answered, then the run
// fails. Under OnErrorStop the run fails in the call that carries the failure, listing every suspension
// still open as cancelled, and refuses to be resumed after.
func TestFailedAnswerKeepsSiblingSuspensions(t *testing.T) {
	t.Parallel()

	for _, plan := range answerPlans() {
		for _, shape := range defaultAndSerial() {
			t.Run("continue, "+plan.name+", "+shape.name, func(t *testing.T) {
				t.Parallel()

				checkAnswerPlan(t, plan, shapeConfig(shape, &Config{OnError: OnErrorContinue}))
			})

			t.Run("stop, "+plan.name+", "+shape.name, func(t *testing.T) {
				t.Parallel()

				checkStoppingPlan(t, plan, shapeConfig(shape, &Config{OnError: OnErrorStop}))
			})
		}
	}
}

// checkAnswerPlan answers the scattered F6 fixture by plan under OnErrorContinue: after each call but the
// last, exactly the suspensions not answered yet are listed, in order, and the run ends failed with the
// failing leaf's error, having called join for the shard that did not fail only.
func checkAnswerPlan(t *testing.T, plan answerPlan, cfg *Config) {
	t.Helper()

	fixture := scatteredLeaves()
	runner, recorder, result := suspendedAt(t, &fixture, cfg)
	left := listedPaths(&result)

	var err error

	for index, call := range plan.calls {
		for _, path := range call {
			left = slicesDelete(left, path)
		}

		result, err = runner.Resume(t.Context(), roundTrip(t, result.State), planAnswers(t, &result, call))

		if index < len(plan.calls)-1 {
			if err != nil {
				t.Fatalf("call %d: %v", index, err)
			}

			assertPaths(t, "listed after call "+strings.Join(call, ","), listedPaths(&result), left)
		}
	}

	if err == nil || !strings.Contains(err.Error(), "resumed with status") {
		t.Fatalf("final error = %v, want the failed leaf's", err)
	}

	assertDeepEqual(t, "status", result.Status, StatusPermanentFail)
	assertDeepEqual(t, "join calls", countCalls(recorder, stepJoin), 1)
}

// checkStoppingPlan answers the scattered F6 fixture by plan under OnErrorStop, up to the call carrying the
// failure: the calls before it list exactly the suspensions not answered yet; that call fails the run with
// the failing leaf's error, listing nothing and cancelling exactly the rest; and the failed state cannot be
// resumed.
func checkStoppingPlan(t *testing.T, plan answerPlan, cfg *Config) {
	t.Helper()

	fixture := scatteredLeaves()
	runner, _, result := suspendedAt(t, &fixture, cfg)
	left := listedPaths(&result)

	for _, call := range plan.calls {
		for _, path := range call {
			left = slicesDelete(left, path)
		}

		next, err := runner.Resume(t.Context(), roundTrip(t, result.State), planAnswers(t, &result, call))
		if !slices.Contains(call, pathShard0Left) {
			if err != nil {
				t.Fatalf("call %v: %v", call, err)
			}

			assertPaths(t, "listed after call "+strings.Join(call, ","), listedPaths(&next), left)
			result = next

			continue
		}

		if err == nil || !strings.Contains(err.Error(), "resumed with status") {
			t.Fatalf("error = %v, want the failed leaf's", err)
		}

		assertDeepEqual(t, "status", next.Status, StatusPermanentFail)
		assertPaths(t, "listed", listedPaths(&next), nil)
		assertPaths(t, "cancelled", cancelledPaths(&next), left)
		assertResumeStopped(t, runner, &next)

		return
	}

	t.Fatal("the plan never failed the run")
}

// assertResumeStopped checks that resuming a failed state under OnErrorStop fails with ErrRunStopped, lists
// the suspensions the failure cancelled again, and hands the state back unchanged.
func assertResumeStopped(t *testing.T, runner *Runner, failed *RunResult) {
	t.Helper()

	before := stateJSON(t, failed.State)

	result, err := runner.Resume(t.Context(), failed.State, nil)
	assertErrorIs(t, "Resume of a failed state", err, ErrRunStopped)
	assertPaths(t, "cancelled by the refused Resume", cancelledPaths(&result), cancelledPaths(failed))
	assertDeepEqual(t, "returned state", stateJSON(t, result.State), before)
	assertDeepEqual(t, "given state", stateJSON(t, failed.State), before)
}

// planAnswers answers the suspensions at paths, failing the one at pathShard0Left.
func planAnswers(t *testing.T, result *RunResult, paths []string) []ResumedStep {
	t.Helper()

	answers := make([]ResumedStep, 0, len(paths))

	for _, path := range paths {
		if path == pathShard0Left {
			answers = append(answers, failedAt(t, result, path))
		} else {
			answers = append(answers, pick(t, result, path)...)
		}
	}

	return answers
}

// slicesDelete returns paths without path.
func slicesDelete(paths []string, path string) []string {
	kept := make([]string, 0, len(paths))

	for _, other := range paths {
		if other != path {
			kept = append(kept, other)
		}
	}

	return kept
}

// failingBody is a workflow whose step a fails, whose step b succeeds and is read by c, and whose step d
// suspends.
func failingBody() *cwlcore.Workflow {
	return buildWorkflow(&wfSpec{
		inputs: []string{subIn},
		steps: []stepSpec{
			leafSpec(stepA, subIn), leafSpec(stepB, subIn), leafSpec(stepC, stepB+"/"+portA), leafSpec("d", subIn),
		},
		outputs: []outSpec{{name: portA, sources: []string{"d/" + portA}}},
	})
}

// TestNestedFailureCancelsUnderStop pins that a failure in a nested run under OnErrorStop fails the run in
// the same call, though the nested run still has a suspended invocation, which is listed as cancelled; c,
// which became ready after a failed, never runs; and the failed state cannot be resumed.
func TestNestedFailureCancelsUnderStop(t *testing.T) {
	t.Parallel()

	fixture := nestedFixture{
		name: "failing body", spec: outerSpec(failingBody(), nil), inputs: object(subIn, valueOne), rule: chainRule,
		gates: []string{"d"},
	}

	recorder := &callRecorder{}
	runner := mustRunner(t, fixture.spec, testRegistry(failAt(stepA, fixture.handler(recorder))),
		&Config{ExecuteFunc: inline()})

	failed, err := runner.Run(t.Context(), fixture.inputs)
	assertErrorIs(t, "Run", err, errLeafRefused)
	assertPaths(t, "listed", listedPaths(&failed), nil)
	assertPaths(t, "cancelled", cancelledPaths(&failed), []string{"nested/d"})
	assertResumeStopped(t, runner, &failed)

	if called(recorder, "nested/c") {
		t.Errorf("calls %v: c started after a failed under OnErrorStop", recorder.inOrder())
	}
}

// TestFlatAnswerToANestedRunNeedsReplaceNested pins that an answer addressed to a subworkflow-step
// invocation holding a nested run is refused unless it sets ReplaceNested, so an address that lost a
// segment cannot silently discard the nested run; and that ReplaceNested on any other invocation is
// refused too.
func TestFlatAnswerToANestedRunNeedsReplaceNested(t *testing.T) {
	t.Parallel()

	cases := []struct {
		fixture  nestedFixture
		resumed  ResumedStep
		name     string
		wantText string
	}{
		{
			name: "segment lost from a two-level path", fixture: twoLevels(), wantText: "nested/inner",
			resumed: ResumedStep{
				StepID:  subStep,
				Status:  StatusSuccess,
				Outputs: object(portA, "oops"),
				Parent:  StepPath{{StepID: stepNested}},
			},
		},
		{
			name: "flat answer at the top", fixture: oneLevel(), wantText: "ReplaceNested",
			resumed: ResumedStep{StepID: stepNested, Status: StatusSuccess, Outputs: object(portA, valueFlat)},
		},
		{
			name: "ReplaceNested on a leaf", fixture: oneLevel(), wantText: "no nested run to replace",
			resumed: ResumedStep{
				StepID: subStep, Status: StatusSuccess, Outputs: object(portA, valueFlat),
				Parent: StepPath{{StepID: stepNested}}, ReplaceNested: true,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			runner, recorder, suspended := suspendedAt(t, &tc.fixture, nil)
			before, calls := stateJSON(t, suspended.State), len(recorder.inOrder())

			result, err := runner.Resume(t.Context(), suspended.State, []ResumedStep{tc.resumed})

			assertErrorIs(t, "Resume", err, ErrNoSuspension)
			assertNames(t, err, "resumed step "+tc.resumed.Path().String(), tc.wantText)
			assertDeepEqual(t, "returned state", stateJSON(t, result.State), before)
			assertInt(t, "handler calls", len(recorder.inOrder()), calls)
		})
	}
}

// renamedInner is subWorkflow(base, nil) with its step renamed from inner to renamed.
func renamedInner(base string) *cwlcore.Workflow {
	body := subWorkflow(base, nil)
	rename := func(id string) string { return strings.Replace(id, base+"/"+subStep, base+"/renamed", 1) }
	body.Steps[0].ID = rename(body.Steps[0].ID)
	body.Steps[0].In[0].ID = rename(body.Steps[0].In[0].ID)
	body.Steps[0].Out[0].ID = rename(body.Steps[0].Out[0].ID)
	body.Outputs[0].OutputSource[0] = rename(body.Outputs[0].OutputSource[0])

	return body
}

// TestResumeRejectsUnknownStepRecords pins that a state recording a step its workflow does not have, at the
// top level or in a nested state, is a mismatch, not a record to ignore.
func TestResumeRejectsUnknownStepRecords(t *testing.T) {
	t.Parallel()

	cases := []struct {
		fixture nestedFixture
		changed *wfSpec
		name    string
	}{
		{name: "nested step renamed", fixture: oneLevel(), changed: outerSpec(renamedInner(subURI), nil)},
		{
			name: "top-level step renamed", fixture: mixed(),
			changed: func() *wfSpec {
				spec := mixed().spec
				spec.steps[0].name = "renamed"
				spec.steps[2].in[0].sources = []string{"renamed/" + portA}

				return spec
			}(),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, _, suspended := suspendedAt(t, &tc.fixture, nil)
			recorder := &callRecorder{}
			changed := mustRunner(t, tc.changed, testRegistry(recorder.wrap(echoLeafCall)), nil)

			result, err := changed.Resume(t.Context(), roundTrip(t, suspended.State), nil)
			assertErrorIs(t, "Resume", err, ErrStateMismatch)
			assertDeepEqual(t, "status", result.Status, StatusPermanentFail)
			assertInt(t, "handler calls", len(recorder.inOrder()), 0)
		})
	}
}

// TestResumeRejectsANullStepRecord pins that a step record decoded from null, at the top level or in a
// nested state, is a mismatch, not a panic.
func TestResumeRejectsANullStepRecord(t *testing.T) {
	t.Parallel()

	for name, encoded := range map[string]string{
		"null at the top": `{"inputs":{"x":"one"},"steps":{"nested":null},"version":2}`,
		"null in a nested state": `{"inputs":{"x":"one"},"steps":{"nested":{"jobs":[{"status":"suspended",` +
			`"nested":{"inputs":{"x":"one"},"steps":{"inner":null},"version":2}}],"started":true}},"version":2}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fixture := oneLevel()
			runner, _ := fixture.runner(t, nil)

			_, err := runner.Resume(t.Context(), decodedState(t, encoded), nil)
			assertErrorIs(t, "Resume", err, ErrStateMismatch)
		})
	}
}

// TestListedSuspensionsShareNothing pins that each listed suspension owns its address: changing one's Parent
// or ScatterIndex changes no other, nor what the run lists next.
func TestListedSuspensionsShareNothing(t *testing.T) {
	t.Parallel()

	fixture := innerScatter()
	runner, _, suspended := suspendedAt(t, &fixture, nil)
	want := listedPaths(&suspended)

	first := &suspended.Suspensions[0]
	first.Parent[0].StepID = "not the parent"
	first.ScatterIndex[0] = 9

	assertPaths(t, "the others", listedPaths(&suspended)[1:], want[1:])

	again := mustResume(t, runner, suspended.State, nil)
	assertPaths(t, "listed next", listedPaths(&again), want)
}

// TestTopLevelFailureBesideASuspension pins the rule at the top level of a document without subworkflows: a
// run whose step failed beside a suspended one waits for it under OnErrorContinue, and under OnErrorStop
// fails at once, cancelling it.
func TestTopLevelFailureBesideASuspension(t *testing.T) {
	t.Parallel()

	t.Run("continue", func(t *testing.T) {
		t.Parallel()

		recorder := &callRecorder{}
		cfg := &Config{OnError: OnErrorContinue}
		runner := mustRunner(t, diamondWorkflow(), testRegistry(recorder.wrap(gateAndFail())), cfg)

		first := mustRun(t, runner, object("x", "seed"))
		assertPaths(t, "listed", listedPaths(&first), []string{stepLeft})

		resumed := []ResumedStep{first.Suspensions[0].Resumed(StatusSuccess, object(portA, "approved"))}
		result, err := runner.Resume(t.Context(), roundTrip(t, first.State), resumed)
		assertErrorIs(t, "Resume", err, ErrStepFailed)
		assertPaths(t, "cancelled", cancelledPaths(&result), nil)

		if called(recorder, stepJoin) {
			t.Errorf("calls %v: join ran although right failed", recorder.inOrder())
		}
	})

	t.Run("stop", func(t *testing.T) {
		t.Parallel()

		runner := mustRunner(t, diamondWorkflow(), testRegistry(gateAndFail()), nil)

		failed, err := runner.Run(t.Context(), object("x", "seed"))
		assertErrorIs(t, "Run", err, errBoom)
		assertDeepEqual(t, "status", failed.Status, StatusPermanentFail)
		assertPaths(t, "listed", listedPaths(&failed), nil)
		assertPaths(t, "cancelled", cancelledPaths(&failed), []string{stepLeft})
		assertResumeStopped(t, runner, &failed)
	})
}

// stoppedSiblings is a run of a, a workflow whose left and right suspend, beside leaves b and c, which
// suspend too.
func stoppedSiblings() nestedFixture {
	spec := &wfSpec{
		inputs: []string{subIn},
		steps: []stepSpec{
			subStepSpec(stepA, subIn, twoLeaves().spec.steps[0].run),
			leafSpec(stepB, subIn),
			leafSpec(stepC, subIn),
		},
		outputs: []outSpec{{name: portFinal, sources: []string{stepA + "/" + portA}}},
	}

	return nestedFixture{
		name: "stopped siblings", spec: spec, inputs: object(subIn, valueOne), rule: chainRule,
		gates: []string{stepLeft, stepRight, stepB, stepC},
	}
}

// TestStopCancelsAnsweredRunsSiblings pins, at the top level and one level down, that under OnErrorStop a
// failing answer sent with an answer to one leaf of a nested run cancels that leaf's unanswered sibling,
// which the halted run never continues, and every other open suspension.
func TestStopCancelsAnsweredRunsSiblings(t *testing.T) {
	t.Parallel()

	middle := buildWorkflow(&wfSpec{
		inputs:  []string{subIn},
		steps:   []stepSpec{subStepSpec("g", subIn, twoLeaves().spec.steps[0].run), leafSpec(stepB, subIn)},
		outputs: []outSpec{{name: portA, sources: []string{"g/" + portA}}},
	})

	cases := []struct {
		fixture       nestedFixture
		name          string
		failed        string
		answered      string
		wantCancelled []string
	}{
		{
			name: "failed at the top", fixture: stoppedSiblings(), failed: stepB, answered: "a/left",
			wantCancelled: []string{"a/right", stepC},
		},
		{
			name: "one level down",
			fixture: nestedFixture{
				name: "stopped nested", spec: outerSpec(middle, []string{subIn}), inputs: object(subIn, list("p", "q")),
				rule: chainRule, gates: []string{stepLeft, stepRight, stepB},
			},
			failed: "nested[0]/b", answered: "nested[0]/g/left",
			wantCancelled: []string{"nested[0]/g/right", "nested[1]/g/left", "nested[1]/g/right", "nested[1]/b"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			runner, _, first := suspendedAt(t, &tc.fixture, &Config{ExecuteFunc: inline()})
			answers := append(pick(t, &first, tc.answered), failedAt(t, &first, tc.failed))

			failed, err := runner.Resume(t.Context(), roundTrip(t, first.State), answers)
			assertErrorIs(t, "Resume", err, ErrStepFailed)
			assertPaths(t, "listed", listedPaths(&failed), nil)
			assertPaths(t, "cancelled", cancelledPaths(&failed), tc.wantCancelled)
			assertResumeStopped(t, runner, &failed)
		})
	}
}

// TestCutShortRunListsItsSuspensionAsCancelled pins that a nested run the dispatch loop cut short under
// OnErrorStop, after its leaf suspended, lists that leaf as cancelled: b fails beside a/left, a's nested
// g, held back by the cap, is abandoned, which cuts a short.
func TestCutShortRunListsItsSuspensionAsCancelled(t *testing.T) {
	t.Parallel()

	middle := buildWorkflow(&wfSpec{
		inputs:  []string{subIn},
		steps:   []stepSpec{leafSpec(stepLeft, subIn), subStepSpec("g", subIn, subWorkflow(innerURI, nil))},
		outputs: []outSpec{{name: portA, sources: []string{stepLeft + "/" + portA}}},
	})
	spec := &wfSpec{
		inputs:  []string{subIn},
		steps:   []stepSpec{leafSpec(stepB, subIn), subStepSpec(stepA, subIn, middle)},
		outputs: []outSpec{{name: portFinal, sources: []string{stepA + "/" + portA}}},
	}
	fixture := nestedFixture{
		name: "cut short", spec: spec, inputs: object(subIn, valueOne), rule: chainRule, gates: []string{stepLeft},
	}

	runner := mustRunner(t, fixture.spec, testRegistry(failAt(stepB, fixture.handler(&callRecorder{}))),
		&Config{ExecuteFunc: inline(), MaxParallel: 2})

	failed, err := runner.Run(t.Context(), fixture.inputs)
	assertErrorIs(t, "Run", err, errLeafRefused)
	assertPaths(t, "cancelled", cancelledPaths(&failed), []string{"a/left"})
}

// TestOnErrorIsTheRunsOwn pins that a run follows one policy, the top-level runner's: a nested Config
// carried by WithSubworkflows cannot change it. Under either mix, a failing answer in a nested run gives the
// outcome of the top-level policy, and the result can be resumed or is refused for good.
func TestOnErrorIsTheRunsOwn(t *testing.T) {
	t.Parallel()

	names := map[OnError]string{OnErrorStop: "stop", OnErrorContinue: "continue"}

	for _, policies := range [][2]OnError{{OnErrorContinue, OnErrorStop}, {OnErrorStop, OnErrorContinue}} {
		t.Run(names[policies[0]]+" over "+names[policies[1]], func(t *testing.T) {
			t.Parallel()

			fixture := scatteredLeaves()
			runner, _ := fixture.runner(t, &Config{OnError: policies[0], ExecuteFunc: inline()})
			ctx := WithSubworkflows(t.Context(), nil, &Config{OnError: policies[1]})

			first, err := runner.Run(ctx, fixture.inputs)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}

			failed := failedAt(t, &first, pathShard0Left)
			second, err := runner.Resume(ctx, roundTrip(t, first.State), []ResumedStep{failed})

			rest := []string{pathShard0Right, pathShard1Left, pathShard1Right}

			if policies[0] == OnErrorStop {
				assertErrorIs(t, "Resume", err, ErrStepFailed)
				assertPaths(t, "cancelled", cancelledPaths(&second), rest)

				return
			}

			assertPaths(t, "listed", listedPaths(&second), rest)

			last, err := runner.Resume(ctx, roundTrip(t, second.State), answerAll(t, &second))
			assertErrorIs(t, "Resume", err, ErrStepFailed)
			assertDeepEqual(t, "status", last.Status, StatusPermanentFail)
		})
	}
}

// failThenCancelSteps are three steps: a fails, b suspends, c cancels the run.
func failThenCancelSteps() []stepSpec {
	return []stepSpec{leafSpec(stepA, subIn), leafSpec(stepB, subIn), leafSpec(stepC, subIn)}
}

// failThenCancelAtTheTop runs failThenCancelSteps in the top-level run.
func failThenCancelAtTheTop() *wfSpec {
	return &wfSpec{
		inputs: []string{subIn}, steps: failThenCancelSteps(),
		outputs: []outSpec{{name: portFinal, sources: []string{stepC + "/" + portA}}},
	}
}

// failThenCancelNested runs failThenCancelSteps in a nested run, so the failure is recorded only in the
// nested state.
func failThenCancelNested() *wfSpec {
	return outerSpec(buildWorkflow(&wfSpec{
		inputs: []string{subIn}, steps: failThenCancelSteps(),
		outputs: []outSpec{{name: portA, sources: []string{stepC + "/" + portA}}},
	}), nil)
}

// interruptedAfterAFailure runs spec, built of failThenCancelSteps, under a serial ExecuteFunc, so the run
// ends with the context's error and a state that records a's failure and b's suspension.
func interruptedAfterAFailure(t *testing.T, spec *wfSpec) (*Runner, RunResult) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	handler := func(_ context.Context, call *StepCall) (Result, error) {
		switch call.StepID {
		case stepA:
			return PermanentFail(errLeafRefused)
		case stepB:
			return call.Suspend(leafToken, nil)
		default:
			cancel()

			return Success(object(portA, valueOne))
		}
	}

	runner := mustRunner(t, spec, testRegistry(handler), &Config{ExecuteFunc: inline()})

	interrupted, err := runner.Run(ctx, object(subIn, valueOne))
	assertErrorIs(t, "Run", err, context.Canceled)

	return runner, interrupted
}

// TestCancelledAfterAFailureReportsCancelled pins that a run cancelled under OnErrorStop after a failure
// still lists its open suspensions as cancelled, and so does every Resume of its state, which is refused,
// also when the failure is recorded only in a nested state.
func TestCancelledAfterAFailureReportsCancelled(t *testing.T) {
	t.Parallel()

	cases := []struct {
		spec func() *wfSpec
		name string
		want string
	}{
		{name: "at the top", spec: failThenCancelAtTheTop, want: stepB},
		{name: "in a nested run", spec: failThenCancelNested, want: stepNested + "/" + stepB},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			runner, interrupted := interruptedAfterAFailure(t, tc.spec())
			want := []string{tc.want}

			if recorded := interrupted.State.steps[stepNested]; recorded != nil && recorded.Status != "" {
				t.Fatalf("the failure reached the top level: %s", stateJSON(t, interrupted.State))
			}

			assertPaths(t, "cancelled by the interrupted run", cancelledPaths(&interrupted), want)

			before := stateJSON(t, interrupted.State)

			refused, err := runner.Resume(t.Context(), roundTrip(t, interrupted.State), nil)
			assertErrorIs(t, "Resume", err, ErrRunStopped)
			assertPaths(t, "cancelled by the refused Resume", cancelledPaths(&refused), want)
			assertDeepEqual(t, "returned state", stateJSON(t, refused.State), before)
		})
	}
}

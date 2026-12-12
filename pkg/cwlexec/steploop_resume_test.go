package cwlexec

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// suspendAt suspends the listed iterations of iter and counts up on every other call.
func suspendAt(iterations ...int) loopHandler {
	return func(log *callLog, call *StepCall) (Result, error) {
		if slices.Contains(iterations, call.Iteration) {
			return call.Suspend(gateToken, nil)
		}

		return countUp(log, call)
	}
}

// integral renders every whole float64 in value as int64, so values that went through a JSON round
// trip compare equal to the int64 values the fixtures produce.
func integral(value any) any {
	switch typed := value.(type) {
	case float64:
		if typed == float64(int64(typed)) {
			return int64(typed)
		}

		return typed
	case []any:
		out := make([]any, 0, len(typed))
		for _, item := range typed {
			out = append(out, integral(item))
		}

		return out
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			out[key] = integral(item)
		}

		return out
	default:
		return value
	}
}

// suspendedLoopRun runs the counter loop (n <- a while n < 4, from n = 1) under handler and requires it
// to suspend at iteration. It returns the runner and the suspended result.
func suspendedLoopRun(
	t *testing.T, log *callLog, handler loopHandler, loop *cwlcore.StepLoop, iteration int,
) (*Runner, RunResult) {
	t.Helper()

	runner := mustRunner(t, loopSpec(loop), logged(log, handler), nil)
	result := mustRun(t, runner, object(inN, int64(1)))
	assertLoopSuspended(t, log, &result, iteration)

	return runner, result
}

// assertLoopSuspended checks a result suspended at one iteration of iter: the suspension names it, and
// the state records it with the inputs the suspending call saw.
func assertLoopSuspended(t *testing.T, log *callLog, result *RunResult, iteration int) {
	t.Helper()

	if result.Status != StatusSuspended {
		t.Fatalf("status = %q, want %q", result.Status, StatusSuspended)
	}

	assertDeepEqual(t, "suspensions", result.Suspensions, []Suspension{
		{StepID: stepIter, Token: gateToken, Iteration: iteration},
	})

	restored := roundTrip(t, result.State)
	recorded := loopRecord(t, &restored, stepIter)
	assertInt(t, "recorded iteration", recorded.Iteration, iteration)

	calls := log.of(stepIter)
	last := calls[len(calls)-1]
	assertInt(t, "suspending call's iteration", last.Iteration, iteration)
	assertDeepEqual(t, "recorded inputs", integral(recorded.Inputs), integral(last.Inputs))
}

// loopResumeCase is one row of [TestLoopSuspendAndResume].
type loopResumeCase struct {
	wantErr   error
	wantFinal any
	loop      *cwlcore.StepLoop
	name      string
	suspendAt []int
	resume    []ResumedStep
	wantRan   []int
	status    Status
}

// resumeAt builds a successful resumed outcome for iteration k with a = value.
func resumeAt(iteration int, value int64) ResumedStep {
	return ResumedStep{StepID: stepIter, Iteration: iteration, Status: StatusSuccess, Outputs: object(portA, value)}
}

// resumeWith builds a resumed outcome for iteration k with only a status.
func resumeWith(iteration int, status Status) ResumedStep {
	return ResumedStep{StepID: stepIter, Iteration: iteration, Status: status}
}

// loopResumeCases is the table for [TestLoopSuspendAndResume].
func loopResumeCases() []loopResumeCase {
	last := countLoop(whenBelow4, cwlcore.LoopLastIteration)
	all := countLoop(whenBelow4, cwlcore.LoopAllIterations)

	return []loopResumeCase{
		{
			name: "first iteration, last", loop: last, suspendAt: []int{1}, resume: []ResumedStep{resumeAt(1, 2)},
			wantFinal: int64(4), wantRan: []int{1, 2, 3},
		},
		{
			name: "middle iteration, all", loop: all, suspendAt: []int{2}, resume: []ResumedStep{resumeAt(2, 3)},
			wantFinal: countingFrom2(4), wantRan: []int{1, 2, 3},
		},
		{
			name: "final iteration", loop: last, suspendAt: []int{3}, resume: []ResumedStep{resumeAt(3, 4)},
			wantFinal: int64(4), wantRan: []int{1, 2, 3},
		},
		{
			name: "two suspensions", loop: all, suspendAt: []int{1, 2},
			resume:    []ResumedStep{resumeAt(1, 2), resumeAt(2, 3)},
			wantFinal: countingFrom2(4), wantRan: []int{1, 2, 3},
		},
		{
			name: "injected outputs drive the next inputs", loop: last, suspendAt: []int{1},
			resume:    []ResumedStep{resumeAt(1, 3)},
			wantFinal: int64(4), wantRan: []int{1, 2},
		},
		{
			name: "resumed as failed", loop: last, suspendAt: []int{2},
			resume: []ResumedStep{resumeWith(2, StatusPermanentFail)},
			status: StatusPermanentFail, wantErr: ErrStepFailed, wantRan: []int{1, 2},
		},
		{
			name:      "resumed as skipped",
			loop:      whileLoop(whenBelow4, cwlcore.LoopAllIterations, defaultRule(inN, 100, portA)),
			suspendAt: []int{1}, resume: []ResumedStep{resumeWith(1, StatusSkipped)},
			wantFinal: list(nil), wantRan: []int{1},
		},
	}
}

func TestLoopSuspendAndResume(t *testing.T) {
	t.Parallel()

	for _, tc := range loopResumeCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			log := &callLog{}
			runner, result := suspendedLoopRun(t, log, suspendAt(tc.suspendAt...), tc.loop, tc.suspendAt[0])

			var err error

			for index, resumed := range tc.resume {
				if index > 0 {
					assertLoopSuspended(t, log, &result, resumed.Iteration)
				}

				result, err = runner.Resume(t.Context(), roundTrip(t, result.State), []ResumedStep{resumed})
			}

			assertLoopResumed(t, &tc, log, &result, err)
		})
	}
}

// assertLoopResumed checks the final outcome of one [TestLoopSuspendAndResume] row.
func assertLoopResumed(t *testing.T, tc *loopResumeCase, log *callLog, result *RunResult, err error) {
	t.Helper()

	if tc.wantErr != nil {
		assertErrorIs(t, "Resume", err, tc.wantErr)
	} else if err != nil {
		t.Fatalf("Resume: %v", err)
	}

	if want := cmpOr(tc.status, StatusSuccess); result.Status != want {
		t.Fatalf("status = %q, want %q", result.Status, want)
	}

	if tc.wantErr == nil {
		assertDeepEqual(t, "final", integral(result.Outputs[portFinal]), tc.wantFinal)
	}

	// Each iteration's handler ran exactly once: a resumed iteration is never dispatched again.
	assertDeepEqual(t, "iterations run", log.iterations(), tc.wantRan)
}

func TestLoopInjectedOutputsDriveTheNextInputs(t *testing.T) {
	t.Parallel()

	log := &callLog{}
	runner, suspended := suspendedLoopRun(t, log, suspendAt(1), countLoop(whenBelow4, ""), 1)

	_, err := runner.Resume(t.Context(), roundTrip(t, suspended.State), []ResumedStep{resumeAt(1, 3)})
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}

	assertDeepEqual(t, "n per iteration", integral(inputsSeen(log, inN)), list(int64(1), int64(3)))
}

func TestLoopResumeRejectsTheWrongIteration(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		resumed ResumedStep
		wantErr error
	}{
		{name: "iteration omitted", resumed: resumeAt(0, 3), wantErr: ErrNoSuspension},
		{name: "an earlier iteration", resumed: resumeAt(1, 3), wantErr: ErrNoSuspension},
		{name: "a later iteration", resumed: resumeAt(3, 3), wantErr: ErrNoSuspension},
		{
			name:    "scatter coordinates on a loop",
			resumed: ResumedStep{StepID: stepIter, Iteration: 2, ScatterIndex: []int{0}, Status: StatusSuccess},
			wantErr: ErrNoSuspension,
		},
		{name: "the suspended iteration", resumed: resumeAt(2, 3)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			runner, suspended := suspendedLoopRun(t, &callLog{}, suspendAt(2), countLoop(whenBelow4, ""), 2)

			_, err := runner.Resume(t.Context(), suspended.State, []ResumedStep{tc.resumed})
			if tc.wantErr == nil && err != nil {
				t.Fatalf("Resume: %v", err)
			}

			if tc.wantErr != nil {
				assertErrorIs(t, "Resume", err, tc.wantErr)
			}
		})
	}
}

func TestLoopRestartRedispatchesTheSameIteration(t *testing.T) {
	t.Parallel()

	_, suspended := suspendedLoopRun(t, &callLog{}, suspendAt(2), countLoop(whenBelow4, ""), 2)

	// An interrupted run leaves the slot with no outcome at all.
	interrupted := suspended.State.clone()
	interrupted.steps[stepIter].Jobs[0].Status = ""
	interrupted.steps[stepIter].Jobs[0].Suspension = nil
	restored := roundTrip(t, interrupted)
	recorded := loopRecord(t, &restored, stepIter).Inputs

	log := &callLog{}
	runner := mustRunner(t, loopSpec(countLoop(whenBelow4, "")), logged(log, countUp), nil)

	result, err := runner.Resume(t.Context(), restored, nil)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}

	assertDeepEqual(t, "final", integral(result.Outputs[portFinal]), int64(4))
	assertDeepEqual(t, "iterations run", log.iterations(), []int{2, 3})
	assertDeepEqual(t, "inputs of the redispatched iteration", log.of(stepIter)[0].Inputs, recorded)
}

func TestLoopResumeRejectsMismatchedState(t *testing.T) {
	t.Parallel()

	t.Run("a loop step whose record has no loop", func(t *testing.T) {
		t.Parallel()

		runner, suspended := suspendedLoopRun(t, &callLog{}, suspendAt(2), countLoop(whenBelow4, ""), 2)
		tampered := suspended.State.clone()
		tampered.steps[stepIter].Loop = nil

		_, err := runner.Resume(t.Context(), tampered, nil)
		assertErrorIs(t, "Resume", err, ErrStateMismatch)
	})

	t.Run("a step that is not a loop whose record has one", func(t *testing.T) {
		t.Parallel()

		runner := mustRunner(t, loopSpec(nil), logged(&callLog{}, suspendAt(0)), nil)
		suspended := mustRun(t, runner, object(inN, int64(1)))
		tampered := suspended.State.clone()
		tampered.steps[stepIter].Loop = &loopState{Iteration: 1}

		_, err := runner.Resume(t.Context(), tampered, nil)
		assertErrorIs(t, "Resume", err, ErrStateMismatch)
	})
}

// loopStateGolden is the wire shape of a run suspended at iteration 2 of an all loop.
const loopStateGolden = `{"inputs":{"n":1},"steps":{"iter":{"jobs":[{"suspension":` +
	`{"stepId":"iter","token":"await-approval","iteration":2},"status":"suspended"}],"started":true,` +
	`"loop":{"inputs":{"k":null,"n":2},"outputs":{"a":[2]},"iteration":2}}},"version":2}`

func TestLoopStateWireShape(t *testing.T) {
	t.Parallel()

	_, suspended := suspendedLoopRun(t, &callLog{}, suspendAt(2), countLoop(whenBelow4, cwlcore.LoopAllIterations), 2)

	encoded, err := json.Marshal(&suspended.State)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}

	if string(encoded) != loopStateGolden {
		t.Fatalf("state =\n  %s\nwant\n  %s", encoded, loopStateGolden)
	}
}

func TestRunStateWithoutLoopsIsUnchanged(t *testing.T) {
	t.Parallel()

	assertInt(t, "RunStateVersion", RunStateVersion, 2)

	// A state in the shape an engine without loops wrote, at the current version: no loop record, no
	// iteration on the suspension.
	const literal = `{"inputs":{"x":"seed"},"steps":{` +
		`"fork":{"outputs":{"a":"seed/fork"},"status":"success","jobs":[{"outputs":{"a":"seed/fork"},` +
		`"status":"success"}],"started":true},` +
		`"left":{"jobs":[{"suspension":{"stepId":"left","token":"await-approval"},"status":"suspended"}],` +
		`"started":true},` +
		`"right":{"outputs":{"a":"seed/fork/right"},"status":"success","jobs":[{"outputs":` +
		`{"a":"seed/fork/right"},"status":"success"}],"started":true}},"version":2}`

	var state RunState

	err := json.Unmarshal([]byte(literal), &state)
	if err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}

	runner := mustRunner(t, diamondWorkflow(), testRegistry(suspendingHandler()), nil)

	result, err := runner.Resume(t.Context(), state, []ResumedStep{
		{StepID: stepLeft, Status: StatusSuccess, Outputs: object(portA, "approved")},
	})
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}

	assertDeepEqual(t, "outputs", result.Outputs, object(portFinal, "approved+seed/fork/right"))

	// And a state written now, for a run with no loop in it, still has neither key.
	suspended := mustRun(t, runner, object("x", "seed"))

	encoded, err := json.Marshal(&suspended.State)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}

	for _, key := range []string{`"loop"`, `"iteration"`} {
		if strings.Contains(string(encoded), key) {
			t.Errorf("state written for a run without loops carries %s: %s", key, encoded)
		}
	}
}

func TestRunStateSnapshotDoesNotAliasALoop(t *testing.T) {
	t.Parallel()

	_, suspended := suspendedLoopRun(t, &callLog{}, suspendAt(3), countLoop(whenBelow4, cwlcore.LoopAllIterations), 3)

	live := suspended.State.clone()
	snapshot := live.clone()

	history, ok := live.steps[stepIter].Loop.Outputs[portA].([]any)
	if !ok {
		t.Fatalf("the live aggregate is %T, want an array", live.steps[stepIter].Loop.Outputs[portA])
	}

	history[0] = "overwritten"
	live.steps[stepIter].Loop.Inputs[inN] = "overwritten"
	live.steps[stepIter].Loop.Iteration = 99

	recorded := loopRecord(t, &snapshot, stepIter)
	assertDeepEqual(t, "snapshot history", recorded.Outputs[portA], countingFrom2(3))
	assertDeepEqual(t, "snapshot inputs", recorded.Inputs[inN], int64(3))
	assertInt(t, "snapshot iteration", recorded.Iteration, 3)
}

package cwlexec

import (
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// innerScatter is nested running a workflow whose step inner scatters over x; inner suspends.
func innerScatter() nestedFixture {
	body := buildWorkflow(&wfSpec{
		inputs: []string{subIn},
		steps: []stepSpec{{
			name: subStep, in: []inSpec{{name: subIn, sources: []string{subIn}}}, out: []string{portA},
			scatter: []string{subIn},
		}},
		outputs: []outSpec{{name: portA, sources: []string{subStep + "/" + portA}}},
	})

	return nestedFixture{
		name: "inner scatter", spec: outerSpec(body, nil), inputs: object(subIn, list("p", "q")), rule: chainRule,
		gates: []string{subStep},
	}
}

// TestResumeValidatesTheWholeTree pins that Resume checks every nested state against its workflow, answered
// or not, before running anything, and hands back the state it was given.
func TestResumeValidatesTheWholeTree(t *testing.T) {
	t.Parallel()

	cases := []struct {
		fixture nestedFixture
		tamper  func(t *testing.T, state *RunState)
		name    string
		answer  string
	}{
		{
			name: "nested state on a leaf step", fixture: mixed(),
			tamper: func(t *testing.T, state *RunState) {
				t.Helper()
				state.steps[stepGate].Jobs[0].Nested = nestedOf(t, state, stepNested, 0)
			},
		},
		{
			name: "nested state on a finished job", fixture: scatterReview(2),
			tamper: func(t *testing.T, state *RunState) {
				t.Helper()
				nestedOf(t, state, stepNested, 1)
				state.steps[stepNested].Jobs[1].Status = StatusSuccess
			},
		},
		{
			name: "nested scatter no longer expands", fixture: innerScatter(),
			tamper: func(t *testing.T, state *RunState) {
				t.Helper()
				nestedOf(t, state, stepNested, 0).inputs[subIn] = list("p")
			},
		},
		{
			name: "nested loop without its record", fixture: scatterLoop(),
			tamper: func(t *testing.T, state *RunState) {
				t.Helper()
				nestedOf(t, state, stepNested, 0).steps[subStep].Loop = nil
			},
		},
		{
			name: "untouched sibling is checked too", fixture: scatterReview(2), answer: reviewPath(0),
			tamper: func(t *testing.T, state *RunState) {
				t.Helper()
				nestedOf(t, state, stepNested, 1).steps[stepReview].Loop = &loopState{Iteration: 1}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			runner, recorder, suspended := suspendedAt(t, &tc.fixture, nil)
			state := suspended.State.clone()
			tc.tamper(t, &state)

			var answers []ResumedStep
			if tc.answer != "" {
				answers = pick(t, &suspended, tc.answer)
			}

			before, calls := stateJSON(t, state), len(recorder.inOrder())

			result, err := runner.Resume(t.Context(), state, answers)
			assertErrorIs(t, "Resume", err, ErrStateMismatch)
			assertDeepEqual(t, "returned state", stateJSON(t, result.State), before)
			assertInt(t, "handler calls", len(recorder.inOrder()), calls)
		})
	}
}

// tally counts calls by name. Safe for concurrent use.
type tally struct {
	counts map[string]int
	mu     sync.Mutex
}

// tick counts one call of name, for a JavaScript global of that name, and returns true.
func (c *tally) tick(name string) func() bool {
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()

		c.counts[name]++

		return true
	}
}

// snapshot returns the counts so far.
func (c *tally) snapshot() map[string]int {
	c.mu.Lock()
	defer c.mu.Unlock()

	copied := make(map[string]int, len(c.counts))
	maps.Copy(copied, c.counts)

	return copied
}

// counted gives the first subworkflow step of fixture a when and a valueFrom, and the first step of the
// workflow it runs a valueFrom, each calling a counting JavaScript global, and returns the config defining
// those globals.
func counted(fixture *nestedFixture, counts *tally) *Config {
	for index := range fixture.spec.steps {
		step := &fixture.spec.steps[index]

		body, runsWorkflow := step.run.(*cwlcore.Workflow)
		if !runsWorkflow {
			continue
		}

		step.when = "$(holderWhen())"
		step.in[0].valueFrom = "$(holderValueFrom() ? self : null)"
		body.Steps[0].In[0].ValueFrom = "$(leafValueFrom() ? self : null)"

		break
	}

	return &Config{JSGlobals: map[string]any{
		"holderWhen":      counts.tick("holder when"),
		"holderValueFrom": counts.tick("holder valueFrom"),
		"leafValueFrom":   counts.tick("leaf valueFrom"),
	}}
}

// TestResumeWithNothingIsANoOp pins that resuming a suspended state with no answers lists the same
// suspensions and returns the same state, without a handler call or an expression evaluated.
func TestResumeWithNothingIsANoOp(t *testing.T) {
	t.Parallel()

	three := func() nestedFixture { return scatterReview(3) }

	// counted edits the documents, so every subtest builds its own.
	for _, build := range []func() nestedFixture{oneLevel, twoLevels, three, scatterLoop, twoLeaves} {
		for _, shape := range defaultAndSerial() {
			t.Run(build().name+", "+shape.name, func(t *testing.T) {
				t.Parallel()

				fixture := build()
				counts := &tally{counts: make(map[string]int)}
				runner, recorder, suspended := suspendedAt(t, &fixture, shapeConfig(shape, counted(&fixture, counts)))
				evaluated, calls := counts.snapshot(), len(recorder.inOrder())

				if evaluated["holder when"] == 0 || evaluated["leaf valueFrom"] == 0 {
					t.Fatalf("expressions evaluated = %v: the fixture counts nothing", evaluated)
				}

				again := mustResume(t, runner, suspended.State, nil)

				assertPaths(t, "listed", listedPaths(&again), listedPaths(&suspended))
				assertDeepEqual(t, "state", stateJSON(t, again.State), stateJSON(t, suspended.State))
				assertInt(t, "handler calls", len(recorder.inOrder()), calls)
				assertDeepEqual(t, "expressions evaluated", counts.snapshot(), evaluated)
			})
		}
	}
}

// gatedRun is a run of a fixture whose holder's when and valueFrom, and whose leaf's valueFrom, count their
// evaluations, and whose resource selections are counted too. The holder's when reports admit.
type gatedRun struct {
	counts     *tally
	runner     *Runner
	admit      *atomic.Bool
	selections atomic.Int64
}

// newGatedRun builds a gatedRun over fixture.
func newGatedRun(t *testing.T, fixture nestedFixture) *gatedRun {
	t.Helper()

	run := &gatedRun{counts: &tally{counts: make(map[string]int)}, admit: &atomic.Bool{}}
	run.admit.Store(true)

	cfg := counted(&fixture, run.counts)
	cfg.SelectResources = func(request ResourceRequest, budget ResourceBudget) (Resources, error) {
		run.selections.Add(1)

		return DefaultSelectResources(request, budget)
	}

	when := run.counts.tick("holder when")
	cfg.JSGlobals["holderWhen"] = func() bool { return when() && run.admit.Load() }

	run.runner, _ = fixture.runner(t, cfg)

	return run
}

// TestNestedHolderIsNotGatedAgain pins that a subworkflow step holding a nested run is admitted once: a
// Resume neither re-evaluates its when or valueFrom, so a when that turned false since does not skip it, nor
// selects its resources again. Over the whole test, every expression is evaluated and every resource
// selected as often as in a run that never suspends.
func TestNestedHolderIsNotGatedAgain(t *testing.T) {
	t.Parallel()

	for _, fixture := range []nestedFixture{oneLevel(), scatterReview(2)} {
		t.Run(fixture.name, func(t *testing.T) {
			t.Parallel()

			open := fixture
			open.gates = nil
			unsuspended := newGatedRun(t, open)
			_ = mustRun(t, unsuspended.runner, fixture.inputs)

			gated := newGatedRun(t, fixture)
			suspended := mustRun(t, gated.runner, fixture.inputs)
			gated.admit.Store(false)

			again := mustResume(t, gated.runner, suspended.State, nil)
			assertPaths(t, "listed with when now false", listedPaths(&again), listedPaths(&suspended))

			done := driveAll(t, gated.runner, &again).last

			assertDeepEqual(t, "status", done.Status, StatusSuccess)
			assertDeepEqual(t, "expressions evaluated", gated.counts.snapshot(), unsuspended.counts.snapshot())
			assertInt(t, "resource selections", int(gated.selections.Load()), int(unsuspended.selections.Load()))
		})
	}
}

// TestResumedStatusesPropagate pins that a leaf resumed as failed fails its nested run and then the
// subworkflow step, by the OnError rules at each level.
func TestResumedStatusesPropagate(t *testing.T) {
	t.Parallel()

	cases := []struct {
		fixture    nestedFixture
		name       string
		onError    OnError
		failed     string
		status     Status
		answered   []string // answered with success in the same call
		wantStatus Status
		wantListed []string
		// wantCancelled are the suspensions the failure cancels under OnErrorStop.
		wantCancelled []string
		wantCalled    string
		// wantNotCalled is a call the failure must prevent.
		wantNotCalled string
	}{
		{
			name: "permanent, one level", fixture: oneLevel(), failed: pathNestedInner, status: StatusPermanentFail,
			wantStatus: StatusPermanentFail,
		},
		{
			name: "temporary, two levels", fixture: twoLevels(), failed: pathTwoLevels, status: StatusTemporaryFail,
			wantStatus: StatusTemporaryFail,
		},
		{
			name: "one shard failed, the other waiting, stop", fixture: scatterReview(2), failed: reviewPath(0),
			status: StatusPermanentFail, wantStatus: StatusPermanentFail, wantCancelled: []string{reviewPath(1)},
		},
		{
			name: "one shard failed, the other waiting, continue", fixture: scatterReview(2), onError: OnErrorContinue,
			failed: reviewPath(0), status: StatusPermanentFail, wantStatus: StatusSuspended,
			wantListed: []string{reviewPath(1)},
		},
		{
			name: "one shard failed, the other answered, stop", fixture: scatterReview(2), failed: reviewPath(0),
			status: StatusPermanentFail, answered: []string{reviewPath(1)}, wantStatus: StatusPermanentFail,
			wantNotCalled: pathWork1,
		},
		{
			name: "a leaf failed beside a waiting one, stop", fixture: twoLeaves(), failed: pathNestedLeft,
			status: StatusPermanentFail, wantStatus: StatusPermanentFail, wantCancelled: []string{pathNestedRight},
		},
		{
			name: "one shard failed, the other answered, continue", fixture: scatterReview(2), onError: OnErrorContinue,
			failed: reviewPath(0), status: StatusPermanentFail, answered: []string{reviewPath(1)},
			wantStatus: StatusPermanentFail, wantCalled: pathWork1,
		},
		{
			name: "a leaf failed beside a waiting one, continue", fixture: twoLeaves(), onError: OnErrorContinue,
			failed: pathNestedLeft, status: StatusPermanentFail, wantStatus: StatusSuspended,
			wantListed: []string{pathNestedRight},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			runner, recorder, suspended := suspendedAt(t, &tc.fixture, &Config{OnError: tc.onError})
			failed := pick(t, &suspended, tc.failed)[0]
			failed.Status, failed.Outputs = tc.status, nil

			result, err := runner.Resume(
				t.Context(),
				suspended.State,
				append(pick(t, &suspended, tc.answered...), failed),
			)

			assertDeepEqual(t, "status", result.Status, tc.wantStatus)
			assertPaths(t, "listed", listedPaths(&result), tc.wantListed)
			assertPaths(t, "cancelled", cancelledPaths(&result), tc.wantCancelled)

			if tc.wantStatus == StatusSuspended {
				result, err = runner.Resume(t.Context(), result.State, pick(t, &result, tc.wantListed...))
				assertDeepEqual(t, "status once the other is answered", result.Status, StatusPermanentFail)
			}

			assertResumedFailure(t, &result, err, tc.onError)

			assertCalled(t, recorder, tc.wantCalled, tc.wantNotCalled)
		})
	}
}

// assertResumedFailure checks that a run failed with the error of a leaf resumed as failed, leaving no
// nested state behind under OnErrorContinue.
func assertResumedFailure(t *testing.T, result *RunResult, err error, onError OnError) {
	t.Helper()

	if err == nil || !strings.Contains(err.Error(), "resumed with status") {
		t.Fatalf("error = %v, want the failed leaf's", err)
	}

	// Under OnErrorStop the failure ends the run at once: a nested run it cut off keeps its state.
	if onError == OnErrorContinue && hasNested(&result.State) {
		t.Errorf("a failed nested run left its state behind: %s", stateJSON(t, result.State))
	}
}

// assertCalled checks that the recorder saw a call at want, unless want is empty, and none at notWant.
func assertCalled(t *testing.T, recorder *callRecorder, want, notWant string) {
	t.Helper()

	if want != "" && !called(recorder, want) {
		t.Errorf("calls %v, want %s among them", recorder.inOrder(), want)
	}

	if called(recorder, notWant) {
		t.Errorf("calls %v include %s", recorder.inOrder(), notWant)
	}
}

// called reports whether the recorder saw a call at path.
func called(recorder *callRecorder, path string) bool {
	return slices.Contains(recorder.inOrder(), path)
}

// TestFlatResumeReplacesANestedRun pins that an answer with ReplaceNested addressed to a suspended
// subworkflow-step invocation itself, at any depth, gives that invocation its outcome and discards its
// nested run.
func TestFlatResumeReplacesANestedRun(t *testing.T) {
	t.Parallel()

	cases := []struct {
		fixture   nestedFixture
		wantFinal any
		flat      ResumedStep
		name      string
		before    []string // answered by path in earlier calls
		with      []string // answered by path in the same call
		notCalled string
		wantFail  bool
	}{
		{
			name:      "flat answer one level down",
			fixture:   oneLevel(),
			wantFinal: valueFlat,
			flat: ResumedStep{
				StepID:        stepNested,
				Status:        StatusSuccess,
				Outputs:       object(portA, valueFlat),
				ReplaceNested: true,
			},
		},
		{
			name: "middle of two levels", fixture: twoLevels(), wantFinal: valueFlat,
			flat: ResumedStep{
				StepID: subStep,
				Status: StatusSuccess, ReplaceNested: true,
				Outputs: object(portA, valueFlat),
				Parent:  StepPath{{StepID: stepNested}},
			},
		},
		{
			name: "one shard flat, the other by path", fixture: scatterReview(2), with: []string{reviewPath(0)},
			flat: ResumedStep{
				StepID: stepNested, ScatterIndex: []int{1}, Status: StatusSuccess, Outputs: object(portA, valueFlat),
				ReplaceNested: true,
			},
			wantFinal: list("x0", valueFlat), notCalled: pathWork1,
		},
		{
			name: "loop iteration", fixture: loopBody(cwlcore.LoopLastIteration), before: []string{pathRefine1},
			flat: ResumedStep{
				StepID: stepRefine, Iteration: 2, Status: StatusSuccess, Outputs: object(portA, int64(2)),
				ReplaceNested: true,
			},
			wantFinal: int64(3), notCalled: "refine#2/bump",
		},
		{
			name: "failed", fixture: oneLevel(), wantFail: true,
			flat: ResumedStep{StepID: stepNested, Status: StatusPermanentFail, ReplaceNested: true},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			runner, recorder, suspended := suspendedAt(t, &tc.fixture, nil, tc.before...)

			result, err := runner.Resume(t.Context(), roundTrip(t, suspended.State),
				append(pick(t, &suspended, tc.with...), tc.flat))
			if tc.wantFail {
				assertErrorIs(t, "Resume", err, ErrStepFailed)
				assertDeepEqual(t, "status", result.Status, StatusPermanentFail)

				return
			}

			if err != nil {
				t.Fatalf("Resume: %v", err)
			}

			result = driveAll(t, runner, &result).last

			assertDeepEqual(t, "final", integral(result.Outputs[portFinal]), tc.wantFinal)

			if called(recorder, tc.notCalled) {
				t.Errorf(
					"calls %v include %s, whose nested run the flat answer replaced",
					recorder.inOrder(),
					tc.notCalled,
				)
			}
		})
	}
}

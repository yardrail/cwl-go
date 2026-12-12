package cwlexec

import (
	"encoding/json"
	"testing"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// The wire shapes TestNestedStateWireShape pins.
const (
	// oneLevelStateGolden is F1 suspended at its leaf, which suspends with leafToken and leafPayload.
	oneLevelStateGolden = `{"inputs":{"x":"one"},"steps":{"nested":{"jobs":[{"status":"suspended",` +
		`"nested":{"inputs":{"x":"one"},"steps":{"inner":{"jobs":[{"suspension":{"stepId":"inner",` +
		`"token":"waiting-on-a-human","payload":"b3BhcXVl"},"status":"suspended"}],"started":true}},` +
		`"version":2}}],"started":true}},"version":2}`

	// shardStateGolden is the record of shard 1 of F2 scattered over a and b, suspended two levels down.
	shardStateGolden = `{"status":"suspended","index":[1],"nested":{"inputs":{"x":"b"},"steps":{"inner":{` +
		`"jobs":[{"status":"suspended","nested":{"inputs":{"x":"b"},"steps":{"inner":{"jobs":[{"suspension":` +
		`{"stepId":"inner","token":"inner"},"status":"suspended"}],"started":true}},"version":2}}],` +
		`"started":true}},"version":2}}`

	// loopStateNestedGolden is F4 suspended in iteration 1: the slot holds the iteration's nested state.
	loopStateNestedGolden = `{"inputs":{"x":0},"steps":{"refine":{"jobs":[{"status":"suspended","nested":` +
		`{"inputs":{"x":0},"steps":{"bump":{},"review":{"jobs":[{"suspension":{"stepId":"review",` +
		`"token":"waiting-on-a-human","payload":"MA=="},"status":"suspended"}],"started":true},"work":` +
		`{"outputs":{"a":0},"status":"success","jobs":[{"outputs":{"a":0},"status":"success"}],` +
		`"started":true}},"version":2}}],"started":true,"loop":{"inputs":{"x":0},"iteration":1}}},"version":2}`
)

// marshalled is value's JSON, failing the test on an error.
func marshalled(t *testing.T, value any) string {
	t.Helper()

	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}

	return string(encoded)
}

func TestNestedStateWireShape(t *testing.T) {
	t.Parallel()

	t.Run("one level", func(t *testing.T) {
		t.Parallel()

		runner := mustRunner(t, oneLevel().spec, testRegistry(suspendLeaf), nil)
		result := mustRun(t, runner, object(subIn, valueOne))

		assertDeepEqual(t, "state", stateJSON(t, result.State), oneLevelStateGolden)
	})

	t.Run("scatter, two levels", func(t *testing.T) {
		t.Parallel()

		spec := outerSpec(subWorkflow(midURI, subWorkflow(innerURI, nil)), []string{subIn})
		runner := mustRunner(t, spec, testRegistry(suspendSecondShard), nil)
		result := mustRun(t, runner, object(subIn, list("a", "b")))

		assertDeepEqual(t, "shard 1", marshalled(t, &result.State.steps[stepNested].Jobs[1]), shardStateGolden)
	})

	t.Run("loop iteration", func(t *testing.T) {
		t.Parallel()

		fixture := loopBody(cwlcore.LoopLastIteration)
		runner, _ := fixture.runner(t, nil)
		result := mustRun(t, runner, fixture.inputs)

		assertDeepEqual(t, "state", stateJSON(t, result.State), loopStateNestedGolden)
	})

	t.Run("finished run", func(t *testing.T) {
		t.Parallel()

		fixture := scatterReview(2)
		runner, _ := fixture.runner(t, nil)
		result := driveAll(t, runner, new(mustRun(t, runner, fixture.inputs))).last

		if hasNested(&result.State) {
			t.Fatalf("a finished run's state keeps a nested state: %s", stateJSON(t, result.State))
		}
	})
}

// TestRunStateCloneIsDeep pins that a clone shares no record with the state it was cloned from, at any
// depth: a Resume works on a clone, and the caller's state must not change under it.
func TestRunStateCloneIsDeep(t *testing.T) {
	t.Parallel()

	cases := []struct {
		fixture     nestedFixture
		mutate      func(t *testing.T, state *RunState)
		name        string
		answerFirst bool // answer the first suspension before cloning
	}{
		{
			name: "nested job status", fixture: twoLevels(),
			mutate: func(t *testing.T, state *RunState) {
				t.Helper()
				nestedOf(t, state, stepNested, 0).steps[subStep].Jobs[0].Status = StatusSuccess
			},
		},
		{
			name: "nested step map", fixture: twoLevels(),
			mutate: func(t *testing.T, state *RunState) {
				t.Helper()
				nestedOf(t, state, stepNested, 0).step("added").Started = true
			},
		},
		{
			name: "two levels down", fixture: twoLevels(),
			mutate: func(t *testing.T, state *RunState) {
				t.Helper()
				innermost := nestedOf(t, nestedOf(t, state, stepNested, 0), subStep, 0)
				innermost.inputs[subIn] = "changed"
			},
		},
		{
			name: "suspension record", fixture: twoLevels(),
			mutate: func(t *testing.T, state *RunState) {
				t.Helper()
				innermost := nestedOf(t, nestedOf(t, state, stepNested, 0), subStep, 0)
				innermost.steps[subStep].Jobs[0].Suspension.Token = "changed"
			},
		},
		{
			name: "suspension scatter index", fixture: innerScatter(),
			mutate: func(t *testing.T, state *RunState) {
				t.Helper()
				nestedOf(t, state, stepNested, 0).steps[subStep].Jobs[1].Suspension.ScatterIndex[0] = 9
			},
		},
		{
			name: "nested loop history", fixture: scatterLoop(),
			mutate: func(t *testing.T, state *RunState) {
				t.Helper()
				loop := nestedOf(t, state, stepNested, 0).steps[subStep].Loop

				history, isList := loop.Outputs[portA].([]any)
				if !isList || len(history) == 0 {
					t.Fatalf("loop history = %#v, want a list", loop.Outputs[portA])
				}

				history[0] = int64(9)
			},
			answerFirst: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			runner, _ := tc.fixture.runner(t, nil)

			result := mustRun(t, runner, tc.fixture.inputs)
			if tc.answerFirst {
				result = mustResume(t, runner, result.State, []ResumedStep{answer(t, &result.Suspensions[0])})
			}

			before := stateJSON(t, result.State)

			copied := result.State.clone()
			tc.mutate(t, &copied)

			assertDeepEqual(t, "original", stateJSON(t, result.State), before)

			if stateJSON(t, copied) == before {
				t.Fatal("the mutation changed nothing: the row tests nothing")
			}
		})
	}
}

// TestResumeFromOneSnapshotTwice pins that Resume leaves the state it is given as it was, nested states
// included: the same in-memory value resumes to the same result every time.
func TestResumeFromOneSnapshotTwice(t *testing.T) {
	t.Parallel()

	for _, fixture := range []nestedFixture{oneLevel(), scatterReview(3), scatterLoop()} {
		t.Run(fixture.name, func(t *testing.T) {
			t.Parallel()

			runner, _ := fixture.runner(t, nil)
			suspended := mustRun(t, runner, fixture.inputs)
			before := stateJSON(t, suspended.State)
			answers := []ResumedStep{answer(t, &suspended.Suspensions[0])}

			first := resumedOutcome(t, runner, &suspended, answers)

			for range 2 {
				assertDeepEqual(t, "state resumed from", stateJSON(t, suspended.State), before)
				assertDeepEqual(t, "result", resumedOutcome(t, runner, &suspended, answers), first)
			}
		})
	}
}

// resumedOutcome resumes suspended's state itself, not a copy, with answers, and renders the result.
func resumedOutcome(t *testing.T, runner *Runner, suspended *RunResult, answers []ResumedStep) string {
	t.Helper()

	result, err := runner.Resume(t.Context(), suspended.State, answers)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}

	return marshalled(t, []any{result.Status, listedPaths(&result), result.Outputs}) + stateJSON(t, result.State)
}

// TestRehydrateChecksEveryVersion pins that a state is read only at the current version, at every depth.
func TestRehydrateChecksEveryVersion(t *testing.T) {
	t.Parallel()

	cases := []struct {
		wantIs error
		state  func(t *testing.T) RunState
		name   string
	}{
		{name: "current", state: decoded(`{"version":2}`)},
		{name: "old", wantIs: ErrStateVersion, state: decoded(`{"version":1}`)},
		{name: "missing", wantIs: ErrStateVersion, state: decoded(`{}`)},
		{
			name: "nested old", wantIs: ErrStateVersion,
			state: func(t *testing.T) RunState {
				t.Helper()

				state := suspendedState(t, oneLevel())
				nestedOf(t, &state, stepNested, 0).version = 1

				return state
			},
		},
		{
			name: "nested two down", wantIs: ErrStateVersion,
			state: func(t *testing.T) RunState {
				t.Helper()

				state := suspendedState(t, twoLevels())
				nestedOf(t, nestedOf(t, &state, stepNested, 0), subStep, 0).version = 3

				return state
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			state := tc.state(t)

			_, err := state.rehydrate()
			if tc.wantIs == nil && err != nil {
				t.Fatalf("rehydrate: %v", err)
			}

			if tc.wantIs != nil {
				assertErrorIs(t, "rehydrate", err, tc.wantIs)
			}
		})
	}
}

// decoded returns a function decoding encoded as a state.
func decoded(encoded string) func(t *testing.T) RunState {
	return func(t *testing.T) RunState {
		t.Helper()

		return decodedState(t, encoded)
	}
}

// suspendedState runs fixture to its first suspension and returns a copy of the state.
func suspendedState(t *testing.T, fixture nestedFixture) RunState {
	t.Helper()

	runner, _ := fixture.runner(t, nil)
	state := mustRun(t, runner, fixture.inputs).State

	return state.clone()
}

// TestResumeRejectsAnOldNestedState pins that Resume reports a nested state of another version, naming where
// it is recorded, and returns the state it was given.
func TestResumeRejectsAnOldNestedState(t *testing.T) {
	t.Parallel()

	fixture := scatterReview(2)
	runner, recorder := fixture.runner(t, nil)
	suspended := mustRun(t, runner, fixture.inputs)
	state := suspended.State.clone()
	nestedOf(t, &state, stepNested, 1).version = 1
	before := stateJSON(t, state)
	calls := len(recorder.inOrder())

	result, err := runner.Resume(t.Context(), state, nil)
	assertErrorIs(t, "Resume", err, ErrStateVersion)
	assertNames(t, err, "nested[1]", "version 1")
	assertDeepEqual(t, "returned state", stateJSON(t, result.State), before)
	assertInt(t, "handler calls", len(recorder.inOrder()), calls)
}

// decodedState decodes a state from JSON, failing the test on an error.
func decodedState(t *testing.T, encoded string) RunState {
	t.Helper()

	var state RunState

	err := json.Unmarshal([]byte(encoded), &state)
	if err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}

	return state
}

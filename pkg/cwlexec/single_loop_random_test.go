package cwlexec

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// splitMix is a small deterministic generator (SplitMix64), so every seed builds the same tree everywhere.
type splitMix struct {
	state uint64
}

// IntN returns a number in [0, n).
func (s *splitMix) IntN(n int) int {
	s.state += 0x9e3779b97f4a7c15
	mixed := s.state
	mixed = (mixed ^ (mixed >> 30)) * 0xbf58476d1ce4e5b9
	mixed = (mixed ^ (mixed >> 27)) * 0x94d049bb133111eb
	mixed ^= mixed >> 31

	return int(mixed>>33) % n
}

// randomFail is the input that makes a random tree's leaf fail.
const randomFail = "fail"

// randomList is the list every randomly built workflow takes beside x, for its scattered steps.
const randomList = "xs"

// randomWorkflow builds a small random workflow taking x and xs: one to three steps, each reading x from the
// workflow or an earlier step, or scattering x over xs, some running a random workflow one level deeper.
// When failOneIn is positive, about one leaf step in failOneIn takes a fail input set to true.
func randomWorkflow(r *splitMix, depth, failOneIn int) *wfSpec {
	count := 1 + r.IntN(3)
	steps := make([]stepSpec, 0, count)

	for index := range count {
		steps = append(steps, randomStep(r, index, depth, failOneIn))
	}

	return &wfSpec{
		inputs:  []string{subIn, randomList},
		steps:   steps,
		outputs: []outSpec{{name: portA, sources: []string{fmt.Sprintf("s%d/%s", count-1, portA)}}},
	}
}

// randomStep builds the index-th step of a random workflow at depth.
func randomStep(r *splitMix, index, depth, failOneIn int) stepSpec {
	source := subIn
	if index > 0 && r.IntN(2) == 0 {
		source = fmt.Sprintf("s%d/%s", r.IntN(index), portA)
	}

	step := stepSpec{
		name: fmt.Sprintf("s%d", index),
		in:   []inSpec{{name: subIn, sources: []string{source}}, {name: randomList, sources: []string{randomList}}},
		out:  []string{portA},
	}

	if depth < 3 && r.IntN(2) == 0 {
		step.run = buildWorkflow(randomWorkflow(r, depth+1, failOneIn))
	}

	if failOneIn > 0 && step.run == nil && r.IntN(failOneIn) == 0 {
		step.in = append(step.in, inSpec{name: randomFail, def: true})
	}

	// A scattered step scatters its x over the workflow's list, and passes the whole list on.
	if r.IntN(3) == 0 {
		step.in[0].sources = []string{randomList}
		step.scatter = []string{subIn}
	}

	return step
}

// randomOutcome is what a run of a random tree produced: its final output and every handler call, sorted.
type randomOutcome struct {
	final any
	calls []string
}

// randomRun runs spec under cfg.
func randomRun(t *testing.T, spec *wfSpec, cfg *Config, inputs map[string]any) randomOutcome {
	t.Helper()

	recorder := &callRecorder{}
	result := runWithin(t, mustRunner(t, spec, testRegistry(recorder.wrap(echoLeafCall)), cfg), inputs)

	return randomOutcome{final: result.Outputs[portA], calls: recorder.sorted()}
}

// seedCount returns how many seeds a generated-tree sweep runs: short under -short, full otherwise.
//
// Seeds are not random: a sweep runs seeds 0 through n-1, and each seed deterministically generates
// one workflow tree, so a run always tests the same trees. -short is the fast subset the pre-commit
// hook runs, where a few trees are enough to smoke-test every path the sweeps assert they reach; the
// full suite and CI run every seed. Each sweep sizes its short count to its own per-seed cost, so a
// cheap sweep checks more trees than an expensive one in the same few seconds.
func seedCount(short, full uint64) uint64 {
	if testing.Short() {
		return short
	}

	return full
}

// TestRandomTreesUnderCaps checks, over random workflow trees, that every cap gives the outputs and the
// handler calls of the uncapped run, under the default loop and a serial ExecuteFunc. It explores the
// interleavings of runs held back by MaxParallel and runs changed by completions that hand-written cases
// miss.
func TestRandomTreesUnderCaps(t *testing.T) {
	t.Parallel()

	for seed := range seedCount(50, 200) {
		r := &splitMix{state: seed}
		spec := randomWorkflow(r, 0, 0)
		spec.outputs = []outSpec{{name: portA, sources: spec.outputs[0].sources}}

		xs := make([]any, 0, 4)
		for index := range 1 + r.IntN(4) {
			xs = append(xs, fmt.Sprintf("v%d", index))
		}

		inputs := object(subIn, valueOne, randomList, xs)

		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			t.Parallel()

			want := randomRun(t, spec, &Config{}, inputs)

			for _, limit := range []int{1, 2, 3} {
				for _, shape := range defaultAndSerial() {
					got := randomRun(t, spec, shapeConfig(shape, &Config{MaxParallel: limit}), inputs)

					assertDeepEqual(
						t,
						fmt.Sprintf("final, MaxParallel %d, %s", limit, shape.name),
						got.final,
						want.final,
					)
					assertDeepEqual(
						t,
						fmt.Sprintf("calls, MaxParallel %d, %s", limit, shape.name),
						got.calls,
						want.calls,
					)
				}
			}
		})
	}
}

// failMarked fails a call whose fail input is true and echoes every other.
func failMarked(ctx context.Context, call *StepCall) (Result, error) {
	if failing, isBool := call.Inputs[randomFail].(bool); isBool && failing {
		return PermanentFail(errLeafRefused)
	}

	return echoLeafCall(ctx, call)
}

// failingOutcome is what a run of a random tree with failing leaves produced.
type failingOutcome struct {
	err      error
	final    any
	statuses map[string]Status
	calls    []string
}

// failingRun runs spec, whose marked leaves fail, under cfg.
func failingRun(t *testing.T, spec *wfSpec, cfg *Config, inputs map[string]any) failingOutcome {
	t.Helper()

	recorder := &callRecorder{}
	runner := mustRunner(t, spec, testRegistry(recorder.wrap(failMarked)), cfg)

	type outcome struct {
		err    error
		result RunResult
	}

	done := make(chan outcome, 1)

	go func() {
		result, err := runner.Run(context.Background(), inputs)
		done <- outcome{err: err, result: result}
	}()

	var finished outcome

	select {
	case finished = <-done:
	case <-time.After(executorDeadline):
		t.Fatalf("Run did not finish within %s", executorDeadline)
	}

	statuses := make(map[string]Status, len(spec.steps))
	for index := range spec.steps {
		name := spec.steps[index].name
		if recorded := finished.result.State.steps[name]; recorded != nil {
			statuses[name] = recorded.Status
		}
	}

	return failingOutcome{
		err: finished.err, final: finished.result.Outputs[portA], statuses: statuses, calls: recorder.sorted(),
	}
}

// under reports whether the handler call at path ran inside the top-level step named step.
func under(path, step string) bool {
	rest, found := strings.CutPrefix(path, step)

	return found && (rest == "" || strings.ContainsAny(rest[:1], "[/#"))
}

// TestRandomTreesWithFailures runs random trees in which some leaves fail. Under OnErrorContinue every cap
// and executor must give the uncapped run's outcome. Under OnErrorStop, whatever the cap and executor, a run
// in which a failing leaf was called must fail with that leaf's error, and a top-level step may be recorded
// as a success only if every handler call beneath it that a run without failures makes has run.
func TestRandomTreesWithFailures(t *testing.T) {
	t.Parallel()

	for seed := range seedCount(50, 200) {
		r := &splitMix{state: seed}
		spec := randomWorkflow(r, 0, 4)
		spec.outputs = []outSpec{{name: portA, sources: spec.outputs[0].sources}}
		inputs := object(subIn, valueOne, randomList, list("v0", "v1", "v2"))

		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			t.Parallel()

			full := randomRun(t, spec, &Config{}, inputs)
			continued := failingRun(t, spec, &Config{OnError: OnErrorContinue}, inputs)

			for _, limit := range []int{0, 1, 2, 3} {
				for _, shape := range defaultAndSerial() {
					label := fmt.Sprintf("MaxParallel %d, %s", limit, shape.name)

					got := failingRun(
						t,
						spec,
						shapeConfig(shape, &Config{OnError: OnErrorContinue, MaxParallel: limit}),
						inputs,
					)
					assertSameFailingOutcome(t, label, got, continued)

					stopped := failingRun(t, spec, shapeConfig(shape, &Config{MaxParallel: limit}), inputs)
					assertStoppedOutcome(t, label, stopped, continued.err, full.calls)
				}
			}
		})
	}
}

// assertSameFailingOutcome checks a run under OnErrorContinue against the uncapped one.
func assertSameFailingOutcome(t *testing.T, label string, got, want failingOutcome) {
	t.Helper()

	if errors.Is(got.err, errLeafRefused) != errors.Is(want.err, errLeafRefused) ||
		(got.err == nil) != (want.err == nil) {
		t.Errorf("%s, OnErrorContinue: error = %v, want %v", label, got.err, want.err)
	}

	assertDeepEqual(t, label+", OnErrorContinue: final", got.final, want.final)
	assertDeepEqual(t, label+", OnErrorContinue: statuses", got.statuses, want.statuses)
	assertDeepEqual(t, label+", OnErrorContinue: calls", got.calls, want.calls)
}

// assertStoppedOutcome checks a run under OnErrorStop: the failing leaf's error when the uncapped
// OnErrorContinue run failed with wantErr, none when it did not, and no top-level step recorded as a success
// while a call beneath it, among fullCalls, did not run.
func assertStoppedOutcome(t *testing.T, label string, got failingOutcome, wantErr error, fullCalls []string) {
	t.Helper()

	if errors.Is(got.err, errLeafRefused) != errors.Is(wantErr, errLeafRefused) ||
		(got.err == nil) != (wantErr == nil) {
		t.Errorf("%s, OnErrorStop: error = %v, want the failing leaf's when one ran (%v)", label, got.err, wantErr)
	}

	for step, status := range got.statuses {
		if status != StatusSuccess {
			continue
		}

		for _, call := range fullCalls {
			if under(call, step) && !slices.Contains(got.calls, call) {
				t.Errorf("%s, OnErrorStop: step %s recorded success, but %s never ran", label, step, call)
			}
		}
	}
}

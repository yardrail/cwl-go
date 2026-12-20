package cwlexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// errCalledTwice is what suspendOnce fails a leaf called a second time with.
var errCalledTwice = errors.New("leaf called twice")

// pathHash is an FNV-1a hash of path, seeded, so which leaves suspend depends on the seed and the path only.
func pathHash(path string, seed uint64) uint64 {
	hash := seed*1099511628211 + 14695981039346656037
	for index := range len(path) {
		hash = (hash ^ uint64(path[index])) * 1099511628211
	}

	return hash
}

// suspendOnce suspends a leaf, the first time it is called, when the hash of its path and the seed is even,
// carrying the x echoLeafCall would answer with as its payload; it echoes every other call. A second call for
// one path fails the test: no leaf may run twice.
type suspendOnce struct {
	t    *testing.T
	seen sync.Map
	// fresh are the paths suspended since the last take.
	fresh []string
	mu    sync.Mutex
	seed  uint64
}

// take returns the paths suspended since the last take, and forgets them.
func (s *suspendOnce) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	fresh := s.fresh
	s.fresh = nil

	return fresh
}

// handle answers one call.
func (s *suspendOnce) handle(ctx context.Context, call *StepCall) (Result, error) {
	path := call.Path().String()
	if _, again := s.seen.LoadOrStore(path, true); again {
		s.t.Errorf("leaf %s called twice", path)

		return PermanentFail(errCalledTwice)
	}

	if pathHash(path, s.seed)%2 != 0 {
		return echoLeafCall(ctx, call)
	}

	payload, err := json.Marshal(call.Inputs[subIn])
	if err != nil {
		return PermanentFail(err)
	}

	s.mu.Lock()
	s.fresh = append(s.fresh, path)
	s.mu.Unlock()

	return call.Suspend(leafToken, payload)
}

// loopify gives about half the unscattered subworkflow steps of workflow, at every depth, a loop running
// their workflow twice: an input n, 0 at first, counted up by the loop while n < 2.
func loopify(workflow *cwlcore.Workflow, r *splitMix) {
	for index := range workflow.Steps {
		step := &workflow.Steps[index]

		body, runsWorkflow := step.Run.Process.(*cwlcore.Workflow)
		if !runsWorkflow {
			continue
		}

		loopify(body, r)

		if len(step.Scatter) > 0 || r.IntN(2) == 0 {
			continue
		}

		counter := step.ID + "/" + inN
		step.In = append(step.In, cwlcore.WorkflowStepInput{ID: counter, Default: mustNode(int64(0))})
		step.Loop = &cwlcore.StepLoop{
			When:   "$(inputs.n < 2)",
			Inputs: []cwlcore.LoopInput{{ID: counter, ValueFrom: "$(inputs.n + 1)"}},
		}
	}
}

// randomTree is a family of random workflow trees.
type randomTree struct {
	// build returns the tree of seed, a fresh one on every call.
	build func(seed uint64) *cwlcore.Workflow
	name  string
}

// randomTrees are the plain random trees and the same trees with loops over some of their nested runs.
func randomTrees(failOneIn int) []randomTree {
	plain := func(seed uint64) *cwlcore.Workflow {
		spec := randomWorkflow(&splitMix{state: seed}, 0, failOneIn)
		spec.outputs = []outSpec{{name: portA, sources: spec.outputs[0].sources}}

		return buildWorkflow(spec)
	}

	looped := func(seed uint64) *cwlcore.Workflow {
		workflow := plain(seed)
		loopify(workflow, &splitMix{state: seed ^ 0x5eed})

		return workflow
	}

	return []randomTree{{name: "without loops", build: plain}, {name: "with loops", build: looped}}
}

// randomInputs are the inputs every random tree runs on.
func randomInputs() map[string]any {
	return object(subIn, valueOne, randomList, list("v0", "v1", "v2"))
}

// treeRunner builds a runner over workflow, failing the test if the plan is rejected.
func treeRunner(
	t *testing.T,
	workflow *cwlcore.Workflow,
	handler func(context.Context, *StepCall) (Result, error),
	cfg *Config,
) *Runner {
	t.Helper()

	runner, err := NewRunner(t.Context(), workflow, testRegistry(handler), cfg)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	return runner
}

// The ways TestRandomTreesWithSuspensions picks which listed suspensions to answer.
const (
	answerEvery  = "every suspension"
	answerSingle = "a single suspension"
	answerSome   = "some suspensions"
)

// pickAnswers chooses, by mode, which of the listed suspensions to answer, at least one, and returns their
// answers in a shuffled order.
func pickAnswers(t *testing.T, result *RunResult, mode string, r *splitMix) []ResumedStep {
	t.Helper()

	chosen := r.IntN(len(result.Suspensions))
	answers := make([]ResumedStep, 0, len(result.Suspensions))

	for index := range result.Suspensions {
		take := mode == answerEvery || (mode == answerSingle && index == chosen) ||
			(mode == answerSome && r.IntN(2) == 0)
		if take || (index == len(result.Suspensions)-1 && len(answers) == 0) {
			answers = append(answers, answer(t, &result.Suspensions[index]))
		}
	}

	for index := len(answers) - 1; index > 0; index-- {
		other := r.IntN(index + 1)
		answers[index], answers[other] = answers[other], answers[index]
	}

	return answers
}

// unanswered are the listed paths no answer addresses, in listed order.
func unanswered(listed []string, answers []ResumedStep) []string {
	left := make([]string, 0, len(listed))

	for _, path := range listed {
		if !slices.ContainsFunc(answers, func(resumed ResumedStep) bool { return resumed.Path().String() == path }) {
			left = append(left, path)
		}
	}

	return left
}

// resumeRound checks that a Resume with nothing changes neither the listing nor the state, then answers some
// of the listed suspensions in a shuffled order and checks that the rest stay listed, in the same relative
// order.
func resumeRound(t *testing.T, runner *Runner, result *RunResult, mode string, r *splitMix) RunResult {
	t.Helper()

	listed := listedPaths(result)

	same := mustResume(t, runner, result.State, nil)
	assertPaths(t, "listed after an empty resume", listedPaths(&same), listed)
	assertDeepEqual(t, "state after an empty resume", stateJSON(t, same.State), stateJSON(t, result.State))

	answers := pickAnswers(t, result, mode, r)
	left := unanswered(listed, answers)
	next := mustResume(t, runner, result.State, answers)

	kept := slices.DeleteFunc(listedPaths(&next), func(path string) bool { return !slices.Contains(left, path) })
	assertPaths(t, "unanswered suspensions", kept, left)

	return next
}

// TestRandomTreesWithSuspensions runs random trees, with and without loops, whose leaves suspend at random,
// answering some of the listed suspensions in a shuffled order each round, under every cap, both executors
// and every answer mode. Every leaf must run exactly once, the outputs must be those of a run that never
// suspends, and no nested state may be left behind.
func TestRandomTreesWithSuspensions(t *testing.T) {
	t.Parallel()

	for _, tree := range randomTrees(0) {
		for seed := range seedCount(10, 150) {
			t.Run(fmt.Sprintf("%s, seed %d", tree.name, seed), func(t *testing.T) {
				t.Parallel()

				checkSuspendingTree(t, tree, seed)
			})
		}
	}
}

// checkSuspendingTree runs the tree of seed with suspending leaves under every cap, both executors and every
// answer mode, against the same tree run without suspensions.
func checkSuspendingTree(t *testing.T, tree randomTree, seed uint64) {
	t.Helper()

	recorder := &callRecorder{}
	reference := runWithin(t, treeRunner(t, tree.build(seed), recorder.wrap(echoLeafCall), nil), randomInputs())
	want := runOutcome{final: reference.Outputs[portA], calls: recorder.sorted()}

	for _, limit := range []int{0, 1, 2} {
		for _, shape := range defaultAndSerial() {
			for _, mode := range []string{answerEvery, answerSingle, answerSome} {
				cfg := shapeConfig(shape, &Config{MaxParallel: limit})
				got := suspendRandomly(t, tree.build(seed), cfg, seed, mode)

				assertDeepEqual(t, fmt.Sprintf("MaxParallel %d, %s, %s", limit, shape.name, mode), got, want)
			}
		}
	}
}

// suspendRandomly runs workflow with suspendOnce leaves and resumes it round by round until it ends.
func suspendRandomly(t *testing.T, workflow *cwlcore.Workflow, cfg *Config, seed uint64, mode string) runOutcome {
	t.Helper()

	recorder := &callRecorder{}
	gate := &suspendOnce{t: t, seed: seed}
	runner := treeRunner(t, workflow, recorder.wrap(gate.handle), cfg)
	result := mustRun(t, runner, randomInputs())
	r := &splitMix{state: seed + 77}

	for round := 0; result.Status == StatusSuspended; round++ {
		if round > 2000 {
			t.Fatalf("still suspended after %d rounds: %v", round, listedPaths(&result))
		}

		result = resumeRound(t, runner, &result, mode, r)
	}

	assertDeepEqual(t, "status", result.Status, StatusSuccess)

	if hasNested(&result.State) {
		t.Errorf("a finished run keeps a nested state: %s", stateJSON(t, result.State))
	}

	return runOutcome{final: result.Outputs[portA], calls: recorder.sorted()}
}

// failOrSuspend fails a leaf marked to fail and otherwise answers as gate does.
func failOrSuspend(gate *suspendOnce) func(context.Context, *StepCall) (Result, error) {
	return func(ctx context.Context, call *StepCall) (Result, error) {
		if failing, isBool := call.Inputs[randomFail].(bool); isBool && failing {
			return PermanentFail(errLeafRefused)
		}

		return gate.handle(ctx, call)
	}
}

// answeredStatus is how a suspension at path is answered in the failure tests: about one in four fails,
// permanently or temporarily, by the seed; the rest succeed.
func answeredStatus(path string, seed uint64) Status {
	switch pathHash(path, seed^0xfa11) % 8 {
	case 0:
		return StatusPermanentFail
	case 1:
		return StatusTemporaryFail
	default:
		return StatusSuccess
	}
}

// referenceHandler answers every call of the tree of seed as the failure tests end up answering it, without
// suspending: a marked leaf fails, a leaf that would suspend and be answered as failed fails the same way,
// and every other leaf echoes.
func referenceHandler(seed uint64) func(context.Context, *StepCall) (Result, error) {
	return func(ctx context.Context, call *StepCall) (Result, error) {
		path := call.Path().String()
		marked, isBool := call.Inputs[randomFail].(bool)

		switch {
		case isBool && marked:
			return PermanentFail(errLeafRefused)
		case pathHash(path, seed)%2 != 0:
			return echoLeafCall(ctx, call)
		case answeredStatus(path, seed) == StatusPermanentFail:
			return PermanentFail(errLeafRefused)
		case answeredStatus(path, seed) == StatusTemporaryFail:
			return TemporaryFail(errLeafRefused)
		default:
			return echoLeafCall(ctx, call)
		}
	}
}

// failureCoverage counts how often the failure tests reach the paths they are for.
type failureCoverage struct {
	failed           atomic.Int64 // runs that failed
	failedInResume   atomic.Int64 // of those, runs whose failure surfaced in a Resume
	failedWithNested atomic.Int64 // of those, runs whose failed state holds a nested state
	canceled         atomic.Int64 // failed runs that canceled suspensions
}

// add counts one finished run.
func (c *failureCoverage) add(run *drivenFailure) {
	if run.err == nil {
		return
	}

	c.failed.Add(1)

	if len(run.result.Canceled) > 0 {
		c.canceled.Add(1)
	}

	if run.resumes > 0 {
		c.failedInResume.Add(1)

		if hasNested(&run.result.State) {
			c.failedWithNested.Add(1)
		}
	}
}

// check reports the counts, failing the test if no failure in a Resume carried a nested state.
func (c *failureCoverage) check(t *testing.T) {
	t.Helper()

	t.Logf("failed runs %d (canceling suspensions %d), failed in a Resume %d, of those with nested state %d",
		c.failed.Load(), c.canceled.Load(), c.failedInResume.Load(), c.failedWithNested.Load())

	if c.failedWithNested.Load() == 0 || c.canceled.Load() == 0 {
		t.Error("no failure in a Resume carried a nested state: the generator no longer reaches that path")
	}
}

// TestRandomTreesWithFailuresAndSuspensions runs random trees, with and without loops, in which some leaves
// fail, others suspend, and some suspensions are answered as failed, under both OnError policies, every cap
// and both executors, holding back some answers every other round. Each must end in time, with an error
// exactly when the same tree run without suspensions, its answered failures failing directly, fails under
// OnErrorContinue; under OnErrorContinue with the same status and the same handler calls; and under the
// serial executor with the same trace (suspensions listed each round, handler calls in order) every time.
// No leaf may run twice.
func TestRandomTreesWithFailuresAndSuspensions(t *testing.T) {
	t.Parallel()

	coverage := &failureCoverage{}

	t.Cleanup(func() { coverage.check(t) })

	for _, tree := range randomTrees(4) {
		for seed := range seedCount(20, 100) {
			t.Run(fmt.Sprintf("%s, seed %d", tree.name, seed), func(t *testing.T) {
				t.Parallel()

				checkFailingTree(t, tree, seed, coverage)
			})
		}
	}
}

// checkFailingTree runs the tree of seed under both policies, every cap and both executors, against the
// reference run.
func checkFailingTree(t *testing.T, tree randomTree, seed uint64, coverage *failureCoverage) {
	t.Helper()

	recorder := &callRecorder{}
	runner := treeRunner(t, tree.build(seed), recorder.wrap(referenceHandler(seed)), &Config{OnError: OnErrorContinue})
	result, err := runner.Run(t.Context(), randomInputs())
	want := &drivenFailure{err: err, result: result, recorder: recorder}

	for _, onError := range []OnError{OnErrorStop, OnErrorContinue} {
		for _, limit := range []int{0, 1, 2} {
			for _, shape := range defaultAndSerial() {
				label := fmt.Sprintf("%q, MaxParallel %d, %s", onError, limit, shape.name)
				failing := &failingTree{tree: tree, shape: shape, onError: onError, seed: seed, limit: limit}

				checkFailingSuspensions(t, label, failing, want, coverage)
			}
		}
	}
}

// failingTree is the tree of seed, whose marked leaves fail and whose other leaves suspend at random, run
// under shape with OnError onError and MaxParallel limit.
type failingTree struct {
	tree    randomTree
	shape   executorShape
	onError OnError
	seed    uint64
	limit   int
}

// runner builds a fresh runner over the tree, recording every handler call. Its ExecuteFunc, if any, is
// fresh too.
func (f *failingTree) runner(t *testing.T) *treeRun {
	t.Helper()

	recorder := &callRecorder{}
	cfg := shapeConfig(f.shape, &Config{OnError: f.onError, MaxParallel: f.limit})
	gate := &suspendOnce{t: t, seed: f.seed}
	runner := treeRunner(t, f.tree.build(f.seed), recorder.wrap(failOrSuspend(gate)), cfg)

	return &treeRun{runner: runner, recorder: recorder, gate: gate, onError: f.onError}
}

// treeRun is a runner over a random tree with the recorder and the gate its handler uses.
type treeRun struct {
	runner   *Runner
	recorder *callRecorder
	gate     *suspendOnce
	onError  OnError
}

// openSet tracks the suspensions a host driving a run holds open: those listed and not answered, plus
// those that suspended since.
type openSet map[string]bool

// answered closes the paths answers address.
func (o openSet) answered(answers []ResumedStep) {
	for index := range answers {
		delete(o, answers[index].Path().String())
	}
}

// check adds the paths that suspended in the last call and checks the result against the set: a suspended
// result lists exactly the open suspensions; a failure under OnErrorStop lists none and cancels exactly
// them, after which none is open; any other result leaves none open. Listed and canceled suspensions come
// in the order a walk of the state's JSON gives. It may run on a goroutine of its own, so it reports with
// Errorf.
func (o openSet) check(t *testing.T, run *treeRun, result *RunResult, err error) {
	t.Helper()

	for _, path := range run.gate.take() {
		o[path] = true
	}

	want := slices.Sorted(maps.Keys(o))
	walked := independentListing(t, stateMap(t, result.State), "")

	switch {
	case result.Status == StatusSuspended:
		if run.onError == OnErrorStop && result.State.recordsFailure() {
			t.Errorf("suspended under OnErrorStop with a failure recorded: %s", stateJSON(t, result.State))
		}

		assertPaths(t, "listed", listedPaths(result), walked)
		assertPaths(t, "listed, sorted", slices.Sorted(slices.Values(listedPaths(result))), want)
		assertPaths(t, "canceled while suspended", canceledPaths(result), nil)
	case err != nil && run.onError == OnErrorStop:
		assertPaths(t, "listed by a failed run", listedPaths(result), nil)
		assertPaths(t, "canceled", canceledPaths(result), walked)
		assertPaths(t, "canceled, sorted", slices.Sorted(slices.Values(canceledPaths(result))), want)
		clear(o)
	default:
		assertPaths(t, "open at the end", want, nil)
		assertPaths(t, "canceled", canceledPaths(result), nil)
	}
}

// drivenFailure is a failure-test run driven to its end: its last result and error, how many Resumes it took,
// the suspensions listed each round, and its handler calls.
type drivenFailure struct {
	err      error
	recorder *callRecorder
	result   RunResult
	listed   []string
	resumes  int
}

// trace is the suspensions listed each round followed by every handler call, in order.
func (r *drivenFailure) trace() string {
	return fmt.Sprint(r.listed, r.recorder.inOrder())
}

// checkFailingSuspensions runs tree to its end three times under the serial executor, once under the
// default loop, whose call order varies, checking each run against want, the reference run, and that the
// traces agree.
func checkFailingSuspensions(
	t *testing.T, label string, tree *failingTree, want *drivenFailure, coverage *failureCoverage,
) {
	t.Helper()

	repeats := 3
	if tree.shape.build == nil {
		repeats = 1
	}

	var first string

	for repeat := range repeats {
		run := runWithinDeadline(t, tree)
		coverage.add(run)

		if (run.err == nil) != (want.err == nil) {
			t.Fatalf("%s: error = %v, want one exactly when %v", label, run.err, want.err)
		}

		if tree.onError == OnErrorContinue {
			assertDeepEqual(t, label+": status", run.result.Status, want.result.Status)
			assertDeepEqual(t, label+": calls", run.recorder.sorted(), want.recorder.sorted())
		}

		if repeat == 0 {
			first = run.trace()
		}

		assertDeepEqual(t, label+": trace", run.trace(), first)
	}
}

// runWithinDeadline drives a fresh runner over tree to its end, failing the test if it takes longer than
// executorDeadline.
func runWithinDeadline(t *testing.T, tree *failingTree) *drivenFailure {
	t.Helper()

	run := tree.runner(t)
	done := make(chan *drivenFailure, 1)

	go func() { done <- driveFailing(t, run, tree.seed) }()

	select {
	case run := <-done:
		return run
	case <-time.After(executorDeadline):
		t.Fatalf("did not finish within %s", executorDeadline)

		return nil
	}
}

// driveFailing runs runner and resumes it, round by round, until it ends, answering the listed suspensions
// by answeredStatus but holding back the odd-indexed ones on even rounds. It may run on a goroutine of its
// own, so it reports failures with Errorf.
func driveFailing(t *testing.T, tree *treeRun, seed uint64) *drivenFailure {
	t.Helper()

	open := make(openSet)
	run := &drivenFailure{recorder: tree.recorder}
	run.result, run.err = tree.runner.Run(context.Background(), randomInputs())
	open.check(t, tree, &run.result, run.err)

	for ; run.err == nil && run.result.Status == StatusSuspended && run.resumes < 100; run.resumes++ {
		run.listed = append(run.listed, fmt.Sprint(listedPaths(&run.result)))
		answers := holdingBack(t, &run.result, run.resumes, seed)
		open.answered(answers)
		run.result, run.err = tree.runner.Resume(context.Background(), run.result.State, answers)
		open.check(t, tree, &run.result, run.err)

		if errors.Is(run.err, ErrNoSuspension) || errors.Is(run.err, ErrStateMismatch) {
			t.Errorf("Resume answering listed suspensions: %v", run.err)
		}
	}

	return run
}

// holdingBack answers the listed suspensions of result by answeredStatus, holding back the odd-indexed ones
// on even rounds.
func holdingBack(t *testing.T, result *RunResult, round int, seed uint64) []ResumedStep {
	t.Helper()

	answers := make([]ResumedStep, 0, len(result.Suspensions))

	for index := range result.Suspensions {
		waiting := &result.Suspensions[index]
		if round%2 == 0 && index%2 == 1 {
			continue
		}

		var value any

		if json.Unmarshal(waiting.Payload, &value) != nil {
			t.Errorf("undecodable payload %q", waiting.Payload)
		}

		status := answeredStatus(waiting.Path().String(), seed)
		if status != StatusSuccess {
			answers = append(answers, waiting.Resumed(status, nil))

			continue
		}

		answers = append(answers, waiting.Resumed(StatusSuccess, object(portA, value)))
	}

	return answers
}

// TestRandomTreesResumeFailedStates drives random trees, with and without loops, whose leaves fail, suspend,
// and are answered as failed, until they fail, in a Run or in a Resume; such a state may carry nested runs
// that were abandoned, cut short, restored but never mounted, or answered. It resumes that state twice with
// nothing. Each Resume must fail again, never with ErrStateMismatch or ErrNoSuspension, and must not panic;
// no leaf may run twice; and the second Resume, with nothing left to run, must call no handler and return
// the state the first returned.
func TestRandomTreesResumeFailedStates(t *testing.T) {
	t.Parallel()

	coverage := &failureCoverage{}

	t.Cleanup(func() { coverage.check(t) })

	for _, tree := range randomTrees(4) {
		for seed := range seedCount(20, 300) {
			for _, onError := range []OnError{OnErrorStop, OnErrorContinue} {
				for _, limit := range []int{0, 1} {
					shape := executorShape{name: "inline", build: inline}
					failing := &failingTree{tree: tree, shape: shape, onError: onError, seed: seed, limit: limit}
					label := fmt.Sprintf("%s, seed %d, %q, MaxParallel %d", tree.name, seed, onError, limit)

					checkFailedStateResumes(t, label, failing, coverage)
				}
			}
		}
	}
}

// checkFailedStateResumes drives tree to its end and, if it failed, resumes its state twice with nothing.
func checkFailedStateResumes(t *testing.T, label string, failing *failingTree, coverage *failureCoverage) {
	t.Helper()

	tree := failing.runner(t)
	run := driveFailing(t, tree, failing.seed)
	coverage.add(run)

	if run.err == nil {
		return
	}

	if failing.onError == OnErrorStop {
		calls := len(tree.recorder.inOrder())
		assertResumeStopped(t, tree.runner, &run.result)
		assertInt(t, label+": calls of a stopped Resume", len(tree.recorder.inOrder())-calls, 0)

		return
	}

	first := resumeFailed(t, label, tree.runner, &run.result)
	calls := len(tree.recorder.inOrder())
	second := resumeFailed(t, label, tree.runner, &first)

	assertInt(t, label+": calls of the second Resume", len(tree.recorder.inOrder())-calls, 0)
	assertDeepEqual(t, label+": state of the second Resume", stateJSON(t, second.State), stateJSON(t, first.State))
}

// resumeFailed resumes the state of a failed result with nothing under OnErrorContinue, checking that it
// fails again.
func resumeFailed(t *testing.T, label string, runner *Runner, failed *RunResult) RunResult {
	t.Helper()

	result, err := runner.Resume(t.Context(), roundTrip(t, failed.State), nil)
	if err == nil || errors.Is(err, ErrStateMismatch) || errors.Is(err, ErrNoSuspension) {
		t.Fatalf("%s: Resume of a failed state = %q, %v", label, result.Status, err)
	}

	assertPaths(t, label+": canceled", canceledPaths(&result), nil)

	return result
}

// independentListing lists the suspended invocations a state records from its JSON alone, depth first:
// steps in sorted ID order, which is plan order in the random trees, then invocations in order, and a
// nested state's list in place of the invocation holding it, whatever that invocation's status.
func independentListing(t *testing.T, raw map[string]any, prefix string) []string {
	t.Helper()

	steps := field[map[string]any](t, raw, "steps")

	var listed []string

	for _, id := range slices.Sorted(maps.Keys(steps)) {
		step := asType[map[string]any](t, steps[id])
		iteration := field[float64](t, field[map[string]any](t, step, "loop"), "iteration")

		for _, entry := range field[[]any](t, step, "jobs") {
			listed = append(listed, listedJob(t, asType[map[string]any](t, entry), id, int(iteration), prefix)...)
		}
	}

	return listed
}

// listedJob is what independentListing lists for job, an invocation of step id in a run at prefix.
func listedJob(t *testing.T, job map[string]any, id string, iteration int, prefix string) []string {
	t.Helper()

	nested := field[map[string]any](t, job, "nested")
	if nested == nil && job["status"] != string(StatusSuspended) {
		return nil
	}

	address := StepAddress{StepID: id, ScatterIndex: nil, Iteration: iteration}
	for _, coordinate := range field[[]any](t, job, "index") {
		address.ScatterIndex = append(address.ScatterIndex, int(asType[float64](t, coordinate)))
	}

	if nested != nil {
		return independentListing(t, nested, prefix+address.String()+"/")
	}

	return []string{prefix + address.String()}
}

// field is object[key] as a T, its zero value when absent, failing the test when it is something else.
func field[T any](t *testing.T, object map[string]any, key string) T {
	t.Helper()

	var zero T

	value, present := object[key]
	if !present {
		return zero
	}

	return asType[T](t, value)
}

// asType is value as a T, failing the test when it is something else.
func asType[T any](t *testing.T, value any) T {
	t.Helper()

	typed, isT := value.(T)
	if !isT {
		t.Errorf("%#v is a %T", value, value)
	}

	return typed
}

// stateMap decodes a state's JSON into maps.
func stateMap(t *testing.T, state RunState) map[string]any {
	t.Helper()

	var raw map[string]any

	err := json.Unmarshal([]byte(stateJSON(t, state)), &raw)
	if err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}

	return raw
}

// FuzzSuspensionListing runs the random tree of seed, with loops when seed is odd, whose leaves suspend at
// random, and answers, each round, the listed suspensions the bits of picks select, in an order they
// shuffle. Every round the listing must equal one computed from the state's JSON alone, the unanswered
// suspensions must stay listed in the same relative order, no leaf may run twice, and the run must end
// with the outputs of a run that never suspended.
func FuzzSuspensionListing(f *testing.F) {
	for seed := range uint64(8) {
		f.Add(seed, seed*0x9e3779b97f4a7c15)
	}

	f.Fuzz(func(t *testing.T, seed, picks uint64) {
		tree := randomTrees(0)[seed%2]
		reference := runWithin(t, treeRunner(t, tree.build(seed), echoLeafCall, nil), randomInputs())

		gate := &suspendOnce{t: t, seed: seed}
		runner := treeRunner(t, tree.build(seed), gate.handle, &Config{ExecuteFunc: inline()})
		result := mustRun(t, runner, randomInputs())
		r := &splitMix{state: picks}

		for round := 0; result.Status == StatusSuspended; round++ {
			if round > 2000 {
				t.Fatalf("still suspended after %d rounds", round)
			}

			assertPaths(t, "listed", listedPaths(&result), independentListing(t, stateMap(t, result.State), ""))

			result = resumeRound(t, runner, &result, answerSome, r)
		}

		assertDeepEqual(t, "final", result.Outputs[portA], reference.Outputs[portA])
	})
}

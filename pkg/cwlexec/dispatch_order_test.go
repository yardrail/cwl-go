package cwlexec

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// batchTrace records, per Pending batch, the invocations a serial ExecuteFunc ran, in the order it ran them.
type batchTrace struct {
	batches [][]string
	mu      sync.Mutex
}

// open starts a new batch.
func (b *batchTrace) open() {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.batches = append(b.batches, nil)
}

// add records a handler call in the current batch.
func (b *batchTrace) add(call *StepCall) {
	b.mu.Lock()
	defer b.mu.Unlock()

	last := len(b.batches) - 1
	b.batches[last] = append(b.batches[last], call.Path().String())
}

// take returns the batches recorded so far and starts over.
func (b *batchTrace) take() [][]string {
	b.mu.Lock()
	defer b.mu.Unlock()

	taken := b.batches
	b.batches = nil

	return taken
}

// executor is a serial ExecuteFunc that opens a batch in the trace for every Pending call that returns work.
func (b *batchTrace) executor() func(*DispatchLoop) error {
	return func(loop *DispatchLoop) error {
		for {
			pending := loop.Pending()
			if len(pending) == 0 && loop.InFlight() == 0 {
				return nil
			}

			b.open()

			for _, invocation := range pending {
				result, err := invocation.Run(context.Background())
				loop.Complete(invocation.ID(), result, err)
			}
		}
	}
}

// orderCase is one document without a subworkflow step, run, then resumed once per further element of
// resumes. Its expectations are in testdata/dispatch-order/<name>.json, the name lower-cased with dashes.
type orderCase struct {
	handler  func(context.Context, *StepCall) (Result, error)
	spec     *wfSpec
	inputs   map[string]any
	name     string
	onError  OnError
	resumes  [][]ResumedStep
	parallel int
	failing  bool // the run ends in a step failure, which Run reports as an error
	// answerAll: instead of resumes, each Resume answers every suspension the previous segment listed with
	// the value its payload carries, until the run ends.
	answerAll bool
}

// resumed are the answers the index-th segment, a Resume, gives the state previous left.
func (tc *orderCase) resumed(t *testing.T, index int, previous *RunResult) []ResumedStep {
	t.Helper()

	if tc.answerAll {
		return answerAll(t, previous)
	}

	return tc.resumes[index-1]
}

// more reports whether the case runs an index-th segment after last, the outcome of the one before it.
func (tc *orderCase) more(index int, last *RunResult) bool {
	if tc.answerAll {
		return index == 0 || last.Status == StatusSuspended
	}

	return index <= len(tc.resumes)
}

// orderGolden is what every segment (the Run, then each Resume) of an ordering fixture produced.
type orderGolden struct {
	Segments []orderSegment `json:"segments"`
}

// orderSegment is what one Run or Resume of an ordering fixture produced.
type orderSegment struct {
	Batches     [][]string      `json:"batches"`
	Suspensions []string        `json:"suspensions"`
	State       json.RawMessage `json:"state"`
}

// gateHandler suspends the named steps and answers every other call with the join rule.
func gateHandler(gates ...string) func(context.Context, *StepCall) (Result, error) {
	rest := joinHandler()

	return func(ctx context.Context, call *StepCall) (Result, error) {
		for _, gate := range gates {
			if call.StepID == gate {
				return call.Suspend(gate, []byte(gate))
			}
		}

		return rest(ctx, call)
	}
}

// suspendAtTwo suspends any invocation whose n is 2 and answers the rest with a = n + 1.
func suspendAtTwo(_ context.Context, call *StepCall) (Result, error) {
	if intOf(call.Inputs[portIn]) == 2 {
		return call.Suspend(call.StepID, nil)
	}

	return countUp(nil, call)
}

// loopBesideScatter is the loop fixture with an independent scattered step after it in plan order.
func loopBesideScatter() *wfSpec {
	spec := loopSpec(countLoop(whenBelow4, cwlcore.LoopAllIterations))
	spec.inputs = append(spec.inputs, "xs")
	spec.steps = append(spec.steps, scatterOverInput().steps...)
	spec.outputs = append(spec.outputs, outSpec{name: portSeen, sources: []string{stepFan + "/" + portA}})

	return spec
}

// skippedDependency lists late before gate, which late reads and which its when skips, then an independent
// step other.
func skippedDependency() *wfSpec {
	return &wfSpec{
		inputs: []string{"x"},
		steps: []stepSpec{
			{name: stepLate, in: []inSpec{{name: portIn, sources: []string{"gate/" + portA}}}, out: []string{portA}},
			{
				name: stepGate,
				in:   []inSpec{{name: portIn, sources: []string{"x"}}},
				out:  []string{portA},
				when: whenNever,
			},
			{name: "other", in: []inSpec{{name: portIn, sources: []string{"x"}}}, out: []string{portA}},
		},
		outputs: []outSpec{{name: portFinal, sources: []string{"late/" + portA}}},
	}
}

// failLeft fails the diamond's left branch and answers every other call with the join rule.
func failLeft(ctx context.Context, call *StepCall) (Result, error) {
	if call.StepID == stepLeft {
		return PermanentFail(errLeafRefused)
	}

	return joinHandler()(ctx, call)
}

// orderCases are the fixtures whose dispatch order, suspension order and serialized state are pinned.
func orderCases() []orderCase {
	seed := object("x", "seed")
	counting := func(_ context.Context, call *StepCall) (Result, error) { return countUp(nil, call) }

	return []orderCase{
		{name: "fan-out", spec: diamondWorkflow(), handler: joinHandler(), inputs: seed},
		{
			name: "scattered step", spec: scatterOverInput(), handler: identityHandler(),
			inputs: object("xs", list("a", "b", "c")),
		},
		{
			name: "MaxParallel 1", spec: diamondWorkflow(), handler: joinHandler(),
			inputs: seed, parallel: 1,
		},
		{
			name: "suspend and resume", spec: diamondWorkflow(),
			handler: gateHandler(stepLeft, stepRight), inputs: seed,
			resumes: [][]ResumedStep{{
				{StepID: stepRight, Status: StatusSuccess, Outputs: object(portA, "R")},
				{StepID: stepLeft, Status: StatusSuccess, Outputs: object(portA, "L")},
			}},
		},
		{
			name: "counter loop", spec: loopSpec(countLoop(whenBelow4, cwlcore.LoopAllIterations)),
			handler: counting, inputs: object(inN, int64(1)),
		},
		{
			name: "failure with continue", spec: diamondWorkflow(), handler: failLeft, inputs: seed,
			onError: OnErrorContinue, failing: true,
		},
		{
			// The one golden here not recorded on main: main hands out [other] then [late]. Pending now starts
			// steps to a fixpoint before handing any out, so late, unblocked by gate's skip, comes in the same
			// batch and in plan order.
			name: "skipped dependency", spec: skippedDependency(), handler: joinHandler(), inputs: seed,
		},
		{
			name: "loop and scatter suspend", spec: loopBesideScatter(),
			handler: suspendAtTwo, inputs: object(inN, int64(1), "xs", list(int64(1), int64(2), int64(3))),
			resumes: [][]ResumedStep{{
				{StepID: stepFan, ScatterIndex: []int{1}, Status: StatusSuccess, Outputs: object(portA, int64(20))},
				{StepID: stepIter, Iteration: 2, Status: StatusSuccess, Outputs: object(portA, int64(3))},
			}},
		},
	}
}

// TestDispatchOrderIsUnchangedWithoutSubworkflows pins what an embedding host that replays its commands
// depends on, for documents with no subworkflow step: the batches Pending hands out and their order, the
// order suspensions are listed in, and the bytes of the serialized state. Every fixture runs twice: under a
// serial ExecuteFunc, where the batches are observable, and under the default goroutine loop, where only
// the suspensions and the state are. The goldens were recorded before step addresses and nested-run
// inheritance existed; neither may change them.
func TestDispatchOrderIsUnchangedWithoutSubworkflows(t *testing.T) {
	t.Parallel()

	for _, tc := range orderCases() {
		for _, mode := range []dispatchMode{serialExecuteFunc, goroutineLoop} {
			t.Run(tc.name+", "+string(mode), func(t *testing.T) {
				t.Parallel()

				checkOrderCase(t, &tc, mode)
			})
		}
	}
}

// dispatchMode is how an ordering fixture's invocations are dispatched.
type dispatchMode string

const (
	// serialExecuteFunc runs each Pending batch in order through an ExecuteFunc; batches are observable.
	serialExecuteFunc dispatchMode = "ExecuteFunc"
	// goroutineLoop is the runner's default goroutine loop.
	goroutineLoop dispatchMode = "goroutine loop"
)

// checkOrderCase drives one ordering fixture through its segments and compares each with its golden. The
// batches are compared only under serialExecuteFunc.
func checkOrderCase(t *testing.T, tc *orderCase, mode dispatchMode) {
	t.Helper()

	serial := mode == serialExecuteFunc

	golden := readOrderGolden(t, strings.ToLower(strings.ReplaceAll(tc.name, " ", "-")))
	trace := &batchTrace{}
	registry := testRegistry(func(ctx context.Context, call *StepCall) (Result, error) {
		if serial {
			trace.add(call)
		}

		return tc.handler(ctx, call)
	})

	cfg := &Config{MaxParallel: tc.parallel, OnError: tc.onError}
	if serial {
		cfg.ExecuteFunc = trace.executor()
	}

	runner := mustRunner(t, tc.spec, registry, cfg)

	var (
		result RunResult
		count  int
	)

	for ; tc.more(count, &result); count++ {
		result = runSegment(t, runner, tc, count, &result)

		if count >= len(golden.Segments) {
			continue
		}

		want := &golden.Segments[count]

		if serial {
			assertDeepEqual(t, "batches", trace.take(), want.Batches)
		}

		assertDeepEqual(t, "suspensions", suspensionLabels(result.Suspensions), want.Suspensions)
		assertDeepEqual(t, "state", stateJSON(t, result.State), compactJSON(t, want.State))
	}

	assertInt(t, "segments", count, len(golden.Segments))
}

// readOrderGolden loads an ordering fixture's expectations.
func readOrderGolden(t *testing.T, name string) orderGolden {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join("testdata", "dispatch-order", name+".json"))
	if err != nil {
		t.Fatalf("reading the golden: %v", err)
	}

	var golden orderGolden

	err = json.Unmarshal(raw, &golden)
	if err != nil {
		t.Fatalf("decoding the golden: %v", err)
	}

	return golden
}

// runSegment runs the first segment or resumes the state of previous, the segment before, through JSON,
// failing the test on an error.
func runSegment(t *testing.T, runner *Runner, tc *orderCase, index int, previous *RunResult) RunResult {
	t.Helper()

	var (
		result RunResult
		err    error
	)

	if index == 0 {
		result, err = runner.Run(t.Context(), tc.inputs)
	} else {
		result, err = runner.Resume(t.Context(), roundTrip(t, previous.State), tc.resumed(t, index, previous))
	}

	if (err != nil) != tc.failing {
		t.Fatalf("segment %d: error = %v, want an error: %v", index, err, tc.failing)
	}

	return result
}

// suspensionLabels renders listed suspensions in order as their paths, e.g. "fan[1]", "iter#2" or
// "shards[1]/inner/inner"; nil when there are none.
func suspensionLabels(suspensions []Suspension) []string {
	var labels []string

	for index := range suspensions {
		labels = append(labels, suspensions[index].Path().String())
	}

	return labels
}

// stateJSON is a state's serialized form.
func stateJSON(t *testing.T, state RunState) string {
	t.Helper()

	encoded, err := json.Marshal(&state)
	if err != nil {
		t.Fatalf("json.Marshal(RunState): %v", err)
	}

	return string(encoded)
}

// compactJSON strips the insignificant whitespace of a golden, keeping its key order and content byte for byte.
func compactJSON(t *testing.T, raw json.RawMessage) string {
	t.Helper()

	var compacted bytes.Buffer

	err := json.Compact(&compacted, raw)
	if err != nil {
		t.Fatalf("json.Compact: %v", err)
	}

	return compacted.String()
}

// The steps of the mixedNesting fixture that run subworkflows.
const (
	stepShards = "shards"
	stepTail   = "tail"
)

// mixedNesting is a plain step between a scatter over a two-level subworkflow and a one-level subworkflow,
// in that plan order.
func mixedNesting() *wfSpec {
	return &wfSpec{
		inputs: []string{subIn},
		steps: []stepSpec{
			{
				name: stepShards, run: subWorkflow(midURI, subWorkflow(innerURI, nil)), scatter: []string{subIn},
				in: []inSpec{{name: subIn, sources: []string{subIn}}}, out: []string{portA},
			},
			{name: cltSolo, in: []inSpec{{name: subIn, sources: []string{subIn}}}, out: []string{portA}},
			{
				name: stepTail,
				run:  subWorkflow(subURI, nil),
				in:   []inSpec{{name: subIn, sources: []string{"solo/" + portA}}},
				out:  []string{portA},
			},
		},
		outputs: []outSpec{{name: portFinal, sources: []string{stepTail + "/" + portA}}},
	}
}

// suspendSecondShard suspends the leaf of shard [1] and echoes everything else.
func suspendSecondShard(_ context.Context, call *StepCall) (Result, error) {
	if len(call.Parent) > 0 && slices.Equal(call.Parent[0].ScatterIndex, []int{1}) {
		return call.Suspend(call.StepID, nil)
	}

	return Success(object(portA, call.Inputs[subIn]))
}

// nestedOrderCases are fixtures with subworkflow steps. Their goldens pin the order the single dispatch loop
// hands out invocations across depths: each level's own ready invocations in plan order, then those of the
// nested runs it started, in the order they were started.
func nestedOrderCases() []orderCase {
	echo := func(_ context.Context, call *StepCall) (Result, error) { return countEither(call) }

	return []orderCase{
		{name: "nested mixed", spec: mixedNesting(), handler: echoLeafCall, inputs: object(subIn, list("a", "b"))},
		{
			name:    "nested suspend",
			spec:    mixedNesting(),
			handler: suspendSecondShard,
			inputs:  object(subIn, list("a", "b")),
			resumes: [][]ResumedStep{{
				{
					StepID: stepShards, ScatterIndex: []int{1}, Status: StatusSuccess, Outputs: object(portA, "B"),
					ReplaceNested: true,
				},
			}},
		},
		{
			name: "nested loop", spec: nestedLoopSpec(cwlcore.LoopAllIterations), handler: echo,
			inputs: object(subIn, int64(1)),
		},
	}
}

// TestNestedDispatchOrder pins dispatch order, suspension order and state for documents with subworkflow
// steps, under a serial ExecuteFunc and the default goroutine loop.
func TestNestedDispatchOrder(t *testing.T) {
	t.Parallel()

	for _, tc := range nestedOrderCases() {
		for _, mode := range []dispatchMode{serialExecuteFunc, goroutineLoop} {
			t.Run(tc.name+", "+string(mode), func(t *testing.T) {
				t.Parallel()

				checkOrderCase(t, &tc, mode)
			})
		}
	}
}

// callOrderGolden is the order handlers were called in, across every segment of a fixture.
type callOrderGolden struct {
	Calls []string `json:"calls"`
}

// TestNestedCallOrderUnderMaxParallel1 pins the order across depths under concurrent executors too: with
// MaxParallel 1 only one invocation is ever in flight, so the order handlers are called in is the order the
// loop hands them out, whatever executor runs them.
func TestNestedCallOrderUnderMaxParallel1(t *testing.T) {
	t.Parallel()

	shapes := []executorShape{{name: shapeDefaultLoop, build: nil}, {name: "shared pool of 4", build: sharedPool(4)}}

	for _, tc := range nestedOrderCases() {
		for _, shape := range shapes {
			t.Run(tc.name+", "+shape.name, func(t *testing.T) {
				t.Parallel()

				golden := readCallOrderGolden(t, tc.name)

				assertDeepEqual(t, "calls", callOrder(t, &tc, shape), golden.Calls)
			})
		}
	}
}

// readCallOrderGolden loads the MaxParallel 1 call order of the fixture called name.
func readCallOrderGolden(t *testing.T, name string) callOrderGolden {
	t.Helper()

	var golden callOrderGolden

	raw, err := os.ReadFile(filepath.Join("testdata", "dispatch-order",
		strings.ToLower(strings.ReplaceAll(name, " ", "-"))+"-maxparallel-1.json"))
	if err == nil {
		err = json.Unmarshal(raw, &golden)
	}

	if err != nil {
		t.Fatalf("reading the golden: %v", err)
	}

	return golden
}

// callOrder drives tc through its segments under MaxParallel 1 and the given executor, returning the path
// of every handler call in order.
func callOrder(t *testing.T, tc *orderCase, shape executorShape) []string {
	t.Helper()

	recorder := &callRecorder{}
	registry := testRegistry(recorder.wrap(tc.handler))

	runner := mustRunner(t, tc.spec, registry, shapeConfig(shape, &Config{MaxParallel: 1}))

	var result RunResult

	for index := 0; tc.more(index, &result); index++ {
		result = runSegment(t, runner, tc, index, &result)
	}

	return recorder.inOrder()
}

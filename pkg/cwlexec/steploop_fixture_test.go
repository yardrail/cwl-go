package cwlexec

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"testing"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// The names the loop fixtures share.
const (
	stepIter = "iter"
	inN      = "n"
	inK      = "k"
	portIter = stepIter + "/" + portA

	// The conditions the loop fixtures iterate under.
	whenBelow4  = "$(inputs.n < 4)"
	whenBelow10 = "$(inputs.n < 10)"
	whenBelow20 = "$(inputs.n < 20)"
	whenAlways  = "$(true)"

	// stepSibling and stepAfter are steps beside and after iter.
	stepSibling = "sibling"
	stepAfter   = "downstream"

	// bogusOutputMethod is an output method no loop has.
	bogusOutputMethod cwlcore.LoopOutputMethod = "bogus"
)

// errIteration is what a fixture handler fails an iteration with.
var errIteration = errors.New("the iteration refused")

// sourceRule builds a loop entry reading the named step outputs.
func sourceRule(id string, sources ...string) cwlcore.LoopInput {
	return cwlcore.LoopInput{ID: id, Source: sources}
}

// whileLoop builds a loop rule over entries.
func whileLoop(when string, method cwlcore.LoopOutputMethod, entries ...cwlcore.LoopInput) *cwlcore.StepLoop {
	return &cwlcore.StepLoop{When: cwlcore.Expression(when), OutputMethod: method, Inputs: entries}
}

// countLoop is the counter loop most fixtures run: n <- a while the condition holds.
func countLoop(when string, method cwlcore.LoopOutputMethod) *cwlcore.StepLoop {
	return whileLoop(when, method, sourceRule(inN, portA))
}

// loopSpec is the shared loop fixture: inputs n and k, one step iter (in n <- n, k <- k; out a) carrying
// loop, and the output final <- iter/a.
func loopSpec(loop *cwlcore.StepLoop) *wfSpec {
	return &wfSpec{
		inputs: []string{inN, inK},
		steps: []stepSpec{{
			name: stepIter,
			in:   []inSpec{{name: inN, sources: []string{inN}}, {name: inK, sources: []string{inK}}},
			out:  []string{portA},
			loop: loop,
		}},
		outputs: []outSpec{{name: portFinal, sources: []string{portIter}}},
	}
}

// callLog records every call a fixture handler receives, in order. Safe for concurrent use.
type callLog struct {
	calls []*StepCall
	mu    sync.Mutex
}

// add records one call.
func (c *callLog) add(call *StepCall) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.calls = append(c.calls, call)
}

// of returns the recorded calls to step, in order.
func (c *callLog) of(step string) []*StepCall {
	c.mu.Lock()
	defer c.mu.Unlock()

	kept := make([]*StepCall, 0, len(c.calls))

	for _, call := range c.calls {
		if call.StepID == step {
			kept = append(kept, call)
		}
	}

	return kept
}

// iterations returns the Iteration of every recorded call to iter, in order.
func (c *callLog) iterations() []int {
	calls := c.of(stepIter)
	seen := make([]int, 0, len(calls))

	for _, call := range calls {
		seen = append(seen, call.Iteration)
	}

	return seen
}

// loopHandler answers one call; log is the run's call log, recorded before the handler runs.
type loopHandler func(log *callLog, call *StepCall) (Result, error)

// logged builds a registry whose fixture handler records every call into log before answering it.
func logged(log *callLog, handler loopHandler) *Registry {
	return testRegistry(func(_ context.Context, call *StepCall) (Result, error) {
		log.add(call)

		return handler(log, call)
	})
}

// intOf reads a number a fixture threads through a loop.
func intOf(value any) int64 {
	switch typed := value.(type) {
	case int64:
		return typed
	case int:
		return int64(typed)
	case float64:
		return int64(typed)
	default:
		panic(fmt.Sprintf("intOf: %T %v is not a number", value, value))
	}
}

// countUp answers a = n + 1.
func countUp(_ *callLog, call *StepCall) (Result, error) {
	return Success(object(portA, intOf(call.Inputs[inN])+1))
}

// smallOrBig answers small = n + 1 below 5 and big = n + 3 from 5 on, the other null.
func smallOrBig(_ *callLog, call *StepCall) (Result, error) {
	n := intOf(call.Inputs[inN])
	if n < 5 {
		return Success(object(portSmall, n+1, portBig, nil))
	}

	return Success(object(portSmall, nil, portBig, n+3))
}

// The ports of the smallOrBig handler.
const (
	portSmall = "small"
	portBig   = "big"
)

// loopRecord returns the recorded loop progress of a step in a snapshot.
func loopRecord(t *testing.T, state *RunState, step string) *loopState {
	t.Helper()

	recorded := state.steps[step]
	if recorded == nil || recorded.Loop == nil {
		t.Fatalf("state records no loop progress for step %q", step)
	}

	return recorded.Loop
}

// runLoopFixture builds a runner over spec and runs it, returning the result and the run error.
func runLoopFixture(
	t *testing.T, spec *wfSpec, registry *Registry, cfg *Config, inputs map[string]any,
) (RunResult, error) {
	t.Helper()

	runner := mustRunner(t, spec, registry, cfg)

	return runner.Run(WithSubworkflows(t.Context(), registry, cfg), maps.Clone(inputs))
}

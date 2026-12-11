package cwlexec

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// loopingMiddle is subWorkflow(midURI, subWorkflow(innerURI, nil)) whose step loops while x < 3: x <- a.
// Under leafCountUp it runs two iterations for x = 1 and one for x = 2.
func loopingMiddle() *cwlcore.Workflow {
	middle := subWorkflow(midURI, subWorkflow(innerURI, nil))
	middle.Steps[0].Loop = whileLoop("$(inputs.x < 3)", "", cwlcore.LoopInput{
		ID:     midURI + "/" + subStep + "/" + subIn,
		Source: []string{midURI + "/" + subStep + "/" + portA},
	})

	return middle
}

// pathCallCases are the fixtures TestStepCallCarriesItsParent runs, with the Parent and the Path every leaf
// call must carry, sorted.
func pathCallCases() []struct {
	spec        *wfSpec
	inputs      map[string]any
	name        string
	wantParents []string
	wantPaths   []string
} {
	return []struct {
		spec        *wfSpec
		inputs      map[string]any
		name        string
		wantParents []string
		wantPaths   []string
	}{
		{
			name: "top level", spec: linearWorkflow(), inputs: object("x", int64(1)),
			wantParents: []string{"", ""}, wantPaths: []string{"s1", "s2"},
		},
		{
			name: "one level", spec: outerSpec(subWorkflow(subURI, nil), nil), inputs: object(subIn, int64(1)),
			wantParents: []string{stepNested}, wantPaths: []string{pathNestedInner},
		},
		{
			name: "two levels",
			spec: outerSpec(subWorkflow(midURI, subWorkflow(innerURI, nil)), nil),
			inputs: object(
				subIn,
				int64(1),
			),
			wantParents: []string{pathNestedInner},
			wantPaths:   []string{"nested/inner/inner"},
		},
		{
			name: "scattered", spec: outerSpec(subWorkflow(subURI, nil), []string{subIn}),
			inputs:      object(subIn, list(int64(1), int64(2))),
			wantParents: []string{"nested[0]", "nested[1]"}, wantPaths: []string{"nested[0]/inner", "nested[1]/inner"},
		},
		{
			name: "loop body", spec: nestedLoopSpec(cwlcore.LoopAllIterations), inputs: object(subIn, int64(1)),
			wantParents: []string{"nested#1", "nested#2", "nested#3"},
			wantPaths:   []string{"nested#1/inner", "nested#2/inner", "nested#3/inner"},
		},
		{
			name: "scatter, loop, workflow", spec: outerSpec(loopingMiddle(), []string{subIn}),
			inputs:      object(subIn, list(int64(1), int64(2))),
			wantParents: []string{"nested[0]/inner#1", "nested[0]/inner#2", "nested[1]/inner#1"},
			wantPaths:   []string{"nested[0]/inner#1/inner", "nested[0]/inner#2/inner", "nested[1]/inner#1/inner"},
		},
	}
}

// countEither answers a = x + 1, or a = n + 1 for a step that reads n.
func countEither(call *StepCall) (Result, error) {
	value, found := call.Inputs[subIn]
	if !found {
		value = call.Inputs[portIn]
	}

	return Success(object(portA, intOf(value)+1))
}

func TestStepCallCarriesItsParent(t *testing.T) {
	t.Parallel()

	for _, tc := range pathCallCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var (
				mu      sync.Mutex
				parents []string
				paths   []string
			)

			registry := testRegistry(func(_ context.Context, call *StepCall) (Result, error) {
				mu.Lock()
				defer mu.Unlock()

				parents = append(parents, call.Parent.String())
				paths = append(paths, call.Path().String())

				if !call.Path()[len(call.Path())-1:].Equal(StepPath{call.Address()}) {
					t.Errorf("Path() of %s does not end in Address()", call.Path())
				}

				return countEither(call)
			})

			_ = mustRun(t, mustRunner(t, tc.spec, registry, nil), tc.inputs)

			slices.Sort(parents)
			slices.Sort(paths)
			assertDeepEqual(t, "leaf parents", parents, tc.wantParents)
			assertDeepEqual(t, "leaf paths", paths, tc.wantPaths)
		})
	}
}

func TestStepCallPathSharesNoMemory(t *testing.T) {
	t.Parallel()

	call := &StepCall{
		StepID:       "review",
		ScatterIndex: []int{1},
		Iteration:    2,
		Parent:       StepPath{{StepID: "batch", ScatterIndex: []int{0}}},
	}

	path := call.Path()
	path[0].ScatterIndex[0], path[1].ScatterIndex[0] = 9, 9

	address := call.Address()
	address.ScatterIndex[0] = 9

	assertDeepEqual(t, "call after mutating its path", call.Path().String(), "batch[0]/review[1]#2")
}

// TestStepInvocationPath pins the address a host reads off every dispatched invocation, at every level,
// in the order the run's one dispatch loop hands them out.
func TestStepInvocationPath(t *testing.T) {
	t.Parallel()

	var (
		mu         sync.Mutex
		dispatched []string
	)

	executor := func(loop *DispatchLoop) error {
		for {
			pending := loop.Pending()
			if len(pending) == 0 && loop.InFlight() == 0 {
				return nil
			}

			for _, invocation := range pending {
				mu.Lock()

				dispatched = append(dispatched, invocation.Path().String())

				mu.Unlock()

				result, err := invocation.Run(context.Background())
				loop.Complete(invocation.ID(), result, err)
			}
		}
	}

	registry := testRegistry(func(_ context.Context, call *StepCall) (Result, error) {
		return Success(object(portA, intOf(call.Inputs[subIn])+1))
	})
	runner := mustRunner(t, outerSpec(loopingMiddle(), []string{subIn}), registry, &Config{ExecuteFunc: executor})

	_ = mustRun(t, runner, object(subIn, list(int64(1), int64(2))))

	// Only invocations that run a handler are handed out, every level's in one loop: the first batch holds
	// each shard's first iteration, the second the iteration the first shard's loop goes on to.
	assertDeepEqual(t, "dispatched", dispatched, []string{
		"nested[0]/inner#1/inner",
		"nested[1]/inner#1/inner",
		"nested[0]/inner#2/inner",
	})
}

// TestScheduledCallsShareNoParent pins that the calls one nested run dispatches do not share the memory of
// their Parent: a handler that edits its own call's Parent must not change a sibling's address.
func TestScheduledCallsShareNoParent(t *testing.T) {
	t.Parallel()

	var (
		mu         sync.Mutex
		besidePath []string
	)

	registry := testRegistry(func(_ context.Context, call *StepCall) (Result, error) {
		mu.Lock()
		defer mu.Unlock()

		if call.StepID == subStep {
			call.Parent[0].StepID = "corrupted"
			call.Parent[0].ScatterIndex[0] = 99
		} else {
			besidePath = append(besidePath, call.Path().String())
		}

		return Success(object(portA, call.Inputs[subIn]))
	})

	// The serial executor, inherited by the nested runs, runs subStep before beside within each nested run,
	// after both calls were built.
	runner := mustRunner(
		t,
		outerSpec(besideWorkflow(), []string{subIn}),
		registry,
		&Config{ExecuteFunc: serialExecutor()},
	)
	_ = mustRun(t, runner, object(subIn, list(valueOne, valueTwo)))

	slices.Sort(besidePath)
	assertDeepEqual(t, "paths of the sibling steps", besidePath, []string{"nested[0]/beside", "nested[1]/beside"})
}

// TestStepInvocationPathSharesNoMemory pins that editing the path StepInvocation.Path returned changes
// neither the invocation's next answer nor the address its call carries.
func TestStepInvocationPathSharesNoMemory(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		repeated []string
		seen     []string
	)

	executor := func(loop *DispatchLoop) error {
		for {
			pending := loop.Pending()
			if len(pending) == 0 && loop.InFlight() == 0 {
				return nil
			}

			for _, invocation := range pending {
				edited := invocation.Path()
				edited[0].StepID = "corrupted"
				edited[0].ScatterIndex[0] = 99

				mu.Lock()

				repeated = append(repeated, invocation.Path().String())

				mu.Unlock()

				result, err := invocation.Run(context.Background())
				loop.Complete(invocation.ID(), result, err)
			}
		}
	}

	registry := testRegistry(func(_ context.Context, call *StepCall) (Result, error) {
		mu.Lock()
		defer mu.Unlock()

		seen = append(seen, call.Path().String())

		return Success(object(portA, call.Inputs[portIn]))
	})

	runner := mustRunner(t, scatterOverInput(), registry, &Config{ExecuteFunc: executor})
	_ = mustRun(t, runner, object("xs", list("a", "b")))

	assertDeepEqual(t, "Path after editing an earlier result", repeated, []string{"fan[0]", "fan[1]"})
	assertDeepEqual(t, "call paths", seen, []string{"fan[0]", "fan[1]"})
}

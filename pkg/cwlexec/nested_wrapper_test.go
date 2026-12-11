package cwlexec

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// errRunaway is what the wrapping fixtures fail with when nesting goes deeper than any fixture needs.
var errRunaway = errors.New("runaway recursion")

// maxFixtureDepth bounds how many nested runs a wrapping fixture lets the built-in handler start.
const maxFixtureDepth = 50

// rebuildCall copies the exported fields of call into a new StepCall, as a wrapper outside this package
// that sets every field explicitly must: the engine's link to the dispatching runner is not copied.
func rebuildCall(call *StepCall) *StepCall {
	return &StepCall{
		StepID: call.StepID, Process: call.Process, Class: call.Class, Inputs: call.Inputs,
		ScatterIndex: call.ScatterIndex, Iteration: call.Iteration, Parent: call.Parent,
		Requirements: call.Requirements, Resources: call.Resources,
		ContainerExecutor: call.ContainerExecutor, OutputResolver: call.OutputResolver,
		Containers: call.Containers, OutDir: call.OutDir, TmpDir: call.TmpDir, Eval: call.Eval,
		Logger: call.Logger, NoComputeChecksum: call.NoComputeChecksum,
	}
}

// wrapWorkflowHandler registers, for the Workflow class on registry, a handler that hands the built-in one
// the call forward returns, and fails once more than maxFixtureDepth nested runs were started.
func wrapWorkflowHandler(registry *Registry, forward func(*StepCall) *StepCall) {
	builtin, _ := NewRegistry().Handler(Class(cwlcore.ClassWorkflow))
	depth := &atomic.Int64{}

	registry.Register(
		Class(cwlcore.ClassWorkflow),
		HandlerFunc(func(ctx context.Context, call *StepCall) (Result, error) {
			if depth.Add(1) > maxFixtureDepth {
				return PermanentFail(errRunaway)
			}

			return builtin.Execute(ctx, forward(call))
		}),
	)
}

// TestRebuildingWrapperStillDetectsCycles pins cycle detection behind a Workflow-handler wrapper that
// passes on a rebuilt StepCall, in the registry nested runs use: the ancestor chain must not depend on the
// engine's link on the call alone.
func TestRebuildingWrapperStillDetectsCycles(t *testing.T) {
	t.Parallel()

	direct := subWorkflow(subURI, nil)
	direct.Steps[0].Run.Process = direct

	first := subWorkflow(subURI, nil)
	second := subWorkflow(midURI, first)
	first.Steps[0].Run.Process = second

	cases := []struct {
		workflow *cwlcore.Workflow
		name     string
		override bool
	}{
		{name: "direct, wrapper carried by WithSubworkflows", workflow: direct, override: true},
		{name: "mutual, wrapper carried by WithSubworkflows", workflow: first, override: true},
		{name: "direct, wrapper in the runner's registry", workflow: direct},
		{name: "mutual, wrapper in the runner's registry", workflow: first},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			registry := testRegistry(constOutputs(object(portA, valueOne)))
			wrapWorkflowHandler(registry, rebuildCall)

			ctx := t.Context()
			if tc.override {
				ctx = WithSubworkflows(ctx, registry, nil)
			}

			_, err := mustRunner(t, outerSpec(tc.workflow, nil), registry, nil).Run(ctx, object(subIn, valueOne))
			if !errors.Is(err, ErrSubworkflowCycle) {
				t.Fatalf("error = %v, want ErrSubworkflowCycle", err)
			}
		})
	}
}

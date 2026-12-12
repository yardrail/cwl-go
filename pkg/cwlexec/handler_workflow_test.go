package cwlexec

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// The sentinels the nesting fixtures fail with, so that a failure crossing the boundary can be
// classified rather than matched by message.
var (
	errLeafRefused  = errors.New("the leaf refused")
	errNestedSaidSo = errors.New("the nested run said so")
)

// The identifiers and names the nested-workflow fixtures are built from. Each nested workflow gets a
// base of its own so that a workflow nested inside another never shares a resolved identifier with
// it, which is what a document with two files would give.
const (
	subURI   = "file:///sub.cwl#sub"
	midURI   = "file:///mid.cwl#mid"
	innerURI = "file:///inner.cwl#inner"

	// subIn is the input every nested fixture takes, and subStep the single step it runs.
	subIn   = "x"
	subStep = "inner"

	// stepNested is the name of the outer step whose run: is a nested workflow.
	stepNested = "nested"

	// valueOne is the value the fixtures thread through the nesting.
	valueOne = "one"
)

// subWorkflow builds a nested workflow at base: one input, one step running run, and one output
// wired to that step's port.
//
// It is deliberately the smallest workflow that still has an edge in it — an input flowing into a
// step and a step output flowing out — because what these tests exercise is the boundary between two
// runs, not the scheduling inside either of them.
func subWorkflow(base string, run cwlcore.Process) *cwlcore.Workflow {
	const port = portA

	if run == nil {
		run = newOperation(base+"/"+subStep+"/run", []string{subIn}, []string{port}, nil)
	}

	workflow := &cwlcore.Workflow{}
	workflow.ID = base

	input := cwlcore.WorkflowInputParameter{
		IDField: base + "/" + subIn,
	}
	workflow.Inputs = []cwlcore.WorkflowInputParameter{input}

	workflow.Steps = []cwlcore.WorkflowStep{{
		ID:  base + "/" + subStep,
		Run: cwlcore.StepRun{Process: run},
		In: []cwlcore.WorkflowStepInput{{
			ID:     base + "/" + subStep + "/" + subIn,
			Source: []string{base + "/" + subIn},
		}},
		Out: []cwlcore.WorkflowStepOutput{{ID: base + "/" + subStep + "/" + port}},
	}}

	output := cwlcore.WorkflowOutputParameter{
		OutputSource: []string{base + "/" + subStep + "/" + port},
		IDField:      base + "/" + port,
	}
	workflow.Outputs = []cwlcore.WorkflowOutputParameter{output}

	return workflow
}

// outerSpec describes the outer workflow every nesting fixture shares: one input, one step whose
// run: is sub, and one output reading that step's port.
func outerSpec(sub cwlcore.Process, scatter []string) *wfSpec {
	return &wfSpec{
		inputs: []string{subIn},
		steps: []stepSpec{{
			name:    stepNested,
			run:     sub,
			in:      []inSpec{{name: subIn, sources: []string{subIn}}},
			out:     []string{portA},
			scatter: scatter,
		}},
		outputs: []outSpec{{name: portFinal, sources: []string{stepNested + "/" + portA}}},
	}
}

// runNested executes runner under a plain context, failing the test on an error. The nested runs get the
// runner's own registry and config by inheritance; nothing is carried in the context.
func runNested(t *testing.T, runner *Runner, inputs map[string]any) RunResult {
	t.Helper()

	result, err := runner.Run(t.Context(), inputs)
	if err != nil {
		t.Fatalf("Run: unexpected error: %v", err)
	}

	return result
}

// subCall builds a [StepCall] for a subworkflow by hand, the way a caller driving one process
// directly would, so that the handler's own gates can be tested without a run around them.
func subCall(process cwlcore.Process, scope *cwlcore.RequirementScope) *StepCall {
	return &StepCall{
		StepID:       stepNested,
		Process:      process,
		Class:        Class(cwlcore.ClassWorkflow),
		Inputs:       object(subIn, valueOne),
		Requirements: scope,
	}
}

// subworkflowScope is the requirement scope a step running a subworkflow is handed by the plan.
func subworkflowScope(sub cwlcore.Process) *cwlcore.RequirementScope {
	workflow := buildWorkflow(&wfSpec{})

	return cwlcore.NewScope(workflow).Push(nil, nil).PushProcess(sub)
}

func TestSubworkflowRunsAsANestedRun(t *testing.T) {
	t.Parallel()

	sub := subWorkflow(subURI, nil)
	registry := testRegistry(constOutputs(object(portA, valueOne)))

	result := runNested(t, mustRunner(t, outerSpec(sub, nil), registry, nil), object(subIn, valueOne))

	if result.Status != StatusSuccess {
		t.Fatalf("status = %q, want success", result.Status)
	}

	if got := result.Outputs[portFinal]; got != valueOne {
		t.Fatalf("outputs[%q] = %v, want %q", portFinal, got, valueOne)
	}
}

func TestSubworkflowNestsTwoLevels(t *testing.T) {
	t.Parallel()

	inner := subWorkflow(innerURI, nil)
	middle := subWorkflow(midURI, inner)
	registry := testRegistry(constOutputs(object(portA, valueOne)))

	result := runNested(t, mustRunner(t, outerSpec(middle, nil), registry, nil), object(subIn, valueOne))

	if got := result.Outputs[portFinal]; got != valueOne {
		t.Fatalf("outputs[%q] = %v, want %q; a value must flow through two levels", portFinal, got, valueOne)
	}
}

func TestSubworkflowInheritsRequirements(t *testing.T) {
	t.Parallel()

	// The tool needs JavaScript, and only the outer workflow declares InlineJavascriptRequirement.
	tool := newExpressionTool("${return {a: inputs."+subIn+" + \"-js\"};}", subURI+"/"+subStep+"/run/"+portA)
	tool.Inputs = []cwlcore.WorkflowInputParameter{{}}
	tool.Inputs[0].IDField = subURI + "/" + subStep + "/run/" + subIn

	sub := subWorkflow(subURI, tool)

	registry := NewRegistry()

	result := runNested(t, mustRunner(t, outerSpec(sub, nil), registry, nil), object(subIn, valueOne))

	if got := result.Outputs[portFinal]; got != valueOne+"-js" {
		t.Fatalf("outputs[%q] = %v, want %q; the nested run must inherit the outer requirements",
			portFinal, got, valueOne+"-js")
	}
}

func TestInheritRequirementsWithoutAScope(t *testing.T) {
	t.Parallel()

	sub := subWorkflow(subURI, nil)

	if got := inheritRequirements(sub, nil); got != sub {
		t.Fatal("a call with no requirement scope must plan over the workflow itself")
	}
}

func TestSubworkflowNeedsItsFeatureRequirement(t *testing.T) {
	t.Parallel()

	sub := subWorkflow(subURI, nil)

	// The plan refuses the step before the run starts, which is where a document author sees it.
	spec := outerSpec(sub, nil)
	spec.noFeatures = true

	_, err := NewRunner(t.Context(), buildWorkflow(spec), testRegistry(constOutputs(nil)), nil)
	if !errors.Is(err, ErrRequirementNotInScope) {
		t.Fatalf("NewRunner error = %v, want ErrRequirementNotInScope", err)
	}
}

func TestSubworkflowSelfInvocationIsFatal(t *testing.T) {
	t.Parallel()

	direct := subWorkflow(subURI, nil)
	direct.Steps[0].Run.Process = direct

	first := subWorkflow(subURI, nil)
	second := subWorkflow(midURI, first)
	first.Steps[0].Run.Process = second

	for name, workflow := range map[string]*cwlcore.Workflow{
		"direct":   direct,
		"indirect": first,
	} {
		spec := outerSpec(workflow, nil)
		registry := testRegistry(constOutputs(object(portA, valueOne)))

		_, err := mustRunner(t, spec, registry, nil).Run(t.Context(), object(subIn, valueOne))

		if !errors.Is(err, ErrSubworkflowCycle) {
			t.Fatalf("%s: error = %v, want ErrSubworkflowCycle", name, err)
		}
	}
}

func TestSubworkflowFailurePropagates(t *testing.T) {
	t.Parallel()

	sentinel := errLeafRefused

	cases := map[string]struct {
		fail func(error) (Result, error)
		want Status
	}{
		"permanent": {fail: PermanentFail, want: StatusPermanentFail},
		"temporary": {fail: TemporaryFail, want: StatusTemporaryFail},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			sub := subWorkflow(subURI, nil)
			registry := testRegistry(func(_ context.Context, _ *StepCall) (Result, error) {
				return tc.fail(sentinel)
			})

			result, err := mustRunner(t, outerSpec(sub, nil), registry, nil).
				Run(t.Context(), object(subIn, valueOne))

			if !errors.Is(err, sentinel) {
				t.Fatalf("error = %v, want the leaf's own error", err)
			}

			if result.Status != tc.want {
				t.Fatalf("status = %q, want %q; the nested verdict must survive the boundary",
					result.Status, tc.want)
			}
		})
	}
}

func TestSubworkflowRejectsAnUnplannableNestedRun(t *testing.T) {
	t.Parallel()

	// The nested workflow's output reads a port no step publishes, which only its own plan can
	// discover — the outer plan never looks inside a subworkflow.
	sub := subWorkflow(subURI, nil)
	sub.Outputs[0].OutputSource = []string{subURI + "/" + subStep + "/" + portB}

	registry := testRegistry(constOutputs(object(portA, valueOne)))

	_, err := mustRunner(t, outerSpec(sub, nil), registry, nil).Run(t.Context(), object(subIn, valueOne))

	if !errors.Is(err, ErrUnknownSource) {
		t.Fatalf("error = %v, want ErrUnknownSource", err)
	}
}

func TestSubworkflowUnderScatter(t *testing.T) {
	t.Parallel()

	sub := subWorkflow(subURI, nil)

	var (
		mutex sync.Mutex
		dirs  []string
	)

	registry := testRegistry(func(_ context.Context, call *StepCall) (Result, error) {
		mutex.Lock()

		dirs = append(dirs, call.OutDir)

		mutex.Unlock()

		return Success(object(portA, call.Inputs[subIn]))
	})

	cfg := &Config{OutDir: "/runs/out"}
	runner := mustRunner(t, outerSpec(sub, []string{subIn}), registry, cfg)

	result := runNested(t, runner, object(subIn, []any{valueOne, valueTwo}))

	gathered, ok := result.Outputs[portFinal].([]any)
	if !ok || len(gathered) != 2 || gathered[0] != valueOne || gathered[1] != valueTwo {
		t.Fatalf("outputs[%q] = %#v, want the two elements gathered in order", portFinal, result.Outputs[portFinal])
	}

	// Each sub-job's nested run must work inside its own invocation directory, or two elements of
	// one scatter would write over each other.
	mutex.Lock()
	defer mutex.Unlock()

	if len(dirs) != 2 || dirs[0] == dirs[1] {
		t.Fatalf("nested output directories = %q, want two distinct paths under the step's own", dirs)
	}

	for _, dir := range dirs {
		if !strings.HasPrefix(dir, "/runs/out/"+stepNested+"_") {
			t.Fatalf("nested output directory %q is not inside the scattered step's own directory", dir)
		}
	}
}

func TestSubworkflowHonoursCancellation(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	sub := subWorkflow(subURI, nil)

	registry := testRegistry(func(inner context.Context, _ *StepCall) (Result, error) {
		close(started)
		<-inner.Done()

		return PermanentFail(inner.Err())
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	runner := mustRunner(t, outerSpec(sub, nil), registry, nil)

	go func() {
		<-started
		cancel()
	}()

	_, err := runner.Run(ctx, object(subIn, valueOne))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled to reach the leaf of the nesting", err)
	}
}

// The token and payload the nested leaf handler suspends with, which must reach the caller untouched.
const (
	leafToken   = "waiting-on-a-human"
	leafPayload = "opaque"
)

// suspendLeaf suspends every call with leafToken and leafPayload.
func suspendLeaf(_ context.Context, call *StepCall) (Result, error) {
	return call.Suspend(leafToken, []byte(leafPayload))
}

func TestSubworkflowSuspensionPropagates(t *testing.T) {
	t.Parallel()

	outer := mustRunner(t, outerSpec(subWorkflow(subURI, nil), nil), testRegistry(suspendLeaf), nil)
	result := runNested(t, outer, object(subIn, valueOne))

	if result.Status != StatusSuspended || len(result.Suspensions) != 1 {
		t.Fatalf("status = %q with %d suspensions, want one suspension", result.Status, len(result.Suspensions))
	}

	// The nested leaf is listed itself, under the outer step's invocation, with its own token and payload.
	waiting := result.Suspensions[0]
	assertDeepEqual(t, "suspension", waiting, Suspension{
		StepID: subStep, Token: leafToken, Payload: []byte(leafPayload), Parent: StepPath{{StepID: stepNested}},
	})
}

// TestSubResultMapsEveryRunStatus pins the outcome a finished nested run gives its subworkflow step. A
// suspended nested run is never finished with, so suspended is no usable outcome either.
func TestSubResultMapsEveryRunStatus(t *testing.T) {
	t.Parallel()

	sentinel := errNestedSaidSo

	cases := []struct {
		err    error
		name   string
		status Status
		want   Status
	}{
		{name: "permanent", status: StatusPermanentFail, err: sentinel, want: StatusPermanentFail},
		{name: "temporary", status: StatusTemporaryFail, err: sentinel, want: StatusTemporaryFail},
		{name: "skipped", status: StatusSkipped, want: StatusPermanentFail},
		{name: "suspended", status: StatusSuspended, want: StatusPermanentFail},
		{name: "unknown", status: "wat", want: StatusPermanentFail},
		{name: "failed without an error", status: StatusPermanentFail, want: StatusPermanentFail},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			result, err := subResult(subCall(nil, nil), tc.status, nil, tc.err)

			if result.Status != tc.want {
				t.Fatalf("status = %q, want %q", result.Status, tc.want)
			}

			if err == nil {
				t.Fatal("a failed nested run must always say why")
			}

			if tc.err == nil {
				assertNames(t, err, string(tc.status))
				assertErrorIs(t, "subResult", err, ErrSubworkflowStatus)
			}
		})
	}
}

// overriding returns a function wrapping a context in WithSubworkflows(registry, cfg).
func overriding(registry *Registry, cfg *Config) func(context.Context) context.Context {
	return func(ctx context.Context) context.Context { return WithSubworkflows(ctx, registry, cfg) }
}

func TestNestedEnvComesFromTheDispatchingRunner(t *testing.T) {
	t.Parallel()

	first := subWorkflow(subURI, nil)
	parent := &Runner{registry: NewRegistry(), cfg: &Config{MaxParallel: 2}, ancestors: []cwlcore.StepContainer{first}}
	override, overrideCfg := NewRegistry(), &Config{MaxParallel: 7}

	cases := []struct {
		carry        func(context.Context) context.Context
		wantRegistry *Registry
		wantCfg      *Config
		name         string
	}{
		{
			name:         "no override",
			carry:        func(ctx context.Context) context.Context { return ctx },
			wantRegistry: parent.registry, wantCfg: parent.cfg,
		},
		{
			name: "nothing overridden", carry: overriding(nil, nil),
			wantRegistry: parent.registry, wantCfg: parent.cfg,
		},
		{
			name: "registry overridden", carry: overriding(override, nil),
			wantRegistry: override, wantCfg: parent.cfg,
		},
		{
			name: "config overridden", carry: overriding(nil, overrideCfg),
			wantRegistry: parent.registry, wantCfg: overrideCfg,
		},
		{
			name: "both overridden", carry: overriding(override, overrideCfg),
			wantRegistry: override, wantCfg: overrideCfg,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			env := nestedEnv(tc.carry(t.Context()), parent)

			if env.registry != tc.wantRegistry || env.cfg != tc.wantCfg {
				t.Fatalf("env = %+v, want registry %p and config %p", env, tc.wantRegistry, tc.wantCfg)
			}

			assertDeepEqual(t, "ancestors", env.ancestors, parent.ancestors)
		})
	}
}

func TestChildConfigDerivesTheNestedRunsDirectories(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.DiscardHandler)
	parent := &Config{
		Logger:              slog.Default(),
		AllowRequirements:   map[string]bool{"https://example.com/ext#Thing": true},
		OutDir:              "/runs/out",
		TmpDirPrefix:        "/runs/tmp",
		OnError:             OnErrorContinue,
		Resources:           ResourceBudget{Cores: 4},
		EvalTimeout:         time.Second,
		MaxParallel:         3,
		LenientRequirements: true,
	}

	env := subworkflowEnv{cfg: parent}
	call := &StepCall{OutDir: "/runs/out/sub", TmpDir: "/runs/tmp/sub", Logger: logger}

	child := env.childConfig(call)

	if child.OutDir != call.OutDir || child.TmpDirPrefix != call.TmpDir || child.Logger != logger {
		t.Fatalf("child = %+v, want the invocation's own directories and logger", child)
	}

	inherited := *child
	inherited.Logger, inherited.OutDir, inherited.TmpDirPrefix = parent.Logger, parent.OutDir, parent.TmpDirPrefix

	if !reflect.DeepEqual(inherited, *parent) {
		t.Fatalf("child = %+v, want every policy field inherited unchanged from %+v", inherited, parent)
	}

	// And with nothing configured, a nested run still gets the invocation's directories.
	bare := subworkflowEnv{}.childConfig(call)
	if bare.OutDir != call.OutDir || bare.TmpDirPrefix != call.TmpDir {
		t.Fatalf("bare child = %+v, want the invocation's own directories", bare)
	}
}

func TestChildConfigCarriesNoComputeChecksum(t *testing.T) {
	t.Parallel()

	fromParent := subworkflowEnv{cfg: &Config{NoComputeChecksum: true}}.childConfig(&StepCall{})
	if !fromParent.NoComputeChecksum {
		t.Error("a parent's NoComputeChecksum did not reach the nested run")
	}

	fromCall := subworkflowEnv{}.childConfig(&StepCall{NoComputeChecksum: true})
	if !fromCall.NoComputeChecksum {
		t.Error("a call's NoComputeChecksum did not reach the nested run")
	}
}

func TestNewChildRunnerExtendsTheAncestorChain(t *testing.T) {
	t.Parallel()

	first, second, third := subWorkflow(subURI, nil), subWorkflow(midURI, nil), subWorkflow(innerURI, nil)

	// Spare capacity in the parent's chain is where an append would alias two children's chains.
	chain := make([]cwlcore.StepContainer, 1, 4)
	chain[0] = first
	parent := &Runner{registry: NewRegistry(), cfg: &Config{}, ancestors: chain}

	childOf := func(sc *cwlcore.Workflow) (*Runner, error) {
		return newChildRunner(t.Context(), parent, subCall(sc, subworkflowScope(sc)))
	}

	left, err := childOf(second)
	if err != nil {
		t.Fatalf("newChildRunner: %v", err)
	}

	right, err := childOf(third)
	if err != nil {
		t.Fatalf("newChildRunner: %v", err)
	}

	assertDeepEqual(t, "parent chain", parent.ancestors, []cwlcore.StepContainer{first})
	assertDeepEqual(t, "left chain", left.ancestors, []cwlcore.StepContainer{first, second})
	assertDeepEqual(t, "right chain", right.ancestors, []cwlcore.StepContainer{first, third})

	if left.registry != parent.registry {
		t.Fatal("a nested run must dispatch through the registry of the runner that started it")
	}

	_, err = childOf(first)
	assertErrorIs(t, "a workflow already in the chain", err, ErrSubworkflowCycle)
}

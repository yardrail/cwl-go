package cwlexec

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// stepBeside is the step the two-step nested fixture runs beside subStep, independent of it.
const stepBeside = "beside"

// fixedNow is the clock the time-source fixtures pin JavaScript's Date to.
var fixedNow = time.Date(2001, time.March, 4, 5, 6, 7, 0, time.UTC)

// echoLeaf answers a = x.
func echoLeaf(_ *callLog, call *StepCall) (Result, error) {
	return Success(object(portA, call.Inputs[subIn]))
}

// extensionProcess is a run: process of a class only a registry that registers extensionClass can dispatch.
func extensionProcess(base string) *cwlcore.RawProcess {
	extension := &cwlcore.RawProcess{ClassIRI: string(extensionClass)}
	extension.ID = base + "/" + subStep + "/run"
	extension.Inputs = []cwlcore.OperationInputParameter{{}}
	extension.Inputs[0].IDField = extension.ID + "/" + subIn
	extension.Outputs = []cwlcore.OperationOutputParameter{{}}
	extension.Outputs[0].IDField = extension.ID + "/" + portA

	return extension
}

// extensionRegistry dispatches extensionClass to handler, logging every call.
func extensionRegistry(log *callLog, handler loopHandler) *Registry {
	registry := NewRegistry()
	registry.Register(extensionClass, HandlerFunc(func(_ context.Context, call *StepCall) (Result, error) {
		log.add(call)

		return handler(log, call)
	}))

	return registry
}

// valueFromWorkflow is subWorkflow(subURI, nil) with expression as its step input's valueFrom.
func valueFromWorkflow(expression string) *cwlcore.Workflow {
	sub := subWorkflow(subURI, nil)
	sub.Steps[0].In[0].ValueFrom = cwlcore.Expression(expression)

	return sub
}

// besideWorkflow is subWorkflow(subURI, nil) with a second step, beside, that reads the same input and
// nothing subStep produces. subStep comes first in plan order.
func besideWorkflow() *cwlcore.Workflow {
	sub := subWorkflow(subURI, nil)
	beside := sub.Steps[0]
	beside.ID = subURI + "/" + stepBeside
	beside.Run.Process = newOperation(beside.ID+"/run", []string{subIn}, []string{portA}, nil)
	beside.In = []cwlcore.WorkflowStepInput{{ID: beside.ID + "/" + subIn, Source: []string{subURI + "/" + subIn}}}
	beside.Out = []cwlcore.WorkflowStepOutput{{ID: beside.ID + "/" + portA}}
	sub.Steps = append(sub.Steps, beside)

	return sub
}

// failingBesideWorkflow is besideWorkflow with subStep's input valueFrom throwing. The step fails while the
// nested run starts it, before any handler is dispatched, so whether beside runs depends on OnError alone.
func failingBesideWorkflow() *cwlcore.Workflow {
	sub := besideWorkflow()
	sub.Steps[0].In[0].ValueFrom = "$(inputs.missing.field)"

	return sub
}

// busyFor300ms is an expression that spins for 300ms of wall-clock time, well within the default
// evaluation timeout and well beyond the one the eval-timeout row sets.
const busyFor300ms = "$((function() { var until = Date.now() + 300; while (Date.now() < until) {} return 'late'; })())"

// budgetLog records the budgets a Config.SelectResources was called with. Safe for concurrent use.
type budgetLog struct {
	seen []ResourceBudget
	mu   sync.Mutex
}

// record is a SelectResources that logs the budget and selects as the default does.
func (b *budgetLog) record(request ResourceRequest, budget ResourceBudget) (Resources, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.seen = append(b.seen, budget)

	return DefaultSelectResources(request, budget)
}

// budgets returns the recorded budgets.
func (b *budgetLog) budgets() []ResourceBudget {
	b.mu.Lock()
	defer b.mu.Unlock()

	return slices.Clone(b.seen)
}

// scatteredWorkflow is subWorkflow(subURI, nil) with its step scattered over x.
func scatteredWorkflow() *cwlcore.Workflow {
	sub := subWorkflow(subURI, nil)
	sub.Steps[0].Scatter = []string{sub.Steps[0].In[0].ID}

	return sub
}

// probingLeaf answers a = x after holding the call open long enough for probe to observe overlap.
func probingLeaf(probe *concurrencyProbe) func(context.Context, *StepCall) (Result, error) {
	return func(_ context.Context, call *StepCall) (Result, error) {
		probe.enter()
		defer probe.leave()

		time.Sleep(20 * time.Millisecond)

		return Success(object(portA, call.Inputs[subIn]))
	}
}

// requiringWorkflow is subWorkflow(subURI, nil) whose step declares an extension requirement.
func requiringWorkflow() *cwlcore.Workflow {
	sub := subWorkflow(subURI, nil)
	sub.Steps[0].Requirements = unknownRequirement()

	return sub
}

// inheritCase is one Config field a nested run must get from the runner that started it, with no
// WithSubworkflows on the context.
type inheritCase struct {
	sub      *cwlcore.Workflow
	cfg      *Config
	registry func(*callLog) *Registry // nil: logged(log, echoLeaf)
	check    func(t *testing.T, log *callLog, result RunResult, err error)
	inputs   map[string]any // nil: x = "one"
	name     string
}

// countingExecutor is a serial ExecuteFunc that counts the dispatch loops it drives.
func countingExecutor(loops *atomic.Int64) func(*DispatchLoop) error {
	serial := serialExecutor()

	return func(loop *DispatchLoop) error {
		loops.Add(1)

		return serial(loop)
	}
}

// inheritCases are the rows of TestNestedRunInheritsFromItsRunner. Each fails when its field stops being
// inherited. NoComputeChecksum has no row: it reaches a nested run through the subworkflow step's own call,
// which the dispatching runner sets from its Config, whether or not the Config itself is inherited (see
// TestChildConfigCarriesNoComputeChecksum). The ExecuteFunc and MaxParallel rows check that the top-level
// runner's values apply to the whole run: one dispatch loop drives every level.
func inheritCases() []inheritCase {
	executed := &atomic.Int64{}
	selected := &budgetLog{}
	probe := &concurrencyProbe{}

	return []inheritCase{
		{
			name: "registry", sub: subWorkflow(subURI, extensionProcess(subURI)),
			registry: func(log *callLog) *Registry { return extensionRegistry(log, echoLeaf) },
			check:    wantFinal(valueOne),
		},
		{
			name: "allowed requirement", sub: requiringWorkflow(),
			cfg:   &Config{AllowRequirements: map[string]bool{telepathyClass: true}},
			check: wantFinal(valueOne),
		},
		{
			name: "JS globals", sub: valueFromWorkflow("$(tag(self))"),
			cfg:   &Config{JSGlobals: map[string]any{"tag": func(value string) string { return value + "-tagged" }}},
			check: wantFinal(valueOne + "-tagged"),
		},
		{
			name: "JS time source", sub: valueFromWorkflow("$(new Date().toISOString())"),
			cfg:   &Config{JSTimeSource: func() time.Time { return fixedNow }},
			check: wantFinal("2001-03-04T05:06:07.000Z"),
		},
		{
			name: "on error continue", sub: failingBesideWorkflow(), cfg: &Config{OnError: OnErrorContinue},
			check: wantBesideCalls(1),
		},
		{
			// The control: the zero Config stops at the first failure, so this row passes with or without
			// inheritance and is here to show the continue row is decided by OnError alone.
			name: "on error stop", sub: failingBesideWorkflow(), cfg: &Config{},
			check: wantBesideCalls(0),
		},
		{
			name: "max parallel", sub: scatteredWorkflow(), cfg: &Config{MaxParallel: 1},
			registry: func(*callLog) *Registry { return testRegistry(probingLeaf(probe)) },
			inputs:   object(subIn, list(int64(1), int64(2), int64(3), int64(4))),
			check: func(t *testing.T, _ *callLog, _ RunResult, err error) {
				t.Helper()

				if err != nil {
					t.Fatalf("Run: %v", err)
				}

				assertInt(t, "peak concurrency of the nested scatter", probe.observed(), 1)
			},
		},
		{
			name: "lenient requirements", sub: requiringWorkflow(), cfg: &Config{LenientRequirements: true},
			check: wantFinal(valueOne),
		},
		{
			name: "eval timeout",
			sub:  valueFromWorkflow(busyFor300ms),
			cfg:  &Config{EvalTimeout: 20 * time.Millisecond},
			check: func(t *testing.T, _ *callLog, _ RunResult, err error) {
				t.Helper()

				assertErrorIs(t, "Run", err, cwlcore.ErrExpressionTimeout)
			},
		},
		{
			name: "resource selection and budget", sub: subWorkflow(subURI, nil),
			cfg: &Config{SelectResources: selected.record, Resources: ResourceBudget{Cores: 7}},
			check: func(t *testing.T, _ *callLog, result RunResult, err error) {
				t.Helper()

				wantFinal(valueOne)(t, nil, result, err)
				// One selection for the subworkflow step itself, one for the nested leaf.
				assertDeepEqual(t, "budgets selected against", selected.budgets(),
					[]ResourceBudget{{Cores: 7}, {Cores: 7}})
			},
		},
		{
			name: "execute func", sub: subWorkflow(midURI, subWorkflow(innerURI, nil)),
			cfg: &Config{ExecuteFunc: countingExecutor(executed)},
			check: func(t *testing.T, log *callLog, result RunResult, err error) {
				t.Helper()

				wantFinal(valueOne)(t, log, result, err)
				assertInt(t, "ExecuteFunc calls, one for the whole run", int(executed.Load()), 1)
			},
		},
	}
}

// wantFinal checks the run succeeded with value as its final output.
func wantFinal(value any) func(*testing.T, *callLog, RunResult, error) {
	return func(t *testing.T, _ *callLog, result RunResult, err error) {
		t.Helper()

		if err != nil {
			t.Fatalf("Run: %v", err)
		}

		assertDeepEqual(t, "final", result.Outputs[portFinal], value)
	}
}

// wantBesideCalls checks the leaf step failed the run and the step beside it ran calls times.
func wantBesideCalls(calls int) func(*testing.T, *callLog, RunResult, error) {
	return func(t *testing.T, log *callLog, _ RunResult, err error) {
		t.Helper()

		if err == nil || !strings.Contains(err.Error(), subStep) {
			t.Fatalf("Run error = %v, want the failure of step %q", err, subStep)
		}

		assertInt(t, "calls to the independent step", len(log.of(stepBeside)), calls)
	}
}

func TestNestedRunInheritsFromItsRunner(t *testing.T) {
	t.Parallel()

	for _, tc := range inheritCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			log := &callLog{}

			registry := logged(log, echoLeaf)
			if tc.registry != nil {
				registry = tc.registry(log)
			}

			inputs := tc.inputs
			if inputs == nil {
				inputs = object(subIn, valueOne)
			}

			result, err := mustRunner(t, outerSpec(tc.sub, nil), registry, tc.cfg).Run(t.Context(), inputs)
			tc.check(t, log, result, err)
		})
	}
}

func TestNestedRunWithoutItsRunnersAllowanceFails(t *testing.T) {
	t.Parallel()

	registry := testRegistry(constOutputs(object(portA, valueOne)))

	runner, err := NewRunner(t.Context(), buildWorkflow(outerSpec(requiringWorkflow(), nil)), registry, nil)
	if err == nil {
		_, err = runner.Run(t.Context(), object(subIn, valueOne))
	}

	if err == nil || !strings.Contains(err.Error(), telepathyClass) {
		t.Fatalf("error = %v, want the unallowed requirement named", err)
	}
}

// TestWithSubworkflowsOverridesOnlyWhatItCarries pins WithSubworkflows as a per-field override: a registry
// it carries replaces the runner's, a nil one leaves it, and the same for the config. Layered calls compose
// field by field, the innermost non-nil value winning.
func TestWithSubworkflowsOverridesOnlyWhatItCarries(t *testing.T) {
	t.Parallel()

	const fromRunner, fromOverride = "runner", "override"

	answer := func(who string) *Registry {
		return testRegistry(func(_ context.Context, call *StepCall) (Result, error) {
			return Success(object(portA, who+":"+fmt.Sprint(call.Inputs[subIn])))
		})
	}
	override := answer(fromOverride)

	cases := []struct {
		carry     func(context.Context) context.Context
		name      string
		wantFinal string
	}{
		{
			name:      "no override",
			carry:     func(ctx context.Context) context.Context { return ctx },
			wantFinal: fromRunner + ":" + fixedNow.Format("2006"),
		},
		{
			name:      "registry only",
			carry:     func(ctx context.Context) context.Context { return WithSubworkflows(ctx, override, nil) },
			wantFinal: fromOverride + ":" + fixedNow.Format("2006"),
		},
		{
			name: "config only",
			carry: func(ctx context.Context) context.Context {
				return WithSubworkflows(ctx, nil, &Config{JSTimeSource: time.Now})
			},
			wantFinal: fromRunner + ":" + time.Now().UTC().Format("2006"),
		},
		{
			name: "config over registry",
			carry: func(ctx context.Context) context.Context {
				return WithSubworkflows(WithSubworkflows(ctx, override, nil), nil, &Config{JSTimeSource: time.Now})
			},
			wantFinal: fromOverride + ":" + time.Now().UTC().Format("2006"),
		},
		{
			name: "registry over config",
			carry: func(ctx context.Context) context.Context {
				return WithSubworkflows(WithSubworkflows(ctx, nil, &Config{JSTimeSource: time.Now}), override, nil)
			},
			wantFinal: fromOverride + ":" + time.Now().UTC().Format("2006"),
		},
		{
			name: "inner registry wins",
			carry: func(ctx context.Context) context.Context {
				return WithSubworkflows(WithSubworkflows(ctx, answer("outer"), nil), override, nil)
			},
			wantFinal: fromOverride + ":" + fixedNow.Format("2006"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg := &Config{JSTimeSource: func() time.Time { return fixedNow }}
			sub := valueFromWorkflow("$(String(new Date().getUTCFullYear()))")
			runner := mustRunner(t, outerSpec(sub, nil), answer(fromRunner), cfg)

			result, err := runner.Run(tc.carry(t.Context()), object(subIn, valueOne))
			if err != nil {
				t.Fatalf("Run: %v", err)
			}

			assertDeepEqual(t, "final", result.Outputs[portFinal], tc.wantFinal)
		})
	}
}

// TestSubworkflowCycleIsStillFatal pins cycle detection now that the ancestor chain lives on the runner: it
// holds with no context value, and when a host runs every invocation under a context of its own.
func TestSubworkflowCycleIsStillFatal(t *testing.T) {
	t.Parallel()

	direct := subWorkflow(subURI, nil)
	direct.Steps[0].Run.Process = direct

	first := subWorkflow(subURI, nil)
	second := subWorkflow(midURI, first)
	first.Steps[0].Run.Process = second

	cases := []struct {
		workflow *cwlcore.Workflow
		cfg      *Config
		name     string
	}{
		{name: "direct", workflow: direct},
		{name: "mutual", workflow: first},
		{name: "direct, fresh context per invocation", workflow: direct, cfg: &Config{ExecuteFunc: serialExecutor()}},
		{name: "mutual, fresh context per invocation", workflow: first, cfg: &Config{ExecuteFunc: serialExecutor()}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			registry := testRegistry(constOutputs(object(portA, valueOne)))

			_, err := mustRunner(
				t,
				outerSpec(tc.workflow, nil),
				registry,
				tc.cfg,
			).Run(t.Context(), object(subIn, valueOne))
			if !errors.Is(err, ErrSubworkflowCycle) {
				t.Fatalf("error = %v, want ErrSubworkflowCycle", err)
			}
		})
	}
}

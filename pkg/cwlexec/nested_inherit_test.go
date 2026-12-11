package cwlexec

import (
	"context"
	"errors"
	"fmt"
	"strings"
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

// failingLeaf fails subStep and answers every other step with a = x.
func failingLeaf(log *callLog, call *StepCall) (Result, error) {
	if call.StepID == subStep {
		return PermanentFail(errLeafRefused)
	}

	return echoLeaf(log, call)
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

// inheritCases are the rows of TestNestedRunInheritsFromItsRunner.
func inheritCases() []inheritCase {
	executed := &atomic.Int64{}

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
			name: "on error continue", sub: besideWorkflow(),
			registry: func(log *callLog) *Registry { return logged(log, failingLeaf) },
			cfg:      &Config{OnError: OnErrorContinue, MaxParallel: 1},
			check:    wantBesideCalls(1),
		},
		{
			name: "on error stop", sub: besideWorkflow(),
			registry: func(log *callLog) *Registry { return logged(log, failingLeaf) },
			cfg:      &Config{MaxParallel: 1},
			check:    wantBesideCalls(0),
		},
		{
			name: "no checksum", sub: subWorkflow(subURI, nil), cfg: &Config{NoComputeChecksum: true},
			check: func(t *testing.T, log *callLog, _ RunResult, err error) {
				t.Helper()

				if err != nil || !log.of(subStep)[0].NoComputeChecksum {
					t.Fatalf("Run: %v; the nested call did not get NoComputeChecksum", err)
				}
			},
		},
		{
			name: "execute func", sub: subWorkflow(midURI, subWorkflow(innerURI, nil)),
			cfg: &Config{ExecuteFunc: countingExecutor(executed)},
			check: func(t *testing.T, log *callLog, result RunResult, err error) {
				t.Helper()

				wantFinal(valueOne)(t, log, result, err)
				assertInt(t, "dispatch loops, one per run", int(executed.Load()), 3)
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

// wantBesideCalls checks the leaf failed the run and the step beside it ran calls times.
func wantBesideCalls(calls int) func(*testing.T, *callLog, RunResult, error) {
	return func(t *testing.T, log *callLog, _ RunResult, err error) {
		t.Helper()

		assertErrorIs(t, "Run", err, errLeafRefused)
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

			result, err := mustRunner(
				t,
				outerSpec(tc.sub, nil),
				registry,
				tc.cfg,
			).Run(t.Context(), object(subIn, valueOne))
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

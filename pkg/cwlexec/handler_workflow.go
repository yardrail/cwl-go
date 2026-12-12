package cwlexec

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// ErrSubworkflowStatus reports a nested run with an unexplainable outcome.
var ErrSubworkflowStatus = errors.New("subworkflow ended with no usable outcome")

// ErrSubworkflowCycle reports a workflow that invokes itself, directly or transitively.
var ErrSubworkflowCycle = errors.New("a workflow invokes itself as a subworkflow")

// subworkflowKey is the context key for the [WithSubworkflows] override.
type subworkflowKey struct{}

// subworkflowEnv is what a nested run is built from: the registry its steps dispatch through, the config
// [subworkflowEnv.childConfig] derives its own from, and the workflows enclosing it, for cycle detection.
type subworkflowEnv struct {
	registry *Registry
	cfg      *Config

	// ancestors are the workflows enclosing the nested run, outermost first.
	ancestors []cwlcore.StepContainer
}

// WithSubworkflows overrides what nested Workflow runs inherit. A nested run normally takes its registry
// and config from the runner whose step started it, at every depth. A non-nil registry or cfg carried by
// the context replaces that one, and a nil one leaves it inherited. Calls layered on one context compose
// field by field: the innermost non-nil registry and the innermost non-nil cfg apply.
//
// It is read from the context given to [Runner.Run] or [Runner.Resume]. It is not needed for nested runs to
// see the runner's registry and config; use it to give them different ones. ExecuteFunc, MaxParallel and
// OnError of a nested run's config have no effect: one dispatch loop drives the whole run, under the
// top-level runner's policy.
func WithSubworkflows(ctx context.Context, registry *Registry, cfg *Config) context.Context {
	// Layered calls compose per field: a nil one keeps what an outer call on ctx set.
	if outer, carried := ctx.Value(subworkflowKey{}).(subworkflowEnv); carried {
		registry = cmp.Or(registry, outer.registry)
		cfg = cmp.Or(cfg, outer.cfg)
	}

	return context.WithValue(ctx, subworkflowKey{}, subworkflowEnv{registry: registry, cfg: cfg, ancestors: nil})
}

// nestedEnv is where a nested run started by parent comes from: parent's registry, config and ancestor
// chain, with the registry and config each replaced by a [WithSubworkflows] override when ctx carries one.
func nestedEnv(ctx context.Context, parent *Runner) subworkflowEnv {
	env := subworkflowEnv{registry: parent.registry, cfg: parent.cfg, ancestors: parent.ancestors}

	if override, carried := ctx.Value(subworkflowKey{}).(subworkflowEnv); carried {
		env.registry = cmp.Or(override.registry, env.registry)
		env.cfg = cmp.Or(override.cfg, env.cfg)
	}

	return env
}

// newChildRunner builds the runner for the nested run of call, a subworkflow step's call built by parent's
// dispatch loop: requirements inherited from the call's scope, registry and config from [nestedEnv], the
// ancestor chain extended by the workflow, and the call's path as the parent of every call it dispatches.
// ctx is the Run or Resume context.
func newChildRunner(ctx context.Context, parent *Runner, call *StepCall) (*Runner, error) {
	sc, ok := call.Process.(cwlcore.StepContainer)
	if !ok {
		return nil, fmt.Errorf("%w: %s is not a Workflow", ErrWrongProcessClass, describe(call))
	}

	env := nestedEnv(ctx, parent)
	if slices.Contains(env.ancestors, sc) {
		return nil, fmt.Errorf("%w: %s", ErrSubworkflowCycle, describe(call))
	}

	cfg := env.childConfig(call)
	cfg.OnError = parent.cfg.OnError

	child, err := NewRunner(ctx, inheritRequirements(sc, call.Requirements), env.registry, cfg)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", describe(call), err)
	}

	child.ancestors = append(slices.Clip(env.ancestors), sc)
	child.path = call.Path()

	call.Log().Debug("running subworkflow", "step", call.StepID, "workflow", sc.Base().ID, "dir", child.cfg.OutDir)

	return child, nil
}

// childConfig derives config for a nested run, overriding OutDir, TmpDirPrefix, Logger, and Containers
// from the call. NoComputeChecksum holds if either the parent or the call sets it.
func (e subworkflowEnv) childConfig(call *StepCall) *Config {
	cfg := Config{
		Logger:            nil,
		SelectResources:   nil,
		AllowRequirements: nil,
		OutDir:            "",
		TmpDirPrefix:      "",
		OnError:           "",
		ContainerExecutor: nil,
		OutputResolver:    nil,
		Containers: ContainerPolicy{
			Disabled: false, NoMatchUser: false, NoReadOnly: false,
			Keep: false, NoBindMount: false,
		},
		Resources:           ResourceBudget{Cores: 0, RAMMiB: 0, TmpDirMiB: 0, OutDirMiB: 0},
		EvalTimeout:         0,
		MaxParallel:         0,
		LenientRequirements: false,
		NoComputeChecksum:   false,
		JSGlobals:           nil,
		JSTimeSource:        nil,
		ExecuteFunc:         nil,
		MaxLoopIterations:   0,
	}
	if e.cfg != nil {
		cfg = *e.cfg
	}

	cfg.Logger = call.Logger
	cfg.ContainerExecutor = call.ContainerExecutor
	cfg.OutputResolver = call.OutputResolver
	cfg.Containers = call.Containers
	cfg.OutDir = call.OutDir
	cfg.TmpDirPrefix = call.TmpDir
	cfg.NoComputeChecksum = cfg.NoComputeChecksum || call.NoComputeChecksum

	return &cfg
}

// inheritRequirements copies the workflow with the effective requirements/hints from scope.
func inheritRequirements(sc cwlcore.StepContainer, scope *cwlcore.RequirementScope) cwlcore.StepContainer {
	if scope == nil {
		return sc
	}

	reqs := scope.EffectiveRequirements()
	hints := scope.EffectiveHints()

	switch w := sc.(type) {
	case *cwlcore.Workflow:
		view := *w
		view.Requirements = reqs
		view.Hints = hints

		return &view
	case *cwlcore.ExtensionWorkflow:
		view := *w
		view.Requirements = reqs
		view.Hints = hints

		return &view
	default:
		return sc
	}
}

// subResult maps a finished nested run's outcome onto the result of the subworkflow-step invocation it ran
// for. A suspended nested run is not finished with: its state stays on the invocation's record.
func subResult(call *StepCall, status Status, outputs map[string]any, err error) (Result, error) {
	switch status {
	case StatusSuccess:
		return Success(outputs)
	case StatusTemporaryFail:
		return TemporaryFail(nestedError(call, status, err))
	default:
		return PermanentFail(nestedError(call, status, err))
	}
}

// nestedError wraps a nested failure, falling back to naming the status if err is nil.
func nestedError(call *StepCall, status Status, err error) error {
	if err != nil {
		return fmt.Errorf("%s: %w", describe(call), err)
	}

	return fmt.Errorf("%w: %s reported %q", ErrSubworkflowStatus, describe(call), status)
}

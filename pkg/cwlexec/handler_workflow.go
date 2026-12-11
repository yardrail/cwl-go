package cwlexec

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// SubworkflowTag is the [Suspension.Token] for suspensions propagated from nested runs.
const SubworkflowTag = "cwlexec:subworkflow"

// ErrSubworkflowStatus reports a nested run with an unexplainable outcome.
var ErrSubworkflowStatus = errors.New("subworkflow ended with no usable outcome")

// ErrSubworkflowPayload reports a [SubworkflowTag] payload that carries no nested run state.
var ErrSubworkflowPayload = errors.New("subworkflow suspension payload records no run state")

// ErrSubworkflowCycle reports a workflow that invokes itself, directly or transitively.
var ErrSubworkflowCycle = errors.New("a workflow invokes itself as a subworkflow")

var _ StepHandler = workflowHandler{}

// subworkflowKey is the context key for the [WithSubworkflows] override.
type subworkflowKey struct{}

// ancestorsKey is the context key for the ancestor chain of the nested run a context was handed to.
type ancestorsKey struct{}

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
// It is read from the context a step handler is executed with, so under [Config.ExecuteFunc] it applies
// only if the host passes it on to [StepInvocation.Run]. It is not needed for nested runs to see the
// runner's registry and config; use it to give them different ones.
func WithSubworkflows(ctx context.Context, registry *Registry, cfg *Config) context.Context {
	// Layered calls compose per field: a nil one keeps what an outer call on ctx set.
	if outer, carried := ctx.Value(subworkflowKey{}).(subworkflowEnv); carried {
		registry = cmp.Or(registry, outer.registry)
		cfg = cmp.Or(cfg, outer.cfg)
	}

	return context.WithValue(ctx, subworkflowKey{}, subworkflowEnv{registry: registry, cfg: cfg, ancestors: nil})
}

// nestedEnv is where the nested run of call comes from: the runner that dispatched call, with its registry
// and config each replaced by a [WithSubworkflows] override when ctx carries one. A call the scheduler did
// not build has no runner behind it and falls back to the override, then to the built-in registry and the
// zero [Config]. The ancestor chain is the runner's merged with the one ctx carries, so a cycle is caught
// whichever of the two a wrapper around this handler dropped.
func nestedEnv(ctx context.Context, call *StepCall) subworkflowEnv {
	env := subworkflowEnv{registry: nil, cfg: nil, ancestors: nil}

	if call.nest != nil && call.nest.parent != nil {
		parent := call.nest.parent
		env = subworkflowEnv{registry: parent.registry, cfg: parent.cfg, ancestors: parent.ancestors}
	}

	if override, carried := ctx.Value(subworkflowKey{}).(subworkflowEnv); carried {
		env.registry = cmp.Or(override.registry, env.registry)
		env.cfg = cmp.Or(override.cfg, env.cfg)
	}

	env.ancestors = mergeAncestors(env.ancestors, ancestorsFrom(ctx))

	if env.registry == nil {
		env.registry = NewRegistry()
	}

	return env
}

// nestedPath is the address the nested run of call is nested under: the engine's record of the invocation
// when the scheduler built call, so that a wrapper which changes the call's exported fields cannot move it,
// and the call's own fields for a call the scheduler did not build.
func nestedPath(call *StepCall) StepPath {
	if call.nest != nil && call.nest.parent != nil {
		return call.nest.path()
	}

	return call.Path()
}

// ancestorsFrom returns the ancestor chain ctx carries; nil when it carries none.
func ancestorsFrom(ctx context.Context) []cwlcore.StepContainer {
	carried, found := ctx.Value(ancestorsKey{}).([]cwlcore.StepContainer)
	if !found {
		return nil
	}

	return carried
}

// mergeAncestors returns chain followed by every workflow of carried not already in it. Neither input is
// modified, and the result shares no spare capacity with chain.
func mergeAncestors(chain, carried []cwlcore.StepContainer) []cwlcore.StepContainer {
	merged := slices.Clip(chain)

	for _, ancestor := range carried {
		if !slices.Contains(merged, ancestor) {
			merged = append(merged, ancestor)
		}
	}

	return merged
}

// newChildRunner builds the runner for the nested run of call, which runs sc: requirements inherited from
// the call's scope, registry and config from [nestedEnv], the ancestor chain extended by sc, and
// [nestedPath] as the parent of every call the nested run dispatches.
func newChildRunner(ctx context.Context, call *StepCall, sc cwlcore.StepContainer) (*Runner, error) {
	env := nestedEnv(ctx, call)
	if slices.Contains(env.ancestors, sc) {
		return nil, fmt.Errorf("%w: %s", ErrSubworkflowCycle, describe(call))
	}

	child, err := NewRunner(ctx, inheritRequirements(sc, call.Requirements), env.registry, env.childConfig(call))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", describe(call), err)
	}

	child.ancestors = append(slices.Clip(env.ancestors), sc)
	child.path = nestedPath(call)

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

// workflowHandler is the built-in Workflow handler.
type workflowHandler struct{}

// Execute runs a subworkflow as a nested run.
func (workflowHandler) Execute(ctx context.Context, call *StepCall) (Result, error) {
	return Outcome(runSubworkflow(ctx, call))
}

// runSubworkflow validates and executes a nested workflow.
func runSubworkflow(ctx context.Context, call *StepCall) (Result, error) {
	sc, ok := call.Process.(cwlcore.StepContainer)
	if !ok {
		return PermanentFail(fmt.Errorf("%w: %s is not a Workflow", ErrWrongProcessClass, describe(call)))
	}

	if !subworkflowsEnabled(call.Requirements) {
		return PermanentFail(fmt.Errorf("%w: %s runs a Workflow but %s is not in scope",
			ErrRequirementNotInScope, describe(call), cwlcore.ClassSubworkflowFeatureRequirement))
	}

	child, err := newChildRunner(ctx, call, sc)
	if err != nil {
		return PermanentFail(err)
	}

	call.Log().Debug("running subworkflow", "step", call.StepID, "workflow", sc.Base().ID, "dir", child.cfg.OutDir)

	// The chain also travels in the context, so that a wrapper which hands this handler a call it rebuilt
	// (losing the link to the dispatching runner) still has the nested runs' cycles detected.
	run, err := child.Run(context.WithValue(ctx, ancestorsKey{}, child.ancestors), call.Inputs)

	return subResult(call, run, err)
}

// subworkflowsEnabled checks for SubworkflowFeatureRequirement in scope.
func subworkflowsEnabled(scope *cwlcore.RequirementScope) bool {
	if scope == nil {
		return false
	}

	return inScope(scope, cwlcore.ClassSubworkflowFeatureRequirement)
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

// subResult maps a nested run's outcome onto the step's Result.
func subResult(call *StepCall, run RunResult, err error) (Result, error) {
	switch run.Status {
	case StatusSuccess:
		return Success(run.Outputs)
	case StatusSuspended:
		return suspendNested(call, run)
	case StatusTemporaryFail:
		return TemporaryFail(nestedError(call, run.Status, err))
	default:
		return PermanentFail(nestedError(call, run.Status, err))
	}
}

// nestedError wraps a nested failure, falling back to naming the status if err is nil.
func nestedError(call *StepCall, status Status, err error) error {
	if err != nil {
		return fmt.Errorf("%s: %w", describe(call), err)
	}

	return fmt.Errorf("%w: %s reported %q", ErrSubworkflowStatus, describe(call), status)
}

// suspendNested packs nested suspensions into the step's payload and suspends the outer step.
func suspendNested(call *StepCall, run RunResult) (Result, error) {
	payload, err := json.Marshal(subworkflowPayload{
		State:       &run.State,
		Suspensions: wireSuspensions(run.Suspensions),
	})
	if err != nil {
		return PermanentFail(fmt.Errorf("%s: recording a nested suspension: %w", describe(call), err))
	}

	return call.Suspend(SubworkflowTag, payload)
}

// subworkflowPayload is the wire shape of a nested suspension's payload.
type subworkflowPayload struct {
	State       *RunState        `json:"state"`
	Suspensions []suspensionJSON `json:"suspensions,omitempty"`
}

// wireSuspensions converts suspensions to their JSON-serializable form.
func wireSuspensions(suspensions []Suspension) []suspensionJSON {
	wire := make([]suspensionJSON, 0, len(suspensions))

	for index := range suspensions {
		waiting := &suspensions[index]
		wire = append(wire, suspensionJSON{
			StepID:       waiting.StepID,
			Token:        waiting.Token,
			Payload:      waiting.Payload,
			ScatterIndex: waiting.ScatterIndex,
			Iteration:    waiting.Iteration,
		})
	}

	return wire
}

// SubworkflowSuspension is a decoded nested-run suspension payload.
// The caller drives resume; the engine does not re-enter the nested run automatically.
type SubworkflowSuspension struct {
	State       RunState
	Suspensions []Suspension
}

// DecodeSubworkflowSuspension decodes a [SubworkflowTag] suspension payload.
func DecodeSubworkflowSuspension(payload []byte) (SubworkflowSuspension, error) {
	var wire subworkflowPayload

	err := json.Unmarshal(payload, &wire)
	if err == nil && wire.State == nil {
		err = ErrSubworkflowPayload
	}

	if err != nil {
		return SubworkflowSuspension{}, fmt.Errorf("cwlexec: decoding a subworkflow suspension: %w", err)
	}

	decoded := SubworkflowSuspension{
		State:       *wire.State,
		Suspensions: make([]Suspension, 0, len(wire.Suspensions)),
	}

	for index := range wire.Suspensions {
		decoded.Suspensions = append(decoded.Suspensions, wire.Suspensions[index].asSuspension())
	}

	return decoded, nil
}

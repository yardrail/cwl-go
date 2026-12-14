package cwlexec

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
	"github.com/yardrail/cwl-go/pkg/salad"
)

// Loop steps (the cwltool:Loop extension). A loop step cannot scatter, so it has exactly one job slot,
// re-armed once per iteration: when an iteration succeeds its outputs are folded into the step's
// [loopState], the next input object is built from the loop rules, and the condition decides whether
// the slot goes back to pending or receives the aggregate. The step still publishes its outputs once.
// The input object of the iteration in flight is persisted, so a resumed or interrupted run continues
// that iteration with the same inputs and evaluates no expression twice. When the step runs a workflow,
// the nested run of the iteration in flight records its state on the slot, and re-arming the slot drops it:
// each iteration is a nested run of its own.

// DefaultMaxLoopIterations is the iteration cap a zero [Config.MaxLoopIterations] stands for.
const DefaultMaxLoopIterations = 1000

// ErrLoopLimit reports a loop whose condition was still true after [Config.MaxLoopIterations] iterations.
var ErrLoopLimit = errors.New("loop reached the maximum number of iterations")

// plannedLoop is a step's loop rule, resolved once at plan time.
type plannedLoop struct {
	when   string
	method cwlcore.LoopOutputMethod
	rules  []loopRule
}

// loopRule sets one step input for the next iteration.
type loopRule struct {
	fallback  deferredValue // the entry's default, materialized like a step default
	name      string        // step input short name
	valueFrom string
	wiring    sink // Sources are the step's own out ports
}

// planStepLoop attaches a step's loop rule to the planned step. A loop with no entries can change nothing
// between iterations, so, as in cwltool, it runs as a step conditional on its loopWhen: once when the
// condition holds, publishing that run's outputs whatever its outputMethod, and skipped otherwise.
func planStepLoop(ctx context.Context, planned *plannedStep, loop *cwlcore.StepLoop) {
	switch {
	case loop == nil:
		return
	case len(loop.Inputs) == 0:
		planned.when = string(loop.When)
	default:
		planned.loop = planLoop(ctx, planned, loop)
	}
}

// planLoop resolves a step's loop rule. The entries' defaults are materialized against the workflow
// document, as step defaults are.
func planLoop(ctx context.Context, planned *plannedStep, loop *cwlcore.StepLoop) *plannedLoop {
	rules := make([]loopRule, 0, len(loop.Inputs))

	for index := range loop.Inputs {
		entry := &loop.Inputs[index]
		name := ShortName(entry.ID)

		rule := loopRule{
			fallback:  deferredValue{value: nil, err: nil},
			name:      name,
			valueFrom: string(entry.ValueFrom),
			wiring: sink{
				Name:      name,
				LinkMerge: entry.LinkMerge,
				PickValue: entry.PickValue,
				Sources:   entry.Source,
				Type:      cwlcore.TypeRef{},
				StepInput: true,
				Checksums: planned.pending.checksums,
				Files:     planned.pending.resolver,
			},
		}

		if entry.Default != nil && !salad.IsNull(entry.Default) {
			rule.fallback = planned.pending.materialize(ctx, entry.Default, planned.pending.stepBase, name)
		}

		rules = append(rules, rule)
	}

	return &plannedLoop{
		when:   string(loop.When),
		method: cmp.Or(loop.OutputMethod, cwlcore.LoopLastIteration),
		rules:  rules,
	}
}

// checkLoopFeatures rejects loop entries using features without the requirement they need in scope.
func checkLoopFeatures(planned *plannedStep, scope *cwlcore.RequirementScope) error {
	if planned.step == nil || planned.step.Loop == nil {
		return nil
	}

	for index := range planned.step.Loop.Inputs {
		entry := &planned.step.Loop.Inputs[index]

		if len(entry.Source) > 1 && !inScope(scope, cwlcore.ClassMultipleInputFeatureRequirement) {
			return featureError(planned.id, "several loopSource values on loop input "+ShortName(entry.ID),
				cwlcore.ClassMultipleInputFeatureRequirement)
		}

		if entry.ValueFrom != "" && !inScope(scope, cwlcore.ClassStepInputExpressionRequirement) {
			return featureError(planned.id, "valueFrom on loop input "+ShortName(entry.ID),
				cwlcore.ClassStepInputExpressionRequirement)
		}
	}

	return nil
}

// loopLimit is the effective iteration cap: zero means none.
func (c *Config) loopLimit() int {
	switch {
	case c.MaxLoopIterations == 0:
		return DefaultMaxLoopIterations
	case c.MaxLoopIterations < 0:
		return 0
	default:
		return c.MaxLoopIterations
	}
}

// beginLoop admits a loop step's first iteration, or completes the step as skipped. Step-level
// valueFrom applies here, once.
func (l *runLoop) beginLoop(step *plannedStep, recorded *stepState) error {
	jobs := l.jobs[step.id]
	if len(jobs) != 1 || len(recorded.Jobs) != 1 {
		return fmt.Errorf("%w: loop step %q has %d invocations, want one", ErrStateMismatch, step.id, len(jobs))
	}

	job := &jobs[0]

	resolved, err := applyValueFrom(step, job.inputs)
	if err != nil {
		return err
	}

	admitted, err := evalLoopWhen(step, resolved, 1)
	if err != nil {
		return err
	}

	if !admitted {
		recorded.Jobs[0].Status = StatusSkipped
		recorded.Jobs[0].Outputs = emptyLoopOutputs(step)

		return nil
	}

	job.inputs, job.iteration = resolved, 1
	recorded.Loop = &loopState{Inputs: resolved, Outputs: nil, Iteration: 1, Done: false}

	return nil
}

// settle advances a loop step whose iteration has an outcome, then completes the step if it can be.
func (l *runLoop) settle(step *plannedStep, recorded *stepState) {
	if awaitingFold(step, recorded) {
		err := l.advanceLoop(step, recorded)
		if err != nil {
			l.failStep(step, recorded, err)

			return
		}
	}

	l.finishIfComplete(step, recorded)
}

// failsFast fails a step under OnErrorStop as soon as one of its invocations failed, whatever the others
// are doing, and reports whether it did. It looks at every invocation of the step, so it is for a step
// restored from a snapshot; a completion uses [runLoop.failsFastOn].
func (l *runLoop) failsFast(step *plannedStep, recorded *stepState) bool {
	if l.runner.cfg.OnError == OnErrorContinue || recorded.Status != "" {
		return false
	}

	status, failure := l.jobsOutcome(step, recorded)
	if failure == nil {
		return false
	}

	l.failStepWith(step, recorded, status, failure)

	return true
}

// failsFastOn fails a step under OnErrorStop when its index-th invocation, just recorded, failed, and
// reports whether it did: only that invocation can newly fail the step. The step's worst failure is still
// taken once all its invocations are final.
func (l *runLoop) failsFastOn(step *plannedStep, recorded *stepState, index int) bool {
	status := recorded.Jobs[index].Status
	if l.runner.cfg.OnError == OnErrorContinue || recorded.Status != "" || !failed(status) {
		return false
	}

	l.failStepWith(step, recorded, status, l.jobError(step, recorded, index))

	return true
}

// awaitingFold reports a loop iteration that produced outputs the loop has not consumed yet.
func awaitingFold(step *plannedStep, recorded *stepState) bool {
	if step.loop == nil || recorded.Loop == nil || recorded.Loop.Done || len(recorded.Jobs) != 1 {
		return false
	}

	status := recorded.Jobs[0].Status

	// Skipped: the host resumed the iteration as skipped.
	return status == StatusSuccess || status == StatusSkipped
}

// advanceLoop folds the finished iteration into the loop, then re-arms the slot or finishes.
func (l *runLoop) advanceLoop(step *plannedStep, recorded *stepState) error {
	slot, state := &recorded.Jobs[0], recorded.Loop

	outputs := slot.Outputs
	if outputs == nil {
		outputs = SkippedOutputs(step.out)
	}

	next, err := nextLoopInputs(step, state.Inputs, outputs)
	if err != nil {
		return err
	}

	admitted, err := evalLoopWhen(step, next, state.Iteration+1)
	if err != nil {
		return err
	}

	state.Outputs = foldLoopOutputs(step, state.Outputs, outputs)

	if !admitted {
		slot.Status, slot.Outputs = StatusSuccess, publishedAggregate(state.Outputs)
		state.Inputs, state.Outputs, state.Done = nil, nil, true

		return nil
	}

	if limit := l.runner.cfg.loopLimit(); limit > 0 && state.Iteration >= limit {
		return fmt.Errorf("%w: step %q ran %d iterations and its loopWhen is still true",
			ErrLoopLimit, step.id, state.Iteration)
	}

	invocation, err := invocationInputs(step, next)
	if err != nil {
		return err
	}

	state.Iteration++
	state.Inputs = next
	*slot = jobState{Outputs: nil, Suspension: nil, Status: "", Error: "", Index: nil, Nested: nil}
	l.jobs[step.id] = []runJob{{
		inputs: invocation, index: nil, err: nil, iteration: state.Iteration, dispatched: false, mounted: nil,
	}}

	return nil
}

// restartLoop rebuilds a loop step's slot from the snapshot; its inputs are never re-derived.
func (l *runLoop) restartLoop(step *plannedStep, recorded *stepState) error {
	if recorded.Loop == nil || len(recorded.Jobs) != 1 {
		return fmt.Errorf("%w: step %q is a loop but the state records no iteration", ErrStateMismatch, step.id)
	}

	invocation, err := invocationInputs(step, recorded.Loop.Inputs)
	if err != nil {
		return err
	}

	l.jobs[step.id] = []runJob{{
		inputs: invocation, index: nil, err: nil, iteration: recorded.Loop.Iteration, dispatched: false, mounted: nil,
	}}

	return nil
}

// evalLoopWhen evaluates a loop step's condition over the input object of the iteration it would admit.
func evalLoopWhen(step *plannedStep, inputs map[string]any, iteration int) (bool, error) {
	admitted, err := EvalWhen(step.loop.when, inputs, step.eval)
	if err != nil {
		return false, fmt.Errorf("step %q loopWhen before iteration %d: %w", step.id, iteration, err)
	}

	return admitted, nil
}

// nextLoopInputs builds the input object for the iteration after the one that ran with previous and
// produced outputs. Inputs without a loop rule carry over; every rule sees previous, not its siblings'
// new values. The run process's defaults are not applied here; see [invocationInputs].
func nextLoopInputs(step *plannedStep, previous, outputs map[string]any) (map[string]any, error) {
	next := maps.Clone(previous)
	if next == nil {
		next = make(map[string]any, len(step.loop.rules))
	}

	lookup := func(id string) (any, bool) {
		return outputs[ShortName(id)], true
	}

	for index := range step.loop.rules {
		rule := &step.loop.rules[index]

		value, err := rule.sourced(step, lookup)
		if err != nil {
			return nil, err
		}

		if rule.valueFrom != "" {
			value, err = rule.evaluated(step, previous, value)
			if err != nil {
				return nil, err
			}
		}

		next[rule.name] = value
	}

	NormalizeValuePaths(next)

	return next, nil
}

// invocationInputs is the input object handed to an iteration's invocation: the loop's object with the
// run process's defaults filled in for null or missing inputs. The loop's own object keeps the nulls, so
// loopWhen and loop valueFrom see them, as in cwltool.
func invocationInputs(step *plannedStep, inputs map[string]any) (map[string]any, error) {
	filled := maps.Clone(inputs)
	if filled == nil {
		filled = make(map[string]any, len(step.pending.runDefaults))
	}

	err := step.pending.fillProcessDefaults(filled)
	if err != nil {
		return nil, fmt.Errorf("step %q: %w", step.id, err)
	}

	return filled, nil
}

// sourced resolves a rule's loopSource: merge, pick, default, then the input's load reads.
func (r *loopRule) sourced(step *plannedStep, lookup sourceLookup) (any, error) {
	var value any

	if r.wiring.wired() {
		resolved, err := r.wiring.value(lookup)
		if err != nil {
			return nil, fmt.Errorf("step %q loop input %q: %w", step.id, r.name, err)
		}

		value = resolved
	}

	if value == nil {
		fallback, err := r.fallback.get()
		if err != nil {
			return nil, fmt.Errorf("step %q loop input %q: %w", step.id, r.name, err)
		}

		value = fallback
	}

	loaded, err := step.pending.load(r.name, value)
	if err != nil {
		return nil, fmt.Errorf("step %q loop input %q: %w", step.id, r.name, err)
	}

	return loaded, nil
}

// evaluated applies a rule's valueFrom with inputs the previous iteration's object and self the sourced value.
func (r *loopRule) evaluated(step *plannedStep, previous map[string]any, self any) (any, error) {
	value, err := step.eval.Eval(
		r.valueFrom,
		&cwlcore.EvalContext{
			Inputs: previous,
			Self:   self,
			Runtime: cwlcore.RuntimeContext{
				Cores:      nil,
				RAM:        nil,
				OutdirSize: nil,
				TmpdirSize: nil,
				ExitCode:   nil,
				Outdir:     "",
				Tmpdir:     "",
			},
		},
	)
	if err != nil {
		return nil, fmt.Errorf("%w: step %q loop input %q: %w", ErrValueFrom, step.id, r.name, err)
	}

	return value, nil
}

// foldLoopOutputs adds one iteration's outputs to the running aggregate.
func foldLoopOutputs(step *plannedStep, aggregate, outputs map[string]any) map[string]any {
	if step.loop.method == cwlcore.LoopAllIterations {
		return appendIteration(step.out, aggregate, outputs)
	}

	return outputs
}

// appendIteration appends each port's value to that port's history, in place, so an iteration costs
// amortized O(1) per port. The live histories belong to this run alone: every snapshot and every resume
// copies them ([loopState.clone]), and they are clipped when they are published ([publishedAggregate]).
func appendIteration(ports []string, aggregate, outputs map[string]any) map[string]any {
	folded := make(map[string]any, len(ports))

	for _, port := range ports {
		history, ok := aggregate[port].([]any)
		if !ok {
			history = make([]any, 0, 1)
		}

		folded[port] = append(history, outputs[port])
	}

	return folded
}

// publishedAggregate returns a finished loop's aggregate as the step publishes it: each history clipped
// to its length, so nothing that reads the step's outputs can append into the loop's spare capacity.
func publishedAggregate(aggregate map[string]any) map[string]any {
	for port, value := range aggregate {
		if history, ok := value.([]any); ok {
			aggregate[port] = slices.Clip(history)
		}
	}

	return aggregate
}

// emptyLoopOutputs is what a loop that never ran publishes: null per port, or [] per port.
func emptyLoopOutputs(step *plannedStep) map[string]any {
	if step.loop.method != cwlcore.LoopAllIterations {
		return SkippedOutputs(step.out)
	}

	outputs := make(map[string]any, len(step.out))
	for _, port := range step.out {
		outputs[port] = make([]any, 0)
	}

	return outputs
}

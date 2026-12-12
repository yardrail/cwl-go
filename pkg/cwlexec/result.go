package cwlexec

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
)

var (
	// ErrNoSuspension reports a [ResumedStep] that addresses no suspended invocation: at the end of its path,
	// or, for a segment of its Parent, no subworkflow-step invocation whose nested run has no outcome yet.
	ErrNoSuspension = errors.New("no suspended invocation matches this resumed step")
	// ErrResumedStatus reports a [ResumedStep] with an invalid status.
	ErrResumedStatus = errors.New("resumed step has no usable status")
	// ErrStateMismatch reports a snapshot inconsistent with the current workflow.
	ErrStateMismatch = errors.New("run state does not match the workflow it is being resumed against")
	// ErrRunStopped reports a [Runner.Resume] under OnErrorStop of a state that records a failure, at any
	// depth: such a run has failed and cannot be continued. The state is returned as it was given, and the
	// suspensions still open in it are listed in RunResult.Cancelled.
	ErrRunStopped = errors.New("the run failed under OnErrorStop and cannot be resumed")
	// ErrStepFailed wraps a persisted failure message from a prior run segment.
	ErrStepFailed = errors.New("step failed")
)

// result returns the run's outcome with a snapshot of its state and the suspensions it lists: those it
// waits on when it is suspended, or, when it failed under OnErrorStop, those its failure cancelled. A broken
// internal invariant is recorded on the loop as its fault, never mixed into the run's error.
func (l *runLoop) result() (RunResult, error) {
	snapshot := l.state.clone()

	out := l.outcome()
	if out.fault != nil {
		l.fault = out.fault

		return RunResult{}, out.fault
	}

	var (
		listed []Suspension
		fault  error
	)

	if out.status == StatusSuspended || out.err != nil {
		listed, fault = l.suspensions()
		if fault != nil {
			l.fault = fault

			return RunResult{}, fault
		}
	}

	result := RunResult{Status: out.status, Outputs: out.outputs, Suspensions: nil, Cancelled: nil, State: snapshot}
	if out.status == StatusSuspended {
		result.Suspensions = listed
	} else if out.err != nil {
		result.Cancelled = listed
	}

	return result, out.err
}

// runVerdict is a run's status, outputs and error: a step failure, a handler's error among them, whatever
// it wraps. fault is a broken internal invariant found while taking it, wrapping [ErrInternal], and nothing
// else; when it is set, the rest means nothing.
type runVerdict struct {
	outputs map[string]any
	err     error
	fault   error
	status  Status
}

// outcome returns the run's outcome, without a snapshot or a list of suspensions. Under OnErrorStop a
// failure outranks a suspension: the run fails as soon as one is known. Under OnErrorContinue a suspension
// outranks a failure: the run waits until every suspended invocation in it is answered.
func (l *runLoop) outcome() runVerdict {
	waiting, fault := l.waiting()
	if fault != nil {
		return runVerdict{outputs: nil, err: nil, fault: fault, status: StatusPermanentFail}
	}

	if waiting && l.runner.cfg.OnError == OnErrorContinue {
		return runVerdict{outputs: nil, err: nil, fault: nil, status: StatusSuspended}
	}

	failed := l.failureVerdict()
	if failed.err != nil {
		return failed
	}

	if waiting {
		return runVerdict{outputs: nil, err: nil, fault: nil, status: StatusSuspended}
	}

	return l.outputsVerdict()
}

// failureVerdict is the run's worst failure as a verdict; its err is nil when nothing failed.
func (l *runLoop) failureVerdict() runVerdict {
	status, failure := l.failure()

	return runVerdict{outputs: nil, err: failure, fault: nil, status: status}
}

// outputsVerdict is the run's success with its outputs, or the failure to resolve them.
func (l *runLoop) outputsVerdict() runVerdict {
	outputs, err := l.runOutputs()
	if err != nil {
		return runVerdict{outputs: nil, err: err, fault: nil, status: StatusPermanentFail}
	}

	return runVerdict{outputs: outputs, err: nil, fault: nil, status: StatusSuccess}
}

// failure returns the worst failure across all steps, in document order. Permanent outranks temporary.
func (l *runLoop) failure() (Status, error) {
	worst := StatusSuccess

	var failure error

	for _, step := range l.runner.plan.steps {
		recorded := l.state.step(step.id)

		status := recorded.Status
		if status != StatusPermanentFail && status != StatusTemporaryFail {
			continue
		}

		if failure == nil || (worst == StatusTemporaryFail && status == StatusPermanentFail) {
			worst, failure = status, l.stepError(step.id, recorded)
		}
	}

	return worst, failure
}

// stepError returns the live error if available, else wraps the persisted error text.
func (l *runLoop) stepError(id string, recorded *stepState) error {
	live, found := l.errs[id]
	if found {
		return live
	}

	return fmt.Errorf("%w: step %q: %s", ErrStepFailed, id, recorded.Error)
}

// waiting reports whether an invocation of the run, at any depth, is suspended. It reads the structure of
// the state: an invocation holding a nested state is looked into whatever its own status. A nested state
// with no loop over it is an error wrapping [ErrInternal].
func (l *runLoop) waiting() (bool, error) {
	for _, step := range l.runner.plan.steps {
		recorded := l.state.step(step.id)

		for index := range recorded.Jobs {
			waiting, err := l.jobWaiting(step, &recorded.Jobs[index], index)
			if waiting || err != nil {
				return waiting, err
			}
		}
	}

	return false, nil
}

// jobWaiting reports whether job, step's index-th invocation, is suspended or holds a nested run that has
// a suspended invocation.
func (l *runLoop) jobWaiting(step *plannedStep, job *jobState, index int) (bool, error) {
	if job.Nested == nil {
		return job.Status == StatusSuspended && job.Suspension != nil, nil
	}

	nested, err := l.nestedLoop(step, index)
	if err != nil {
		return false, err
	}

	return nested.waiting()
}

// suspensions lists the run's suspended invocations in document order, depth first: plan order, then job
// order, and where a job holds a nested state, whatever its own status, that run's own list in its place.
// Every one carries its full address, with Parent the path of the run it belongs to. A nested state with
// no loop over it is an error wrapping [ErrInternal].
func (l *runLoop) suspensions() ([]Suspension, error) {
	waiting := make([]Suspension, 0)

	for _, step := range l.runner.plan.steps {
		recorded := l.state.step(step.id)

		for index := range recorded.Jobs {
			listed, err := l.jobSuspensions(step, &recorded.Jobs[index], index)
			if err != nil {
				return nil, err
			}

			waiting = append(waiting, listed...)
		}
	}

	return waiting, nil
}

// jobSuspensions lists what job, step's index-th invocation, adds to suspensions.
func (l *runLoop) jobSuspensions(step *plannedStep, job *jobState, index int) ([]Suspension, error) {
	switch {
	case job.Nested != nil:
		nested, err := l.nestedLoop(step, index)
		if err != nil {
			return nil, err
		}

		return nested.suspensions()
	case job.Status == StatusSuspended && job.Suspension != nil:
		leaf := job.Suspension.asSuspension()
		leaf.Parent = l.runner.path.clone()

		return []Suspension{leaf}, nil
	default:
		return nil, nil
	}
}

// nestedLoop is the loop of the nested run of step's index-th invocation: the one mounted for it, or the
// one Resume restored for it and the dispatch loop has not mounted. One of the two exists for every
// invocation that holds a nested state; if neither does, an internal invariant is broken, which is an error
// wrapping [ErrInternal].
func (l *runLoop) nestedLoop(step *plannedStep, index int) (*runLoop, error) {
	jobs := l.jobs[step.id]
	if index < len(jobs) && jobs[index].mounted != nil {
		return jobs[index].mounted.loop, nil
	}

	nested, restored := l.restored[nestedKey{step: step.id, index: index}]
	if !restored {
		recorded := l.state.step(step.id)
		address := StepAddress{
			StepID:       step.id,
			ScatterIndex: recorded.Jobs[index].Index,
			Iteration:    recorded.Loop.iteration(),
		}

		return nil, fmt.Errorf("%w: %s", errNestedNotRestored, append(l.runner.path.clone(), address))
	}

	return nested.loop, nil
}

// runOutputs resolves the run's own output object from the outputs its steps produced.
func (l *runLoop) runOutputs() (map[string]any, error) {
	outputs := make(map[string]any, len(l.runner.plan.outputs))

	for index := range l.runner.plan.outputs {
		wiring := &l.runner.plan.outputs[index]
		if !wiring.wired() {
			outputs[wiring.Name] = nil

			continue
		}

		value, err := wiring.value(l.sourceValue)
		if err != nil {
			return nil, err
		}

		outputs[wiring.Name] = value
	}

	return outputs, nil
}

// injectOne applies one resumed outcome to the suspended invocation of this run it addresses, as though
// that invocation's handler had just returned it. Aimed at a subworkflow step with ReplaceNested, it
// replaces the outcome of the step's nested run and discards that run. Routing runs before any nested run
// is restored, and a routed answer leaves its holder pending, so no restored run is ever discarded here.
func (l *runLoop) injectOne(resumed *ResumedStep) error {
	step, index, err := l.suspended(resumed)
	if err != nil {
		return err
	}

	job := &l.state.step(step.id).Jobs[index]

	err = checkReplace(step, job, resumed)
	if err != nil {
		return err
	}

	switch resumed.Status {
	case StatusSuccess:
		checked, checkErr := checkDeclaredOutputs(step, resumed.Outputs)
		if checkErr != nil {
			return checkErr
		}

		job.Outputs = checked
	case StatusSkipped:
		job.Outputs = SkippedOutputs(step.out)
	case StatusPermanentFail, StatusTemporaryFail:
		job.Error = fmt.Sprintf("step %q was resumed with status %q", step.id, resumed.Status)
	default:
		return fmt.Errorf("%w: step %q reports %q", ErrResumedStatus, resumed.StepID, resumed.Status)
	}

	job.Status = resumed.Status
	job.Suspension = nil
	job.Nested = nil

	return nil
}

// checkReplace fails with [ErrNoSuspension] unless resumed sets ReplaceNested exactly when job, an
// invocation of step, holds a nested run.
func checkReplace(step *plannedStep, job *jobState, resumed *ResumedStep) error {
	switch {
	case job.Nested != nil && !resumed.ReplaceNested:
		return fmt.Errorf("%w: step %q runs a nested run: answer its suspended steps, or set ReplaceNested",
			ErrNoSuspension, step.id)
	case job.Nested == nil && resumed.ReplaceNested:
		return fmt.Errorf("%w: step %q has no nested run to replace", ErrNoSuspension, step.id)
	default:
		return nil
	}
}

// suspended finds the suspended invocation of this run a resumed step addresses, returning its step and its
// index among the step's invocations.
func (l *runLoop) suspended(resumed *ResumedStep) (*plannedStep, int, error) {
	step, known := l.runner.plan.byID[resumed.StepID]
	recorded := l.state.steps[resumed.StepID]

	if known && recorded != nil && resumed.Iteration == recorded.Loop.iteration() {
		for index := range recorded.Jobs {
			job := &recorded.Jobs[index]
			if job.Status == StatusSuspended && slices.Equal(job.Index, resumed.ScatterIndex) {
				return step, index, nil
			}
		}
	}

	return nil, 0, ErrNoSuspension
}

// route applies one resumed outcome to the run it addresses: this one when rest, what is left of its Parent,
// is empty, else the nested run of the invocation rest starts with, which is then continued rather than
// left suspended.
func (l *runLoop) route(ctx context.Context, resumed *ResumedStep, rest StepPath) error {
	if len(rest) == 0 {
		return l.injectOne(resumed)
	}

	nested, err := l.nestedAt(ctx, &rest[0])
	if err != nil {
		return err
	}

	err = nested.loop.route(ctx, resumed, rest[1:])
	if err != nil {
		return err
	}

	slot := &l.state.step(nested.step.id).Jobs[nested.index]
	slot.Status, slot.Suspension = "", nil

	return nil
}

// nestedAt returns the nested run of the invocation of this run at addr, restoring it on first use. It fails
// with [ErrNoSuspension] when addr names no invocation that holds a nested state; the iteration must be the
// one in flight.
func (l *runLoop) nestedAt(ctx context.Context, addr *StepAddress) (*mountedRun, error) {
	step, known := l.runner.plan.byID[addr.StepID]
	recorded := l.state.steps[addr.StepID]

	if known && recorded != nil && recorded.Loop.iteration() == addr.Iteration {
		for index := range recorded.Jobs {
			slot := &recorded.Jobs[index]
			if slot.Nested != nil && slices.Equal(slot.Index, addr.ScatterIndex) {
				return l.restoreNested(ctx, step, recorded, index)
			}
		}
	}

	return nil, fmt.Errorf("%w: no nested run at %s", ErrNoSuspension, append(l.runner.path.clone(), *addr))
}

// restoreNested builds, once per Resume, the loop of the nested run whose state step's index-th invocation
// records, without rehydrating it. The call it is built from carries the invocation's address only: the
// subworkflow step is not gated, nor are its resources selected, again.
func (l *runLoop) restoreNested(
	ctx context.Context, step *plannedStep, recorded *stepState, index int,
) (*mountedRun, error) {
	key := nestedKey{step: step.id, index: index}
	if nested, built := l.restored[key]; built {
		return nested, nil
	}

	slot := &recorded.Jobs[index]
	if !isStepContainer(step.run) || !recorded.Started || !l.mayHoldNested(recorded, slot) {
		return nil, fmt.Errorf("%w: step %q records a nested run it cannot have",
			ErrStateMismatch, step.id)
	}

	call := l.addressCall(step, slot.Index, recorded.Loop.iteration())

	child, err := newChildRunner(ctx, l.runner, call)
	if err != nil {
		return nil, err
	}

	nested := &mountedRun{
		loop: child.newLoop(slot.Nested), call: call, step: step, job: nil, index: index, order: 0, closed: false,
	}
	l.restored[key] = nested

	return nested, nil
}

// mayHoldNested reports whether slot, an invocation recorded in recorded, may hold a nested state: it has
// no final outcome, in a step that has none; or, under OnErrorStop, it or its step failed, and the state
// keeps the nested runs the failure cut off.
func (l *runLoop) mayHoldNested(recorded *stepState, slot *jobState) bool {
	if l.runner.cfg.OnError != OnErrorContinue && (failed(slot.Status) || failed(recorded.Status)) {
		return true
	}

	return recorded.Status == "" && !slot.terminal()
}

// restore rebuilds the run-time state of the run from its snapshot, then that of every nested run the
// snapshot records, at every depth, in plan order then job order. A record of a step the workflow does
// not have is a mismatch.
func (l *runLoop) restore(ctx context.Context) error {
	for _, id := range slices.Sorted(maps.Keys(l.state.steps)) {
		if _, known := l.runner.plan.byID[id]; !known {
			return fmt.Errorf("%w: the state records step %q, which the workflow does not have", ErrStateMismatch, id)
		}
	}

	err := l.rehydrateSteps()
	if err != nil {
		return err
	}

	for _, step := range l.runner.plan.steps {
		err = l.restoreNestedRuns(ctx, step)
		if err != nil {
			return err
		}
	}

	return nil
}

// restoreNestedRuns restores the nested run of every invocation of step whose record holds one.
func (l *runLoop) restoreNestedRuns(ctx context.Context, step *plannedStep) error {
	recorded := l.state.steps[step.id]
	if recorded == nil {
		return nil
	}

	for index := range recorded.Jobs {
		if recorded.Jobs[index].Nested == nil {
			continue
		}

		nested, err := l.restoreNested(ctx, step, recorded, index)
		if err != nil {
			return err
		}

		err = nested.loop.restore(ctx)
		if err != nil {
			return fmt.Errorf("%s: %w", describe(nested.call), err)
		}
	}

	return nil
}

// stoppedLoop is the loop of a state that records a failure under OnErrorStop, which Resume refuses with
// [ErrRunStopped]: restored, without any answer, only so its open suspensions can be listed as cancelled.
// If it cannot be restored, the error says why.
func (r *Runner) stoppedLoop(ctx context.Context, restored *RunState) (*runLoop, error) {
	loop := r.newLoop(restored)

	err := loop.restore(ctx)
	if err != nil {
		return nil, err
	}

	return loop, ErrRunStopped
}

// restoreRun builds the loop Resume runs: it checks and copies state, applies every resumed outcome where
// its address leads, then rebuilds the run-time state of the run and of every nested run state records.
// Nothing has run when it fails.
func (r *Runner) restoreRun(ctx context.Context, state RunState, resumed []ResumedStep) (*runLoop, error) {
	restored, err := state.rehydrate()
	if err != nil {
		return nil, err
	}

	if r.cfg.OnError != OnErrorContinue && restored.recordsFailure() {
		return r.stoppedLoop(ctx, restored)
	}

	loop := r.newLoop(restored)

	for index := range resumed {
		answer := &resumed[index]

		err = loop.route(ctx, answer, answer.Parent)
		if err != nil {
			return nil, fmt.Errorf("resumed step %s: %w", answer.Path(), err)
		}
	}

	err = loop.restore(ctx)
	if err != nil {
		return nil, err
	}

	return loop, nil
}

// rehydrateSteps rebuilds run-time state from a snapshot so the loop can resume.
func (l *runLoop) rehydrateSteps() error {
	for _, step := range l.runner.plan.steps {
		recorded := l.state.steps[step.id]
		if recorded == nil || !recorded.Started || recorded.Status != "" {
			continue
		}

		err := l.restart(step, recorded)
		if err != nil {
			return err
		}

		if l.failsFast(step, recorded) {
			continue
		}

		l.settle(step, recorded)
	}

	return nil
}

// restart re-derives inputs for a started step unless all its invocations are terminal. A loop step is
// rebuilt from its recorded iteration instead.
func (l *runLoop) restart(step *plannedStep, recorded *stepState) error {
	if step.loop != nil {
		return l.restartLoop(step, recorded)
	}

	if recorded.Loop != nil {
		return fmt.Errorf("%w: step %q is not a loop but the state records an iteration", ErrStateMismatch, step.id)
	}

	if !slices.ContainsFunc(recorded.Jobs, func(job jobState) bool { return !job.terminal() }) {
		return nil
	}

	inputs, err := l.stepInputs(step)
	if err != nil {
		return err
	}

	jobs, shape, err := expandJobs(step, inputs)
	if err != nil {
		return err
	}

	if len(jobs) != len(recorded.Jobs) || !slices.Equal(shape, recorded.Shape) {
		return fmt.Errorf("%w: step %q recorded %d sub-jobs of shape %v but now expands to %d of shape %v",
			ErrStateMismatch, step.id, len(recorded.Jobs), recorded.Shape, len(jobs), shape)
	}

	l.jobs[step.id] = jobs

	return l.gateJobs(step, recorded)
}

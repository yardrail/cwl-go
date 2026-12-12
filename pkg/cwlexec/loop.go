package cwlexec

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
)

// runJob is the in-memory state of one invocation. Persisted state lives in [jobState].
type runJob struct {
	inputs     map[string]any
	index      []int
	err        error
	iteration  int // 1-based loop iteration; 0 for a step that is not a loop
	dispatched bool
	// mounted is the nested run mounted for this invocation of a subworkflow step; nil for any other step,
	// and once the nested run's outcome is recorded.
	mounted *mountedRun
}

// nestedKey names an invocation of a run by its step and its index among the step's invocations.
type nestedKey struct {
	step  string
	index int
}

// jobDone is an invocation's outcome, as folded into its run's state.
type jobDone struct {
	err    error
	step   *plannedStep
	job    *runJob
	result Result
	index  int
}

// runLoop is the state machine of one run, the top-level one or a nested one. A [DispatchLoop] drives it,
// and the runs mounted under it, from the goroutine the host calls Pending and Complete on.
type runLoop struct {
	runner *Runner
	state  *RunState
	jobs   map[string][]runJob
	errs   map[string]error
	// parent is the run this one is mounted under, and mount its record there; nil for the top-level run.
	parent *runLoop
	mount  *mountedRun
	// restored are the nested runs Resume built from the state, by the invocation whose record holds their
	// state, until the dispatch loop mounts them. Looked up, never iterated.
	restored map[nestedKey]*mountedRun
	// dirtyNested are the runs mounted under this one that changed since this one last advanced them.
	dirtyNested []*mountedRun
	// running counts this run's own invocations in the host's hands; nested counts the runs mounted under
	// it and not yet recorded; mounts numbers the runs mounted under it so far.
	running int
	nested  int
	mounts  int
	stopped bool
	// dirty: something changed that the dispatch loop has not advanced this run over yet.
	dirty bool
	// held: the last pass left ready invocations behind for MaxParallel; inHeld: queued for capacity.
	held   bool
	inHeld bool
	// begun: this run, or one nested in it, has handed out an invocation.
	begun bool
	// cutShort: a run nested in this one was abandoned under a stopped run; this one hands out nothing more
	// and is abandoned in turn, never recorded.
	cutShort bool
	// fault is a broken internal invariant found while driving or listing this run, wrapping
	// [ErrInternal]; set on the top-level run only. It is kept apart from the run's error, which may be a
	// handler's error wrapping anything.
	fault error
}

// newLoop prepares the state machine for a run, taking ownership of state.
func (r *Runner) newLoop(state *RunState) *runLoop {
	return &runLoop{
		runner:      r,
		state:       state,
		jobs:        make(map[string][]runJob, len(r.plan.steps)),
		errs:        make(map[string]error, len(r.plan.steps)),
		parent:      nil,
		mount:       nil,
		restored:    make(map[nestedKey]*mountedRun),
		dirtyNested: nil,
		running:     0,
		nested:      0,
		mounts:      0,
		stopped:     false,
		dirty:       false,
		held:        false,
		inHeld:      false,
		begun:       false,
		cutShort:    false,
		fault:       nil,
	}
}

// finished reports whether the run has nothing left to do before its outcome can be taken: nothing of it
// in the host's hands, no run mounted under it still going, no ready invocation held back by MaxParallel,
// and no change the dispatch loop has not advanced it over.
func (l *runLoop) finished() bool {
	return l.running == 0 && l.nested == 0 && !l.held && !l.dirty
}

// closed reports whether l, or a run it is nested in, was already recorded on its step or abandoned.
func (l *runLoop) closed() bool {
	for run := l; run.mount != nil; run = run.parent {
		if run.mount.closed {
			return true
		}
	}

	return false
}

// halted reports whether l hands out nothing more: it stopped under OnErrorStop, or was cut short.
func (l *runLoop) halted() bool {
	return l.stopped || l.cutShort
}

// underStopped reports whether a run above l stopped under OnErrorStop.
func (l *runLoop) underStopped() bool {
	for run := l.parent; run != nil; run = run.parent {
		if run.stopped {
			return true
		}
	}

	return false
}

// markBegun records that l handed out an invocation, and so did every run above it.
func (l *runLoop) markBegun() {
	for run := l; run != nil && !run.begun; run = run.parent {
		run.begun = true
	}
}

// markDirty records that l changed, and that each run above it has a changed run mounted under it. A
// closed run is past changing.
func (l *runLoop) markDirty() {
	if l.closed() {
		return
	}

	for run := l; run != nil && !run.dirty; run = run.parent {
		run.dirty = true

		if run.parent != nil {
			run.parent.dirtyNested = append(run.parent.dirtyNested, run.mount)
		}
	}
}

// takeDirtyNested returns, in mount order, the runs mounted under l that changed, and forgets them.
func (l *runLoop) takeDirtyNested() []*mountedRun {
	dirty := l.dirtyNested
	l.dirtyNested = nil

	slices.SortFunc(dirty, func(a, b *mountedRun) int { return cmp.Compare(a.order, b.order) })

	return dirty
}

// run drives the run, and every run nested in it, to completion or suspension through one [DispatchLoop]:
// [Config.ExecuteFunc] if set, else [goroutineExecute].
func (l *runLoop) run(ctx context.Context) (RunResult, error) {
	execute := l.runner.cfg.ExecuteFunc
	if execute == nil {
		execute = func(loop *DispatchLoop) error { return goroutineExecute(ctx, loop) }
	}

	loop := newDispatchLoop(ctx, l)

	err := execute(loop)

	if l.fault != nil {
		return RunResult{}, l.fault
	}

	if err == nil {
		err = loop.err
	}

	if err != nil {
		cancelled, fault := l.cancelledByAFailure()
		if fault != nil {
			l.fault = fault

			return RunResult{}, fault
		}

		return RunResult{
			Outputs: nil, Status: StatusPermanentFail, Suspensions: nil, Cancelled: cancelled, State: l.state.clone(),
		}, err
	}

	return l.result()
}

// cancelledByAFailure lists the run's open suspensions when it stopped under OnErrorStop with a failure
// recorded, at any depth: an interrupted run whose failure has not reached its result. Nil otherwise.
func (l *runLoop) cancelledByAFailure() ([]Suspension, error) {
	if l.runner.cfg.OnError == OnErrorContinue || !l.state.recordsFailure() {
		return nil, nil
	}

	return l.suspensions()
}

// startReadySteps starts steps whose dependencies are all satisfied. Returns true if any started.
func (l *runLoop) startReadySteps() bool {
	if l.stopped {
		return false
	}

	progressed := false

	for _, step := range l.runner.plan.steps {
		recorded := l.state.step(step.id)
		if recorded.Started || recorded.Status != "" || !l.ready(step) {
			continue
		}

		l.startStep(step, recorded)

		progressed = true
	}

	return progressed
}

// ready reports whether all dependencies have produced outputs.
func (l *runLoop) ready(step *plannedStep) bool {
	for _, dep := range step.deps {
		if !produced(l.state.steps[dep]) {
			return false
		}
	}

	return true
}

// produced reports whether a step finished with usable outputs (success or skipped).
func produced(recorded *stepState) bool {
	return recorded != nil && (recorded.Status == StatusSuccess || recorded.Status == StatusSkipped)
}

// startStep resolves inputs, expands scatter, applies valueFrom/when, and records invocations.
func (l *runLoop) startStep(step *plannedStep, recorded *stepState) {
	recorded.Started = true

	inputs, err := l.stepInputs(step)
	if err != nil {
		l.failStep(step, recorded, err)

		return
	}

	jobs, shape, err := expandJobs(step, inputs)
	if err != nil {
		l.failStep(step, recorded, err)

		return
	}

	l.adopt(step, recorded, jobs, shape)

	err = l.gateJobs(step, recorded)
	if err != nil {
		l.failStep(step, recorded, err)

		return
	}

	l.finishIfComplete(step, recorded)
}

// adopt installs expanded jobs on the step and records their scatter coordinates.
func (l *runLoop) adopt(step *plannedStep, recorded *stepState, jobs []runJob, shape []int) {
	l.jobs[step.id] = jobs
	recorded.Shape = shape
	recorded.Jobs = make([]jobState, len(jobs))

	for index := range jobs {
		recorded.Jobs[index].Index = jobs[index].index
	}
}

// gateJobs applies valueFrom and `when` to each pending invocation. A loop step's condition is its own.
func (l *runLoop) gateJobs(step *plannedStep, recorded *stepState) error {
	if step.loop != nil {
		return l.beginLoop(step, recorded)
	}

	jobs := l.jobs[step.id]

	for index := range jobs {
		// Admitted before: a job holding a nested run is never gated again.
		if recorded.Jobs[index].Status != "" || recorded.Jobs[index].Nested != nil {
			continue
		}

		resolved, err := applyValueFrom(step, jobs[index].inputs)
		if err != nil {
			return err
		}

		jobs[index].inputs = resolved

		admitted, err := EvalWhen(step.when, resolved, step.eval)
		if err != nil {
			return fmt.Errorf("step %q: %w", step.id, err)
		}

		if admitted {
			continue
		}

		recorded.Jobs[index].Status = StatusSkipped
		recorded.Jobs[index].Outputs = SkippedOutputs(step.out)
	}

	return nil
}

// record folds an invocation's result into run state via [Outcome].
func (l *runLoop) record(finished *jobDone) {
	step := finished.step
	recorded := l.state.step(step.id)
	job := &recorded.Jobs[finished.index]

	result, err := Outcome(finished.result, finished.err)

	job.Status = result.Status
	job.Suspension = wireSuspension(result.Suspension)
	job.Nested = nil

	if job.Suspension != nil {
		// The invocation's own address, whatever the handler built its Suspension from.
		job.Suspension.StepID = step.id
		job.Suspension.ScatterIndex = slices.Clone(finished.job.index)
		job.Suspension.Iteration = finished.job.iteration
	}

	if err != nil {
		job.Error = err.Error()
		finished.job.err = err
	}

	if result.Status == StatusSuccess {
		job.Outputs = projectOutputs(step.out, result.Outputs)
	}

	if l.failsFastOn(step, recorded, finished.index) {
		return
	}

	l.settle(step, recorded)
}

// finishIfComplete completes the step once all its invocations have terminal outcomes.
func (l *runLoop) finishIfComplete(step *plannedStep, recorded *stepState) {
	for index := range recorded.Jobs {
		if !recorded.Jobs[index].terminal() {
			return
		}
	}

	status, failed := l.jobsOutcome(step, recorded)
	if failed != nil {
		l.failStepWith(step, recorded, status, failed)

		return
	}

	outputs, err := gatherStep(step, recorded)
	if err != nil {
		l.failStep(step, recorded, err)

		return
	}

	recorded.Status = status
	recorded.Outputs = outputs
}

// jobsOutcome reduces all invocation outcomes to the step's overall status.
func (l *runLoop) jobsOutcome(step *plannedStep, recorded *stepState) (Status, error) {
	worst := StatusSuccess

	var failure error

	for index := range recorded.Jobs {
		status := recorded.Jobs[index].Status
		if status != StatusPermanentFail && status != StatusTemporaryFail {
			continue
		}

		if failure == nil || (worst == StatusTemporaryFail && status == StatusPermanentFail) {
			worst, failure = status, l.jobError(step, recorded, index)
		}
	}

	if failure != nil {
		return worst, failure
	}

	if recorded.Shape == nil && recorded.Jobs[0].Status == StatusSkipped {
		return StatusSkipped, nil
	}

	return StatusSuccess, nil
}

// jobError returns the error for a failed invocation, preferring the live value over serialized text.
func (l *runLoop) jobError(step *plannedStep, recorded *stepState, index int) error {
	jobs := l.jobs[step.id]
	if index < len(jobs) && jobs[index].err != nil {
		return jobs[index].err
	}

	return fmt.Errorf("%w: %s", ErrStepFailed, recorded.Jobs[index].Error)
}

// failStep records a permanent failure for the step.
func (l *runLoop) failStep(step *plannedStep, recorded *stepState, err error) {
	l.failStepWith(step, recorded, StatusPermanentFail, err)
}

// failStepWith records a step failure. Stops the loop unless OnErrorContinue is set.
func (l *runLoop) failStepWith(step *plannedStep, recorded *stepState, status Status, err error) {
	recorded.Started = true
	recorded.Status = status
	recorded.Error = err.Error()
	l.errs[step.id] = err

	if l.runner.cfg.OnError != OnErrorContinue {
		l.stopped = true
	}
}

// stepInputs resolves the input object for a step. Implicit steps use the run's inputs directly.
func (l *runLoop) stepInputs(step *plannedStep) (map[string]any, error) {
	if !step.implicit {
		return resolveInputs(step, l.sourceValue)
	}

	object := make(map[string]any, len(l.state.inputs)+len(step.defaults))
	maps.Copy(object, l.state.inputs)
	applyProcessDefaults(step.defaults, object)

	return object, nil
}

// sourceValue reads the value behind a resolved source identifier.
func (l *runLoop) sourceValue(id string) (any, bool) {
	ref, known := l.runner.plan.sources[id]
	if !known {
		return nil, false
	}

	if ref.Step == "" {
		return l.state.inputs[ref.Port], true
	}

	recorded := l.state.steps[ref.Step]
	if recorded == nil || !produced(recorded) {
		return nil, false
	}

	return recorded.Outputs[ref.Port], true
}

// expandJobs enumerates a step's invocations: one if unscattered, or one per scatter element.
func expandJobs(step *plannedStep, inputs map[string]any) ([]runJob, []int, error) {
	if len(step.scatter) == 0 {
		return []runJob{{inputs: inputs, index: nil, err: nil, iteration: 0, dispatched: false, mounted: nil}}, nil, nil
	}

	method := step.method
	if method == "" {
		method = Dotproduct
	}

	expanded, err := ExpandScatter(inputs, step.scatter, method)
	if err != nil {
		return nil, nil, fmt.Errorf("step %q: %w", step.id, err)
	}

	jobs := make([]runJob, 0, len(expanded.Jobs))
	for _, job := range expanded.Jobs {
		jobs = append(jobs, runJob{
			inputs: job.Inputs, index: job.Index, err: nil, iteration: 0, dispatched: false, mounted: nil,
		})
	}

	return jobs, expanded.OutShape.Dims, nil
}

// gatherStep assembles a step's output object from its invocations.
func gatherStep(step *plannedStep, recorded *stepState) (map[string]any, error) {
	if recorded.Shape == nil {
		return recorded.Jobs[0].Outputs, nil
	}

	expanded := ScatterPlan{
		Method:   "",
		Keys:     nil,
		Jobs:     make([]ScatterJob, 0, len(recorded.Jobs)),
		OutShape: OutShape{Dims: recorded.Shape},
	}

	outputs := make(map[int]map[string]any, len(recorded.Jobs))

	for index := range recorded.Jobs {
		expanded.Jobs = append(expanded.Jobs, ScatterJob{Inputs: nil, Index: recorded.Jobs[index].Index})
		outputs[index] = recorded.Jobs[index].Outputs
	}

	gathered, err := expanded.Gather(outputs, step.out)
	if err != nil {
		return nil, fmt.Errorf("step %q: %w", step.id, err)
	}

	return gathered, nil
}

// projectOutputs reduces outputs to only the ports declared in the step's out list.
func projectOutputs(ports []string, outputs map[string]any) map[string]any {
	projected := make(map[string]any, len(ports))
	for _, port := range ports {
		projected[port] = outputs[port]
	}

	return projected
}

// newCall builds the [StepCall] for one invocation, resolving resources and directories.
func (l *runLoop) newCall(job *runJob, step *plannedStep) (*StepCall, error) {
	call := l.addressCall(step, job.index, job.iteration)
	call.Inputs = projectDeclaredInputs(step, job.inputs)

	if l.runner.registry.IsUnbudgeted(step.class) {
		return call, nil
	}

	request, err := resourceRequest(step, call)
	if err != nil {
		return nil, fmt.Errorf("step %q: %w", step.id, err)
	}

	resources, err := l.runner.cfg.selectResources(request)
	if err != nil {
		return nil, fmt.Errorf("step %q: %w", step.id, err)
	}

	call.Resources = resources

	return call, nil
}

// addressCall builds the call of step's invocation at index and iteration with everything but its inputs
// and resources: all a nested run restored from state is built from.
func (l *runLoop) addressCall(step *plannedStep, index []int, iteration int) *StepCall {
	dirs := l.runner.cfg.dirsFor(step.id, index, iteration)

	return &StepCall{
		StepID:            step.id,
		Process:           step.run,
		Class:             step.class,
		Inputs:            nil,
		ScatterIndex:      index,
		Iteration:         iteration,
		Parent:            l.runner.path.clone(),
		Requirements:      step.scope,
		Resources:         Resources{Cores: 0, RAMMiB: 0, TmpDirMiB: 0, OutDirMiB: 0},
		ContainerExecutor: l.runner.cfg.ContainerExecutor,
		OutputResolver:    l.runner.cfg.OutputResolver,
		Containers:        l.runner.cfg.Containers,
		OutDir:            dirs.OutDir,
		TmpDir:            dirs.TmpDir,
		Eval:              step.eval,
		Logger:            l.runner.cfg.Logger,
		NoComputeChecksum: l.runner.cfg.NoComputeChecksum,
	}
}

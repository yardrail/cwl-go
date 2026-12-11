package cwlexec

import "context"

// StepInvocation is a ready-to-run step handler call. The caller decides how to
// run it (goroutine, coroutine, synchronously) and feeds the result back via
// [DispatchLoop.Complete].
type StepInvocation struct {
	path     StepPath
	id       int
	fn       func(context.Context) (Result, error)
	complete func(Result, error)
}

// ID returns the invocation's identifier, the handle to pass back to [DispatchLoop.Complete]. It is unique
// among the invocations of one DispatchLoop, that is of one [Runner.Run] or [Runner.Resume] call, nested
// runs included, and numbering starts again for the next one. Use [StepInvocation.Path] as a durable key.
func (inv StepInvocation) ID() int { return inv.id }

// Path returns the invocation's full address, the [StepCall.Path] of the call it runs, for hosts that name
// units of work after it. The result shares no memory with the invocation.
func (inv StepInvocation) Path() StepPath { return inv.path.clone() }

// Run executes the step handler with the given context and returns its result.
// The context is passed through to the handler's Execute method, allowing the
// caller to control cancellation and carry values (e.g. a Temporal coroutine
// context).
func (inv StepInvocation) Run(ctx context.Context) (Result, error) { return inv.fn(ctx) }

// DispatchLoop exposes a run's state machine to a caller-provided execution loop: the caller calls Pending
// to get dispatchable work, runs each StepInvocation however it likes, and feeds results back via Complete.
//
// One DispatchLoop drives a whole [Runner.Run] or [Runner.Resume] call, every nested run included. A step
// that runs a workflow is never handed out: Pending starts its nested run in place and hands out that run's
// invocations with the rest, at any depth, and records the nested run's outcome on the step once it has
// nothing left in flight. So every invocation the caller sees runs a handler, and no invocation waits on
// another.
type DispatchLoop struct {
	l *runLoop
	// nestedRunner builds the runner of a subworkflow step's nested run, under the Run or Resume context.
	nestedRunner func(parent *Runner, call *StepCall) (*Runner, error)
	dispatched   []StepInvocation
	nextID       int
	inFlight     int
}

// mountedRun is a nested run the dispatch loop drives in place of a subworkflow step's handler call.
type mountedRun struct {
	loop  *runLoop
	call  *StepCall
	step  *plannedStep
	job   *runJob
	index int
}

// newDispatchLoop prepares the dispatch loop of one Run or Resume call on l, whose nested runs are built
// under ctx.
func newDispatchLoop(ctx context.Context, l *runLoop) *DispatchLoop {
	return &DispatchLoop{
		l: l,
		nestedRunner: func(parent *Runner, call *StepCall) (*Runner, error) {
			return newChildRunner(ctx, parent, call)
		},
		dispatched: nil,
		nextID:     0,
		inFlight:   0,
	}
}

// Pending returns the invocations that are ready to dispatch, at every depth, keeping the invocations in
// flight within the top-level runner's MaxParallel. It first advances the run as far as it goes without a
// handler result: steps whose inputs became available are started, steps skipped or failed without an
// invocation are recorded, nested runs are started and finished ones recorded, until nothing changes. Each
// level's ready invocations come in plan order, before those of the nested runs it started, which follow in
// the order those were started. Returns nil when nothing is ready. The caller must dispatch each returned
// invocation exactly once, and call Pending again after Complete.
func (d *DispatchLoop) Pending() []StepInvocation {
	var batch []StepInvocation

	d.advance(d.l, &batch)

	return batch
}

// Complete feeds a finished invocation's result back into the state machine.
// Must be called exactly once per dispatched invocation.
func (d *DispatchLoop) Complete(id int, result Result, err error) {
	d.inFlight--
	d.dispatched[id].complete(result, err)
}

// InFlight returns how many invocations, at any depth, have been dispatched but not yet completed.
func (d *DispatchLoop) InFlight() int { return d.inFlight }

// hasCapacity reports whether another invocation may be handed out under MaxParallel, which caps the whole
// run, nested runs included.
func (d *DispatchLoop) hasCapacity() bool {
	limit := d.l.runner.cfg.MaxParallel

	return limit <= 0 || d.inFlight < limit
}

// advance advances l and the runs mounted under it until nothing changes without a handler result,
// appending what became dispatchable to batch.
func (d *DispatchLoop) advance(l *runLoop, batch *[]StepInvocation) {
	for progressed := true; progressed; {
		progressed = l.startReadySteps()

		if !l.stopped {
			for _, step := range l.runner.plan.steps {
				progressed = d.collectStep(l, step, batch) || progressed
			}
		}

		progressed = d.advanceMounted(l, batch) || progressed
	}
}

// advanceMounted advances the nested runs mounted under l and records each one that has nothing left in
// flight as its subworkflow step's outcome. Reports whether any was recorded.
func (d *DispatchLoop) advanceMounted(l *runLoop, batch *[]StepInvocation) bool {
	recorded := false
	mounted := l.mounted
	l.mounted = nil

	for _, nested := range mounted {
		d.advance(nested.loop, batch)

		if nested.loop.running > 0 {
			l.mounted = append(l.mounted, nested)

			continue
		}

		run, err := nested.loop.result()
		result, err := subResult(nested.call, run, err)

		l.running--
		l.record(&jobDone{step: nested.step, job: nested.job, index: nested.index, result: result, err: err})

		recorded = true
	}

	return recorded
}

// collectStep hands out a started step's undispatched invocations, mounting the nested runs of a step that
// runs a workflow. Reports whether it changed l's state other than by handing out invocations.
func (d *DispatchLoop) collectStep(l *runLoop, step *plannedStep, batch *[]StepInvocation) bool {
	recorded := l.state.step(step.id)
	if !recorded.Started || recorded.Status != "" {
		return false
	}

	jobs := l.jobs[step.id]
	nested := isStepContainer(step.run)
	changed := false

	for index := range jobs {
		if recorded.Status != "" {
			return changed
		}

		if jobs[index].dispatched || recorded.Jobs[index].Status != "" || (!nested && !d.hasCapacity()) {
			continue
		}

		inv, handedOut := d.dispatch(l, step, &jobs[index], index)
		if !handedOut {
			changed = true

			continue
		}

		*batch = append(*batch, inv)
	}

	return changed
}

// dispatch builds the call for job, the index-th invocation of step, and either hands it out or, for a step
// that runs a workflow, mounts its nested run. Reports whether it handed out an invocation; when it did not,
// l's state changed.
func (d *DispatchLoop) dispatch(l *runLoop, step *plannedStep, job *runJob, index int) (StepInvocation, bool) {
	none := StepInvocation{path: nil, id: 0, fn: nil, complete: nil}

	call, err := l.newCall(job, step)
	if err != nil {
		l.fail(step, job, index, err)

		return none, false
	}

	if isStepContainer(step.run) {
		err = d.mount(l, &mountedRun{loop: nil, call: call, step: step, job: job, index: index})
		if err != nil {
			l.fail(step, job, index, err)
		}

		return none, false
	}

	job.dispatched = true
	l.running++
	d.inFlight++

	inv := StepInvocation{
		path: call.Path(),
		id:   d.nextID,
		fn: func(ctx context.Context) (Result, error) {
			return step.handler.Execute(ctx, call)
		},
		complete: func(result Result, err error) {
			l.running--
			l.record(&jobDone{step: step, job: job, index: index, result: result, err: err})
		},
	}

	d.nextID++
	d.dispatched = append(d.dispatched, inv)

	return inv, true
}

// fail records err as the outcome of job, the index-th invocation of step, which no handler ran.
func (l *runLoop) fail(step *plannedStep, job *runJob, index int, err error) {
	empty := Result{Status: "", Outputs: nil, Suspension: nil, Process: nil}
	l.record(&jobDone{step: step, job: job, index: index, result: empty, err: err})
}

// mount starts the nested run of nested's subworkflow-step invocation under l.
func (d *DispatchLoop) mount(l *runLoop, nested *mountedRun) error {
	child, err := d.nestedRunner(l.runner, nested.call)
	if err != nil {
		return err
	}

	nested.loop = child.newLoop(newRunState(child.initialInputs(nested.call.Inputs)))
	nested.job.dispatched = true
	l.running++
	l.mounted = append(l.mounted, nested)

	return nil
}

// invocationDone is one invocation's result on its way back to [goroutineExecute].
type invocationDone struct {
	err    error
	result Result
	id     int
}

// goroutineExecute is the dispatch loop a [Runner] uses when [Config.ExecuteFunc] is nil: every invocation
// runs on a goroutine of its own, under ctx, and cancelling ctx ends the run.
func goroutineExecute(ctx context.Context, loop *DispatchLoop) error {
	done := make(chan invocationDone)
	quit := make(chan struct{})

	defer close(quit)

	for {
		pending := loop.Pending()
		if len(pending) == 0 && loop.InFlight() == 0 {
			return nil
		}

		for _, inv := range pending {
			go runOnGoroutine(ctx, inv, done, quit)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case finished := <-done:
			loop.Complete(finished.id, finished.result, finished.err)
		}
	}
}

// runOnGoroutine runs inv under ctx and reports its result on done, unless the loop quit first.
func runOnGoroutine(ctx context.Context, inv StepInvocation, done chan<- invocationDone, quit <-chan struct{}) {
	result, err := inv.Run(ctx)

	select {
	case done <- invocationDone{id: inv.ID(), result: result, err: err}:
	case <-quit:
	}
}

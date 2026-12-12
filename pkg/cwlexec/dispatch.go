package cwlexec

import (
	"context"
	"errors"
	"fmt"
)

// StepInvocation is a ready-to-run step handler call. The caller decides how to
// run it (goroutine, coroutine, synchronously) and feeds the result back via
// [DispatchLoop.Complete].
type StepInvocation struct {
	path StepPath
	id   int
	fn   func(context.Context) (Result, error)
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

// ErrInternal reports a broken internal invariant of the engine: a bug in cwlexec, not in the document,
// the state or the host. The engine never panics on one: the [Runner.Run] or [Runner.Resume] call that
// found it returns an error wrapping ErrInternal and naming the step path, with the state it started from
// (for Resume, the state it was given), and its [DispatchLoop] hands out nothing more. The engine records
// such a fault apart from the run's error, so a handler's error that wraps ErrInternal (one passed up from
// an inner Runner, say) is an ordinary step failure.
var ErrInternal = errors.New("cwlexec: internal error")

// errRecordedTwice is the internal invariant a nested run recorded on its step a second time breaks.
var errRecordedTwice = fmt.Errorf("%w: nested run recorded twice", ErrInternal)

// errNestedNotRestored is the internal invariant an invocation holding a nested state with no loop over it
// breaks.
var errNestedNotRestored = fmt.Errorf("%w: nested state without a nested run", ErrInternal)

// ErrUnknownInvocation reports a [DispatchLoop.Complete] for an ID the loop is not waiting on: one it never
// handed out, or one already completed.
var ErrUnknownInvocation = errors.New("no invocation in flight has this ID")

// DispatchLoop exposes a run's state machine to a caller-provided execution loop: the caller calls Pending
// to get dispatchable work, runs each StepInvocation however it likes, and feeds results back via Complete.
//
// One DispatchLoop drives a whole [Runner.Run] or [Runner.Resume] call, every nested run included. A step
// that runs a workflow is never handed out: Pending starts its nested run in place and hands out that run's
// invocations with the rest, at any depth, and records the nested run's outcome on the step once it is
// finished: nothing of it in flight, nothing nested in it still running, and nothing ready held back by
// MaxParallel. So every invocation the caller sees runs a handler, and no invocation waits on another.
type DispatchLoop struct {
	l *runLoop
	// nestedRunner builds the runner of a subworkflow step's nested run, under the Run or Resume context.
	nestedRunner func(parent *Runner, call *StepCall) (*Runner, error)
	// cancelled reports the Run or Resume context's error, once it is cancelled.
	cancelled func() error
	// err is the context error that stopped the loop advancing; nil while it runs.
	err error
	// fault is the broken internal invariant that stopped the loop, wrapping [ErrInternal]; nil while it runs.
	fault error
	// completions are the invocations in flight, by ID; an entry goes when its invocation completes.
	completions map[int]func(Result, error)
	// held are the runs with ready invocations MaxParallel held back, in the order they were held.
	held     []*runLoop
	nextID   int
	inFlight int
}

// mountedRun is a nested run the dispatch loop drives in place of a subworkflow step's handler call.
type mountedRun struct {
	loop  *runLoop
	call  *StepCall
	step  *plannedStep
	job   *runJob
	index int
	// order is the run's place among the runs mounted under the same parent, in mount order.
	order int
	// closed: the run was recorded on its step, or abandoned; it is never advanced again.
	closed bool
}

// newDispatchLoop prepares the dispatch loop of one Run or Resume call on l, whose nested runs are built
// under ctx and which stops advancing once ctx is cancelled.
func newDispatchLoop(ctx context.Context, l *runLoop) *DispatchLoop {
	l.dirty = true

	return &DispatchLoop{
		l: l,
		nestedRunner: func(parent *Runner, call *StepCall) (*Runner, error) {
			return newChildRunner(ctx, parent, call)
		},
		cancelled:   ctx.Err,
		err:         nil,
		fault:       nil,
		completions: make(map[int]func(Result, error)),
		held:        nil,
		nextID:      0,
		inFlight:    0,
	}
}

// Pending returns the invocations that are ready to dispatch, at every depth, keeping the invocations in
// flight within the top-level runner's MaxParallel. It first advances, as far as they go without a handler
// result, the runs that changed since the last call (a completion, a nested run finishing, capacity freed
// for work MaxParallel held back): steps whose inputs became available are started, steps skipped or failed
// without an invocation are recorded, nested runs are started and finished ones recorded. Each level's ready
// invocations come in plan order, before those of the nested runs it started, which follow in the order
// those were started.
//
// Starting a nested run builds its plan on the goroutine that calls Pending, as [NewRunner] does for the
// top-level run: that reads the files and directories the nested workflow's defaults name. A nested run
// [Runner.Resume] continues from the state was built by Resume, before the loop was handed out; Pending only
// mounts it, in plan order then scatter order, and hands out its ready invocations like any others.
//
// Returns nil when nothing is ready, once the Run or Resume context is cancelled, and once the loop found a
// broken internal invariant ([ErrInternal]): then it hands out nothing more, not even the invocations it
// was preparing, and the Run or Resume call fails. The caller must dispatch each returned invocation
// exactly once, and call Pending again after Complete.
func (d *DispatchLoop) Pending() []StepInvocation {
	var batch []StepInvocation

	for d.err == nil && d.fault == nil {
		d.wakeHeld()

		if !d.l.dirty {
			break
		}

		d.advance(d.l, &batch)
	}

	if d.fault != nil {
		d.retract(batch)

		return nil
	}

	return batch
}

// Complete feeds a finished invocation's result back into the state machine. Must be called exactly once
// per dispatched invocation; any other ID panics with an error wrapping [ErrUnknownInvocation].
func (d *DispatchLoop) Complete(id int, result Result, err error) {
	complete, inFlight := d.completions[id]
	if !inFlight {
		panic(fmt.Errorf("cwlexec: Complete(%d): %w", id, ErrUnknownInvocation))
	}

	delete(d.completions, id)
	d.inFlight--

	complete(result, err)
}

// InFlight returns how many invocations, at any depth, have been dispatched but not yet completed.
func (d *DispatchLoop) InFlight() int { return d.inFlight }

// retract takes back invocations prepared but never handed out, so InFlight counts only those a caller
// holds.
func (d *DispatchLoop) retract(batch []StepInvocation) {
	for _, invocation := range batch {
		delete(d.completions, invocation.id)
		d.inFlight--
	}
}

// internalError records a broken internal invariant: the loop advances nothing more.
func (d *DispatchLoop) internalError(fault error) {
	if d.fault == nil {
		d.fault = fault
		d.l.fault = fault
	}
}

// stopped is why the loop stopped advancing: a broken internal invariant, or the context's error; nil while
// it runs.
func (d *DispatchLoop) stopped() error {
	if d.fault != nil {
		return d.fault
	}

	return d.err
}

// capacity is how many more invocations MaxParallel lets the loop hand out; negative when unbounded.
func (d *DispatchLoop) capacity() int {
	limit := d.l.runner.cfg.MaxParallel
	if limit <= 0 {
		return -1
	}

	return limit - d.inFlight
}

// wakeHeld marks dirty, oldest first, as many held runs as there are free slots: each can use one. A run
// leaves the queue only here, so an entry whose run is no longer held (it got a slot by changing on its
// own, then maybe finished) is dropped without being woken or charged a slot.
func (d *DispatchLoop) wakeHeld() {
	for free := d.capacity(); free != 0 && len(d.held) > 0; {
		woken := d.held[0]
		d.held = d.held[1:]
		woken.inHeld = false

		if !woken.held || woken.closed() {
			continue
		}

		free--

		woken.markDirty()
	}
}

// advance advances l, and the dirty runs mounted under it, until nothing changes without a handler result,
// appending what became dispatchable to batch. Each pass starts every step it can, then hands out or
// mounts ready jobs in plan order, then advances the nested runs that changed in mount order and records
// the ones that finished.
func (d *DispatchLoop) advance(l *runLoop, batch *[]StepInvocation) {
	for l.dirty {
		d.err = d.cancelled()
		if d.stopped() != nil {
			return
		}

		l.dirty = false

		if !l.begun && l.underStopped() {
			d.abandon(l)

			return
		}

		for l.startReadySteps() {
		}

		d.collect(l, batch)
		d.advanceNested(l, batch)

		if l.held && !l.inHeld {
			l.inHeld = true
			d.held = append(d.held, l)
		}
	}
}

// advanceNested advances, in mount order, the runs mounted under l that changed, and records each one that
// finished on its subworkflow step.
func (d *DispatchLoop) advanceNested(l *runLoop, batch *[]StepInvocation) {
	for _, nested := range l.takeDirtyNested() {
		if nested.closed {
			continue
		}

		d.advance(nested.loop, batch)

		switch {
		case nested.closed || !nested.loop.finished():
		case nested.loop.cutShort && !nested.loop.stopped:
			d.abandon(nested.loop)
		default:
			d.finish(l, nested)
		}
	}
}

// abandon drops a nested run under a run stopped by OnErrorStop, leaving its subworkflow step without an
// outcome, as a queued leaf is. That happens to a run that has handed out nothing, and to a run cut short
// by such a drop once it has nothing left in flight. A parent that is not itself stopped is cut short in
// turn: it hands out nothing more and is dropped, not recorded, so no run whose work was cut short is ever
// taken as finished, and the only failure reported is the one that stopped the run above.
func (d *DispatchLoop) abandon(l *runLoop) {
	l.mount.closed = true
	l.held = false

	parent := l.parent
	parent.nested--
	parent.dirty = true

	if !parent.stopped {
		parent.cutShort = true
	}
}

// collect hands out or mounts l's ready jobs in plan order, unless l has stopped or was cut short.
func (d *DispatchLoop) collect(l *runLoop, batch *[]StepInvocation) {
	l.held = false

	for _, step := range l.runner.plan.steps {
		if l.halted() {
			return
		}

		d.collectStep(l, step, batch)
	}
}

// finish records the outcome of a finished nested run on the subworkflow step it ran for, and closes it: a
// closed run is never advanced or recorded again.
func (d *DispatchLoop) finish(l *runLoop, nested *mountedRun) {
	if nested.closed {
		d.internalError(fmt.Errorf("%w: %s", errRecordedTwice, nested.call.Path()))

		return
	}

	out := nested.loop.outcome()
	if out.fault != nil {
		d.internalError(out.fault)

		return
	}

	// A nested run failed under OnErrorStop with suspensions in it keeps its state and loop, so the run
	// lists them as cancelled.
	keep := false

	if out.err != nil {
		var fault error

		keep, fault = nested.loop.waiting()
		if fault != nil {
			d.internalError(fault)

			return
		}
	}

	nested.closed = true
	l.nested--
	l.dirty = true

	// A suspended nested run keeps its state on the record, and its suspensions are listed from the run.
	slot := &l.state.step(nested.step.id).Jobs[nested.index]

	if out.status == StatusSuspended {
		slot.Status, slot.Suspension = StatusSuspended, nil

		return
	}

	if !keep {
		nested.job.mounted = nil
	}

	result, err := subResult(nested.call, out.status, out.outputs, out.err)
	l.record(&jobDone{step: nested.step, job: nested.job, index: nested.index, result: result, err: err})

	if keep {
		slot.Nested = nested.loop.state
	}
}

// collectStep hands out a started step's undispatched invocations, mounting the nested runs of a step that
// runs a workflow.
func (d *DispatchLoop) collectStep(l *runLoop, step *plannedStep, batch *[]StepInvocation) {
	recorded := l.state.step(step.id)
	if !recorded.Started {
		return
	}

	jobs := l.jobs[step.id]

	for index := range jobs {
		if !d.collectJob(l, step, recorded, &jobs[index], index, batch) {
			return
		}
	}
}

// collectJob hands out or mounts job, the index-th of step, if it is ready, or marks l held when MaxParallel
// holds it back. Reports false once nothing more of the step can be collected: l stopped, or the step has
// an outcome.
func (d *DispatchLoop) collectJob(
	l *runLoop, step *plannedStep, recorded *stepState, job *runJob, index int, batch *[]StepInvocation,
) bool {
	if l.halted() || recorded.Status != "" || d.fault != nil {
		return false
	}

	if job.dispatched {
		return true
	}

	if recorded.Jobs[index].Nested != nil {
		d.remount(l, step, job, index)

		return true
	}

	if recorded.Jobs[index].Status != "" {
		return true
	}

	if !isStepContainer(step.run) && d.capacity() == 0 {
		l.held = true

		return true
	}

	inv, handedOut := d.dispatch(l, step, job, index)
	if handedOut {
		*batch = append(*batch, inv)
	}

	return true
}

// dispatch builds the call for job, the index-th invocation of step, and either hands it out or, for a step
// that runs a workflow, mounts its nested run. Reports whether it handed out an invocation.
func (d *DispatchLoop) dispatch(l *runLoop, step *plannedStep, job *runJob, index int) (StepInvocation, bool) {
	none := StepInvocation{path: nil, id: 0, fn: nil}

	call, err := l.newCall(job, step)
	if err != nil {
		l.fail(step, job, index, err)

		return none, false
	}

	if isStepContainer(step.run) {
		err = d.mount(
			l,
			&mountedRun{loop: nil, call: call, step: step, job: job, index: index, order: 0, closed: false},
		)
		if err != nil {
			l.fail(step, job, index, err)
		}

		return none, false
	}

	job.dispatched = true
	l.running++
	l.markBegun()

	d.inFlight++

	id := d.nextID
	d.nextID++
	d.completions[id] = func(result Result, err error) {
		l.running--
		l.record(&jobDone{step: step, job: job, index: index, result: result, err: err})
		l.markDirty()
	}

	inv := StepInvocation{
		path: call.Path(),
		id:   id,
		fn: func(ctx context.Context) (Result, error) {
			return step.handler.Execute(ctx, call)
		},
	}

	return inv, true
}

// fail records err as the outcome of job, the index-th invocation of step, which no handler ran.
func (l *runLoop) fail(step *plannedStep, job *runJob, index int, err error) {
	empty := Result{Status: "", Outputs: nil, Suspension: nil, Process: nil}
	l.record(&jobDone{step: step, job: job, index: index, result: empty, err: err})
	l.dirty = true
}

// mount starts the nested run of nested's subworkflow-step invocation under l. The new run is dirty, so the
// pass that mounted it advances it.
func (d *DispatchLoop) mount(l *runLoop, nested *mountedRun) error {
	child, err := d.nestedRunner(l.runner, nested.call)
	if err != nil {
		return err
	}

	nested.loop = child.newLoop(newRunState(child.initialInputs(nested.call.Inputs)))
	// Live from here on: every snapshot of l's state carries the nested run's progress.
	l.state.step(nested.step.id).Jobs[nested.index].Nested = nested.loop.state

	d.attach(l, nested)

	return nil
}

// remount mounts under l the nested run Resume restored for job, the index-th invocation of step, in place
// of starting a fresh one: no call is built for it, so the step is neither gated nor are its resources
// selected again.
func (d *DispatchLoop) remount(l *runLoop, step *plannedStep, job *runJob, index int) {
	key := nestedKey{step: step.id, index: index}

	nested, restored := l.restored[key]
	if !restored {
		d.internalError(fmt.Errorf("%w: %s", errNestedNotRestored, append(l.runner.path.clone(), StepAddress{
			StepID: step.id, ScatterIndex: job.index, Iteration: job.iteration,
		})))

		return
	}

	delete(l.restored, key)

	nested.job = job
	d.attach(l, nested)
}

// attach puts a built nested run under l, in mount order. The run is dirty, so the pass of l that attached
// it advances it.
func (d *DispatchLoop) attach(l *runLoop, nested *mountedRun) {
	nested.loop.parent, nested.loop.mount = l, nested
	nested.job.mounted = nested
	nested.order = l.mounts
	nested.job.dispatched = true
	l.mounts++
	l.nested++

	// Advanced later in the same pass of l: only l's own list needs it.
	nested.loop.dirty = true
	l.dirtyNested = append(l.dirtyNested, nested)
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

		err := loop.stopped()
		if err != nil {
			return err
		}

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
			completeReady(loop, done)
		}
	}
}

// completeReady completes every invocation that has already reported, without waiting, so one Pending
// follows a burst of completions.
func completeReady(loop *DispatchLoop, done <-chan invocationDone) {
	for {
		select {
		case finished := <-done:
			loop.Complete(finished.id, finished.result, finished.err)
		default:
			return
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

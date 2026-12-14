// Package cwlexec implements the CWL execution engine: scheduling, scatter expansion,
// conditional-skip propagation, and step handler dispatch.
//
// # Nested runs
//
// A step whose run is a workflow is run by the engine itself, never by a step handler: no handler can be
// registered for the Workflow class ([ErrWorkflowHandler]). Its nested run has a [Runner] of its own,
// built from the runner of the run it is nested in, at every depth: it dispatches through the same
// [Registry] and takes the same [Config], with the invocation's own directories, logger, container
// settings and output resolver, and with NoComputeChecksum set if either the parent or the call sets it.
// So a nested run sees the host's handlers, AllowRequirements, JSGlobals, JSTimeSource, OnError, EvalTimeout
// and MaxLoopIterations without the host doing anything. [WithSubworkflows], on the context given to
// [Runner.Run] or [Runner.Resume], overrides the registry or the config for nested runs, each independently;
// a nil one stays inherited. A workflow that invokes itself, directly or through others, fails with
// [ErrSubworkflowCycle].
//
// One dispatch loop drives a whole Run or Resume call, nested runs included. The loop starts a nested run
// in place of its subworkflow step and hands out that run's invocations with the others, so every
// [StepInvocation] runs a handler and none waits on another; once the nested run is finished (nothing of it
// in flight, nothing nested in it still running, nothing ready held back by MaxParallel), its outcome is
// recorded on the subworkflow step. Pending advances only the runs that changed since its last call. Once
// the Run or Resume context is canceled it hands out nothing more and the run ends with the context's
// error, under ExecuteFunc too. [Config.ExecuteFunc] is therefore called once
// per Run or Resume, and the top-level runner's MaxParallel caps the invocations in flight across every
// level; ExecuteFunc and MaxParallel in a nested run's config have no effect. Within one call of
// [DispatchLoop.Pending], each level's ready invocations come in plan order, before those of the nested runs
// it started, which follow in the order they were started.
//
// Every invocation has an address. Within one run, [StepCall.StepID], [StepCall.ScatterIndex] and
// [StepCall.Iteration] identify it ([StepCall.Address]); [StepCall.Parent] is the chain of
// subworkflow-step invocations it runs inside, outermost first, and [StepCall.Path] the whole chain,
// unique across a run and every run nested in it. A [StepPath]'s JSON form is normative; its string
// form, such as "batch[2,0]/refine#3/review", is for keys and display and round-trips through
// [ParseStepPath].
//
// [StepInvocation.Path] names each invocation; [StepInvocation.ID] is unique within one Run or Resume call.
//
// # Suspending and resuming nested runs
//
// A step inside a nested run suspends like any other, and the run lists it itself in
// [RunResult.Suspensions], with its handler's own Token and Payload and the chain of subworkflow-step
// invocations above it in [Suspension.Parent]; [Suspension.Path] is its full address. The list is in
// document order, depth first: the run's steps in plan order, each step's invocations in scatter order, and
// in place of an invocation that runs a nested run, that run's suspensions by the same rule. It depends on
// the documents and the state only, so a host that replays gets the same list every time. The address of a
// listed suspension is always the engine's, whatever the handler put in its Suspension.
//
// [Suspension.Resumed] builds the [ResumedStep] that answers a suspension, and [Runner.Resume] routes it by
// its Parent to the nested run it belongs to, at any depth, through scatter shards and loop iterations. Any
// subset of the listed suspensions may be answered in one call, in any order; the others are listed again
// with the same addresses. Every answer, and the state of every nested run, is checked before anything
// runs: on an error, such as [ErrNoSuspension] for an address that matches no suspended invocation, or
// [ErrStateMismatch] for a state that records a step its workflow does not have, Resume returns the state
// it was given. An answer addressed to a suspended subworkflow step itself must set
// [ResumedStep.ReplaceNested]: it gives that step its outcome and discards its nested run. Without it, such
// an address, typically one that lost a segment, is rejected rather than taken as a replacement.
//
// Every suspension a handler creates is answered, listed in the next result's Suspensions, or listed in
// some result's [RunResult.Canceled]. The one exception is by request: an answer with ReplaceNested
// discards the nested run it replaces, and the suspensions in it, without listing them. What a failure does
// to the other suspensions depends on [Config.OnError], which is the top-level runner's for the whole run
// (a nested Config from [WithSubworkflows] cannot change it), the same for documents with and without
// subworkflows:
//
//   - [OnErrorStop], the default, fails fast. The first failure, at any depth, fails its step at once,
//     whatever else that step's invocations are doing, then every enclosing subworkflow step and the run.
//     The run reports the failure, never [StatusSuspended], and lists in [RunResult.Canceled] every
//     invocation still suspended anywhere in it, those that suspended later in the same call included, in
//     the order Suspensions uses. A host closes those pauses. A run canceled after a failure lists them
//     too. Such a state cannot be resumed: [Runner.Resume] fails with [ErrRunStopped], returns it
//     unchanged, and lists its open suspensions in Canceled again.
//   - [OnErrorContinue] waits. A run, top-level or nested, is suspended while any invocation in it is
//     suspended, whatever else in it failed, and lists them; once every one is answered, its failure is
//     its outcome: the run's error, or the subworkflow step's.
//
// Listing and waiting are read from the state's structure: an invocation holding a nested state is looked
// into whatever its own status, so no suspension is hidden at any depth. Under either policy, whether and
// how a run fails does not depend on the order its suspensions are answered in, or on how the answers are
// grouped into calls.
//
// A nested run's state is recorded in [RunState] on the invocation it runs for, from the moment the run
// starts until the invocation has an outcome (and after it, under OnErrorStop, when a failure cut it off
// with suspensions in it). So the state of a canceled or interrupted run carries the progress of its
// nested runs too, and resuming it does not run their finished steps again; nor does resuming a failed
// state under OnErrorContinue. Resume rebuilds every
// nested run the state records and continues them in the same dispatch loop as the rest of the run; a
// nested run with no answer suspends again at once, with no handler called. The subworkflow step a nested
// run belongs to is not admitted again: its when, valueFrom and resource expressions are not re-evaluated.
//
// # Job-order requirements
//
// [ParseJobOrder] and [LoadJobOrder] merge the input object's cwl:requirements into the process's own.
// They are decoded with the loader that decoded the process ([cwlcore.Process.Loader]), so they see the
// extensions the process document did. A cwltool:Loop there is always rejected: as misplaced by a loader
// with [cwlcore.Loop], as not enabled by one without it.
//
// # Loops
//
// A step carrying [cwlcore.WorkflowStep.Loop] (the cwltool:Loop extension, decoded when a document is
// loaded by a [cwlcore.Loader] with [cwlcore.Loop]) runs its process repeatedly. Its inputs are resolved once,
// step-level valueFrom included, and loopWhen is evaluated against them before every iteration. After
// an iteration succeeds, each loop entry sets its input for the next one from the step's own outputs
// (loopSource, merged with linkMerge, filtered with pickValue, replaced by its default when null),
// then through its valueFrom, which sees the previous iteration's inputs. Inputs without an entry keep
// their value. A loop whose condition is false before the first iteration is skipped, publishing null
// per output ([cwlcore.LoopLastIteration]) or an empty array per output ([cwlcore.LoopAllIterations]).
// A loop with no entries runs as a step conditional on loopWhen, as in cwltool: once, or skipped.
// The run process's defaults fill null inputs only in the copy handed to an iteration's invocation;
// loopWhen and loop valueFrom see the nulls. Iterations run one at a time, and a failing iteration fails
// the step. [Config.MaxLoopIterations] caps the iteration count; a loop that reaches it fails with
// [ErrLoopLimit].
//
// Two differences from cwltool are deliberate. A loop entry must name an input in the step's in list
// ([cwlcore.CheckStepLoop]); cwltool also accepts an entry for a run-process input the step does not
// list. And a step input's loadContents and loadListing apply to every iteration's value, as they do to
// the first; cwltool applies them to the first iteration only, so a document whose loopWhen reads
// inputs.f.contents on a later iteration runs here and fails there.
//
// Each iteration is its own invocation, identified by [StepCall.StepID], [StepCall.ScatterIndex] and
// [StepCall.Iteration] (1-based; 0 for every step that is not a loop), and dispatched through the same
// path as any other: a step handler, or a [DispatchLoop] under [Config.ExecuteFunc]. It gets output and
// scratch directories of its own. A host that keys records by invocation must include the iteration.
//
// An iteration may suspend. The [Suspension] carries its Iteration, and the [ResumedStep] that answers
// it must carry the same one; [Runner.Resume] rejects any other with [ErrNoSuspension]. The injected
// outcome advances the loop exactly as the handler's own result would have. [RunState] records the
// iteration in flight with the input object it runs with, so a resumed or interrupted run continues it
// with the same inputs and evaluates no expression twice. When a loop step runs a workflow, each iteration
// is a nested run of its own: a step suspended in it is listed under the iteration, as "refine#2/review",
// answered by that path, and the loop continues once the iteration's nested run ends. An answer for an
// iteration the loop has moved past is rejected with [ErrNoSuspension].
package cwlexec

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
// the Run or Resume context is cancelled it hands out nothing more and the run ends with the context's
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
// When a nested run suspends, its subworkflow step suspends with [SubworkflowTag], carrying the nested
// run's state in the payload (see [DecodeSubworkflowSuspension]).
//
// # Loops
//
// A step carrying [cwlcore.WorkflowStep.Loop] (the cwltool:Loop extension, decoded when a document is
// loaded with [cwlcore.WithLoopExtension]) runs its process repeatedly. Its inputs are resolved once,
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
// with the same inputs and evaluates no expression twice. When the subworkflow a loop step runs
// suspends, the step suspends with [SubworkflowTag] like any subworkflow step, with the iteration set;
// the host resumes the nested run and injects its outputs for that iteration.
package cwlexec

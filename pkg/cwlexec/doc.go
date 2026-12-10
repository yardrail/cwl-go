// Package cwlexec implements the CWL execution engine: scheduling, scatter expansion,
// conditional-skip propagation, and step handler dispatch.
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

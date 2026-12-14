package cwlexec

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// ErrNoProcess reports a [NewRunner] call with no process to run.
var ErrNoProcess = errors.New("no process to run")

// OnError says what a run does when a step fails. The default, the zero value, is [OnErrorStop]. A run has
// one policy, its top-level runner's: nested runs follow it whatever a [WithSubworkflows] config says. A run
// must be resumed under the policy it was started with; switching policy between calls is not supported.
type OnError string

const (
	// OnErrorStop fails fast, and is the default. On the first failure, at any depth, the step it happens
	// in fails at once, even beside invocations still suspended or in flight, and so does every enclosing
	// step and the run: nothing new is scheduled, work already handed out runs to the end, and the run
	// reports the failure as soon as it returns, never [StatusSuspended]. Every invocation still suspended
	// anywhere in the run is listed in [RunResult.Canceled]. A state that records a failure cannot be
	// resumed: [Runner.Resume] fails with [ErrRunStopped].
	OnErrorStop OnError = ""
	// OnErrorContinue runs independent branches despite failures, and waits: a run with a suspended
	// invocation, at any depth, is [StatusSuspended], listing it, whatever else in it failed, until every
	// one is answered; then it reports the failure. Nothing is ever canceled.
	OnErrorContinue OnError = "continue"
)

// Config holds runtime settings not expressed in the CWL document.
// The zero value is usable: unbounded parallelism, no resource ceiling, OnErrorStop.
type Config struct {
	// Logger receives execution diagnostics. Nil means [slog.Default].
	Logger *slog.Logger
	// SelectResources resolves resource requests. Nil means [DefaultSelectResources].
	SelectResources func(request ResourceRequest, budget ResourceBudget) (Resources, error)
	// AllowRequirements names extension requirement classes to allow.
	AllowRequirements map[string]bool
	// OutDir is the base for invocation output directories.
	OutDir string
	// TmpDirPrefix is the base for invocation scratch directories.
	TmpDirPrefix      string
	OnError           OnError
	ContainerExecutor ContainerExecutor // Nil means containers unsupported.
	// OutputResolver reads every File and Directory value the run touches. Nil reads nothing: each read
	// fails with ErrFileAccessDenied. LocalResolver reads the local file system.
	OutputResolver OutputResolver
	Containers     ContainerPolicy
	Resources      ResourceBudget // Machine capacity ceiling for resource selection.
	EvalTimeout    time.Duration  // Per-expression timeout; zero means default.
	// JSGlobals are host values and Go functions defined in every JavaScript expression.
	JSGlobals map[string]any
	// JSTimeSource is the clock behind JavaScript Date. Nil means the system clock.
	JSTimeSource func() time.Time
	// MaxParallel caps the invocations in flight across the whole run, nested runs included; 0 = unbounded.
	// Only the top-level runner's value applies.
	MaxParallel         int
	LenientRequirements bool // Bypass unknown-requirement gate.
	// NoComputeChecksum stops the runner reading a step's output files to hash them: File.checksum is
	// left unset (it is optional in CWL) and File.size comes from the file's metadata, one Stat or the
	// listing that found it. This covers globbed outputs, secondaryFiles, loadListing listings (on step
	// inputs and on the run's own Directory outputs) and cwl.output.json. Files are still read for
	// loadContents, but only as far as File.contents allows (64 KiB). The default hashes every output
	// file, which on a remote [OutputResolver] means downloading it. Subworkflows inherit it.
	//
	// What it leaves as it was: a File literal built in an expression keeps the checksum of its
	// in-memory contents; a cwl.output.json entry's own checksum and size are kept as written, where
	// the default re-measures a size; and a job order, which is read from the host before the run and
	// not under this Config, has its Files hashed when it is loaded. See [WithNoComputeChecksum].
	NoComputeChecksum bool
	// ExecuteFunc replaces the default goroutine-based execution loop. When
	// nil, the runner uses goroutines and Go channels. The function must
	// call loop.Pending() to get ready work, run each invocation, and feed
	// results back via loop.Complete(). It returns when there is no more
	// work (loop.Pending() returns nil and loop.InFlight() == 0) or on error.
	// It is called once per Run or Resume, nested runs included (also those a
	// Resume continues from the state), and is only handed invocations that
	// run a step handler: steps that run a workflow are run by the loop itself. Only the top-level runner's value applies.
	// Once the Run or Resume context is canceled, Pending hands out nothing
	// more, and the run ends with the context's error when ExecuteFunc returns.
	// Likewise once the loop finds a broken internal invariant: the run then
	// ends with an error wrapping [ErrInternal]. Neither ever panics.
	ExecuteFunc func(loop *DispatchLoop) error
	// MaxLoopIterations caps how many iterations one loop step may run before it fails with [ErrLoopLimit].
	// Zero means [DefaultMaxLoopIterations]; negative means no cap. It applies to each loop step on its own,
	// at every depth: a nested run (a subworkflow) inherits it, with the rest of this Config, from the
	// runner that started it, unless [WithSubworkflows] gives nested runs a different Config.
	MaxLoopIterations int
}

// ResumedStep supplies the outcome of a previously suspended invocation. Build it with
// [Suspension.Resumed], which copies the whole address.
type ResumedStep struct {
	Outputs      map[string]any // Used when Status is StatusSuccess.
	StepID       string
	Status       Status
	ScatterIndex []int // Empty for unscattered steps.
	// Iteration must equal the suspended invocation's [Suspension.Iteration]: 0 unless the step is a loop.
	Iteration int
	// Parent addresses an invocation inside nested runs, outermost first, as [Suspension.Parent] does. Every
	// segment must name exactly, scatter index and iteration included, a subworkflow-step invocation whose
	// nested run has no outcome yet. Empty addresses a step of the run itself. Aimed at a suspended
	// subworkflow step, a ResumedStep must set ReplaceNested.
	Parent StepPath
	// ReplaceNested must be set, and may only be set, to answer a subworkflow-step invocation that holds a
	// nested run: the answer becomes the invocation's outcome and the nested run is discarded, with any
	// suspensions still open in it, which are not listed anywhere.
	ReplaceNested bool
}

// Path is the resumed invocation's full address: Parent followed by its own step, scatter index and
// iteration. The result shares no memory with the resumed step.
func (r *ResumedStep) Path() StepPath {
	return append(r.Parent.clone(), StepAddress{
		StepID: r.StepID, ScatterIndex: slices.Clone(r.ScatterIndex), Iteration: r.Iteration,
	})
}

// RunResult is the terminal or suspended outcome of a run.
type RunResult struct {
	Outputs map[string]any // Populated only on StatusSuccess.
	Status  Status
	// Suspensions are the suspended invocations, non-empty iff Status is StatusSuspended. Under
	// OnErrorContinue a run with a suspended invocation is suspended even if a step in it failed, and the
	// failure is reported once nothing is suspended; under OnErrorStop a failure ends the run at once and
	// its suspensions are listed in Canceled instead (see [OnError]). Nested runs are listed as their own
	// suspended invocations, never as the subworkflow step they run for. The order is
	// document order, depth first: the run's steps in plan order; within a step, its invocations in scatter
	// order; where an invocation runs a nested run, that run's suspensions, by the same rule. It depends on
	// the documents and the state only, never on the order work completed in, and does not change between
	// releases.
	Suspensions []Suspension
	// Canceled are the suspended invocations a failure under OnErrorStop canceled: every invocation still
	// suspended anywhere in the run when it failed, at any depth, including those that suspended in the
	// same Run or Resume after the failure, in the same order as Suspensions. A host uses this to close the
	// pauses it opened. It is also set when a run with a failure recorded is canceled or interrupted, and
	// on a Resume refused with [ErrRunStopped], from the state alone. Empty unless the run failed under
	// OnErrorStop. See the package doc for what is guaranteed.
	Canceled []Suspension
	// State is the run's progress, to persist and hand back to [Runner.Resume]. It carries the progress of
	// every nested run that has no outcome yet, also when the run failed or was canceled. Resuming a
	// canceled or interrupted run, or a failed one under OnErrorContinue, does not run their finished steps
	// again; under OnErrorStop a state that records a failure cannot be resumed ([ErrRunStopped]).
	State RunState
}

// Runner executes a CWL process. Stateless between runs.
type Runner struct {
	plan     *plan
	registry *Registry
	cfg      *Config

	// ancestors are the workflows enclosing this runner's runs, outermost first, for cycle detection. Nil
	// for a runner a host built; set on the runner of a nested run.
	ancestors []cwlcore.StepContainer
	// path is the address of the subworkflow-step invocation this runner's runs are nested under: the
	// [StepCall.Parent] of every call they dispatch. Nil for a runner a host built.
	path StepPath
}

// NewRunner creates a runner, eagerly analyzing the process. Fails fast on unresolvable
// references, missing handlers, or unsupported requirements. A nil cfg uses zero [Config].
func NewRunner(ctx context.Context, process cwlcore.Process, registry *Registry, cfg *Config) (*Runner, error) {
	if process == nil {
		return nil, ErrNoProcess
	}

	settings := Config{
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
	if cfg != nil {
		settings = *cfg
	}

	analyzed, err := newPlan(ctx, process, &settings)
	if err != nil {
		return nil, err
	}

	runner := &Runner{plan: analyzed, registry: registry, cfg: &settings, ancestors: nil, path: nil}

	err = runner.bindHandlers()
	if err != nil {
		return nil, err
	}

	return runner, nil
}

// Run executes the process to completion, suspension, or failure.
// Canceling ctx aborts; error is non-nil unless the run succeeded or suspended.
//
// A broken internal invariant fails the call with an error wrapping [ErrInternal] and the state the run
// started from; the engine never panics on one.
func (r *Runner) Run(ctx context.Context, inputs map[string]any) (RunResult, error) {
	state := newRunState(r.initialInputs(inputs))

	return r.drive(ctx, r.newLoop(state), state.clone())
}

// Resume continues a run from state with the supplied outcomes. May itself return suspended. The runner
// must have the [OnError] policy the run was started with: switching policy between calls is not supported.
//
// Each [ResumedStep] is routed by its Parent to the run it addresses, at any depth, and applied as though
// the suspended invocation's handler had just returned it; they may come in any order, and any subset of
// the listed suspensions may be answered. The rest stay listed, with the same addresses, unless an answer
// fails the run: under OnErrorContinue the run stays suspended while anything in it is, and under
// OnErrorStop it fails at once, listing the rest in RunResult.Canceled (see [OnError]). Every answer and
// every nested state in state are checked before anything runs: an address that matches no suspended invocation
// fails with [ErrNoSuspension]; a state, nested or not, that no longer matches its workflow, records a step
// it does not have, or holds a null step record, fails with [ErrStateMismatch]; under OnErrorStop, a state
// that records a failure fails with [ErrRunStopped]; and on any such error
// RunResult.State is state itself, unchanged. A ResumedStep aimed at a suspended subworkflow step itself
// must set ReplaceNested; it gives that step its outcome and discards its nested run.
//
// Every nested run state records is continued in the same dispatch loop as the rest of the run, without
// re-evaluating its subworkflow step's when, valueFrom or resource expressions: a nested run that was
// answered goes on, one that was not suspends again with the same suspensions. With no resumed steps,
// Resume continues a run that was interrupted (canceled, or failed under an executor error) where it
// stopped, and on a suspended state returns the same suspensions and the same state.
//
// A broken internal invariant fails the call with an error wrapping [ErrInternal], naming the step path,
// and the state it was given; the engine never panics on one.
func (r *Runner) Resume(ctx context.Context, state RunState, resumed []ResumedStep) (RunResult, error) {
	loop, err := r.restoreRun(ctx, state, resumed)
	if err != nil {
		var canceled []Suspension

		if loop != nil {
			var listErr error

			canceled, listErr = loop.suspensions()
			if listErr != nil {
				canceled, err = nil, listErr
			}
		}

		return RunResult{
			Status: StatusPermanentFail, Outputs: nil, Suspensions: nil, Canceled: canceled, State: state,
		}, err
	}

	return r.drive(ctx, loop, state)
}

// drive runs loop to its end. On a broken internal invariant it fails with the [ErrInternal] error and
// given, the state the call started from, so no half-applied state leaves the call.
func (r *Runner) drive(ctx context.Context, loop *runLoop, given RunState) (RunResult, error) {
	result, err := loop.run(ctx)
	if loop.fault != nil {
		return RunResult{Status: StatusPermanentFail, Outputs: nil, Suspensions: nil, Canceled: nil, State: given}, err
	}

	return result, err
}

// bindHandlers resolves each step's handler eagerly, failing fast on missing handlers. A step that runs a
// workflow takes none: the dispatch loop runs its nested run. No step that runs a workflow, at any depth,
// may be of a class the registry has a handler for.
func (r *Runner) bindHandlers() error {
	visited := make(map[cwlcore.StepContainer]bool)

	for _, step := range r.plan.steps {
		if sc, nested := step.run.(cwlcore.StepContainer); nested {
			err := r.refuseWorkflowHandlers(step.id, step.class, sc, visited)
			if err != nil {
				return err
			}

			continue
		}

		handler, found := r.registry.Handler(step.class)
		if !found {
			return fmt.Errorf("%w: step %q has class %q", ErrNoHandler, step.id, step.class)
		}

		step.handler = handler
	}

	return nil
}

// refuseWorkflowHandlers fails with [ErrWorkflowHandler] if the registry has a handler for class, the class
// of sc, which step runs, or for the class of any workflow sc runs, at any depth. visited stops a cycle.
func (r *Runner) refuseWorkflowHandlers(
	step string, class Class, sc cwlcore.StepContainer, visited map[cwlcore.StepContainer]bool,
) error {
	if _, found := r.registry.Handler(class); found {
		return fmt.Errorf(
			"%w: step %q runs a workflow of class %q, which has a handler",
			ErrWorkflowHandler,
			step,
			class,
		)
	}

	if visited[sc] {
		return nil
	}

	visited[sc] = true

	steps := sc.WorkflowSteps()

	for index := range steps {
		inner, isWorkflow := steps[index].Run.Process.(cwlcore.StepContainer)
		if !isWorkflow {
			continue
		}

		err := r.refuseWorkflowHandlers(ShortName(steps[index].ID), Class(inner.Class()), inner, visited)
		if err != nil {
			return err
		}
	}

	return nil
}

// initialInputs merges the job order with declared defaults.
func (r *Runner) initialInputs(inputs map[string]any) map[string]any {
	object := make(map[string]any, len(inputs)+len(r.plan.inputs))

	maps.Copy(object, inputs)

	for index := range r.plan.inputs {
		decl := &r.plan.inputs[index]
		if _, supplied := object[decl.Name]; !supplied && decl.Default != nil {
			object[decl.Name] = decl.Default
		}
	}

	return object
}

// selectResources applies the configured selector, or the default one.
func (c *Config) selectResources(request ResourceRequest) (Resources, error) {
	if c.SelectResources == nil {
		return DefaultSelectResources(request, c.Resources)
	}

	return c.SelectResources(request, c.Resources)
}

// checksums says whether reading the runner's output files hashes them; see [Config.NoComputeChecksum].
func (c *Config) checksums() outChecksums {
	if c.NoComputeChecksum {
		return outSkipChecksums
	}

	return outComputeChecksums
}

// evalOptions renders the configuration's expression settings as evaluator options.
func (c *Config) evalOptions() []cwlcore.EvalOption {
	var opts []cwlcore.EvalOption

	if c.EvalTimeout > 0 {
		opts = append(opts, cwlcore.WithTimeout(c.EvalTimeout))
	}

	if c.JSGlobals != nil {
		opts = append(opts, cwlcore.WithGlobals(c.JSGlobals))
	}

	if c.JSTimeSource != nil {
		opts = append(opts, cwlcore.WithTimeSource(c.JSTimeSource))
	}

	return opts
}

// checkOptions renders the configuration's unknown-requirement policy as check options.
func (c *Config) checkOptions() []cwlcore.CheckOption {
	if !c.LenientRequirements {
		return nil
	}

	return []cwlcore.CheckOption{cwlcore.WithLenient()}
}

// iterationDirPrefix marks the loop iteration in an invocation's directory name.
const iterationDirPrefix = "iteration"

// stepDirs is the pair of directories allocated to one invocation.
type stepDirs struct {
	OutDir string
	TmpDir string
}

// dirsFor returns deterministic output and scratch directory paths for an invocation.
func (c *Config) dirsFor(step string, index []int, iteration int) stepDirs {
	name := invocationName(step, index, iteration)

	return stepDirs{OutDir: joinBase(c.OutDir, name), TmpDir: joinBase(c.TmpDirPrefix, name)}
}

// invocationName renders a directory name from step ID, scatter coordinates and loop iteration, so no two
// invocations of one run share a directory.
func invocationName(step string, index []int, iteration int) string {
	parts := make([]string, 0, len(index)+1)
	parts = append(parts, step)

	for _, coordinate := range index {
		parts = append(parts, strconv.Itoa(coordinate))
	}

	if iteration > 0 {
		parts = append(parts, iterationDirPrefix+strconv.Itoa(iteration))
	}

	return strings.Join(parts, "_")
}

// joinBase appends name to a configured base directory, leaving an unset base unset.
func joinBase(base, name string) string {
	if base == "" {
		return ""
	}

	return filepath.Join(base, sanitizePathSegment(name))
}

// sanitizePathSegment makes a step ID safe for use as a single path segment.
func sanitizePathSegment(name string) string {
	replaced := strings.Map(func(r rune) rune {
		if r == filepath.Separator || r == '/' || r == '\\' || r == 0 {
			return '_'
		}

		return r
	}, name)

	if replaced == "" || replaced == "." || replaced == ".." {
		return "_"
	}

	return replaced
}

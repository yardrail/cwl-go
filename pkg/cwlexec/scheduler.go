package cwlexec

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// ErrNoProcess reports a [NewRunner] call with no process to run.
var ErrNoProcess = errors.New("no process to run")

// OnError says what a run does when a step fails.
type OnError string

const (
	// OnErrorStop stops scheduling new work on first failure. Zero value / default.
	OnErrorStop OnError = ""
	// OnErrorContinue runs independent branches despite failures.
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
	OutputResolver    OutputResolver    // Nil means local filesystem.
	Containers        ContainerPolicy
	Resources         ResourceBudget // Machine capacity ceiling for resource selection.
	EvalTimeout       time.Duration  // Per-expression timeout; zero means default.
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
	// It is called once per Run or Resume, nested runs included, and is only
	// handed invocations that run a step handler: steps that run a workflow
	// are run by the loop itself. Only the top-level runner's value applies.
	// Once the Run or Resume context is cancelled, Pending hands out nothing
	// more, and the run ends with the context's error when ExecuteFunc returns.
	ExecuteFunc func(loop *DispatchLoop) error
	// MaxLoopIterations caps how many iterations one loop step may run before it fails with [ErrLoopLimit].
	// Zero means [DefaultMaxLoopIterations]; negative means no cap. It applies to each loop step on its own,
	// at every depth: a nested run (a subworkflow) inherits it, with the rest of this Config, from the
	// runner that started it, unless [WithSubworkflows] gives nested runs a different Config.
	MaxLoopIterations int
}

// ResumedStep supplies the outcome of a previously suspended invocation.
type ResumedStep struct {
	Outputs      map[string]any // Used when Status is StatusSuccess.
	StepID       string
	Status       Status
	ScatterIndex []int // Empty for unscattered steps.
	// Iteration must equal the suspended invocation's [Suspension.Iteration]: 0 unless the step is a loop.
	Iteration int
}

// RunResult is the terminal or suspended outcome of a run.
type RunResult struct {
	Outputs     map[string]any // Populated only on StatusSuccess.
	Status      Status
	Suspensions []Suspension // Non-empty iff StatusSuspended.
	State       RunState     // Persist and hand back to [Runner.Resume].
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

	analysed, err := newPlan(ctx, process, &settings)
	if err != nil {
		return nil, err
	}

	runner := &Runner{plan: analysed, registry: registry, cfg: &settings, ancestors: nil, path: nil}

	err = runner.bindHandlers()
	if err != nil {
		return nil, err
	}

	return runner, nil
}

// Run executes the process to completion, suspension, or failure.
// Cancelling ctx aborts; error is non-nil unless the run succeeded or suspended.
func (r *Runner) Run(ctx context.Context, inputs map[string]any) (RunResult, error) {
	return r.newLoop(newRunState(r.initialInputs(inputs))).run(ctx)
}

// Resume continues a suspended run with the supplied outcomes. May itself return suspended.
func (r *Runner) Resume(ctx context.Context, state RunState, resumed []ResumedStep) (RunResult, error) {
	restored, err := state.rehydrate()
	if err != nil {
		return RunResult{Status: StatusPermanentFail, Outputs: nil, Suspensions: nil, State: state}, err
	}

	loop := r.newLoop(restored)

	err = loop.inject(resumed)
	if err == nil {
		err = loop.rehydrateSteps()
	}

	if err != nil {
		return RunResult{Status: StatusPermanentFail, Outputs: nil, Suspensions: nil, State: loop.state.clone()}, err
	}

	return loop.run(ctx)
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

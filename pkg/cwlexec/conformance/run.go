package conformance

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
	"github.com/yardrail/cwl-go/pkg/cwlexec"
	"github.com/yardrail/cwl-go/pkg/salad"
)

// emptyJobName is the synthetic file name for tests with no job file.
const emptyJobName = "-"

// emptyJobOrder is the input object a test that names no job file runs against.
const emptyJobOrder = "{}"

// errRun reports a run that neither succeeded nor explained why it did not.
var errRun = errors.New("the run did not succeed")

// invocation is one conformance entry resolved onto the filesystem.
type invocation struct {
	process string // CWL document path
	job     string // job order path, or empty
	outDir  string // per-test output directory
	baseDir string // base for relative references
	// enableExt accepts the extensions the engine implements (cwltool:Loop).
	enableExt bool
}

// loader builds the loader for the run's document: strict, reading file:// and http(s)://, with
// cwltool:Loop when enableExt is set.
func (run *invocation) loader() (*cwlcore.Loader, error) {
	opts := []cwlcore.LoaderOption{cwlcore.Strict(true), cwlcore.WithFetcher(salad.NewDefaultFetcher())}
	if run.enableExt {
		opts = append(opts, cwlcore.WithExtensions(cwlcore.Loop()))
	}

	return cwlcore.NewLoader(opts...)
}

// produce loads and runs one conformance entry, returning the output object.
func produce(ctx context.Context, run *invocation) (map[string]any, error) {
	loader, err := run.loader()
	if err != nil {
		return nil, err
	}

	process, err := loader.LoadFile(ctx, run.process)
	if err != nil {
		return nil, unsupportedVersion(run.process, err)
	}

	err = checkCWLVersion(run.process, cmp.Or(declaredVersion(run.process), process.Base().CWLVersion))
	if err != nil {
		return nil, err
	}

	inputs, err := jobOrder(ctx, run, process)
	if err != nil {
		return nil, err
	}

	return execute(ctx, process, inputs, run.outDir)
}

// jobOrder builds the input object for the run.
func jobOrder(ctx context.Context, run *invocation, process cwlcore.Process) (map[string]any, error) {
	files := cwlexec.WithJobFiles(cwlexec.LocalResolver())

	if run.job != "" {
		job, err := filepath.Abs(run.job)
		if err != nil {
			return nil, err
		}

		return cwlexec.LoadJobOrder(ctx, job, process, files)
	}

	return cwlexec.ParseJobOrder(
		ctx, filepath.Join(run.baseDir, emptyJobName), []byte(emptyJobOrder), process, files,
	)
}

// execute runs the process and returns the output object or an error.
func execute(
	ctx context.Context,
	process cwlcore.Process,
	inputs map[string]any,
	outDir string,
) (map[string]any, error) {
	settings := &cwlexec.Config{
		Logger:            slog.New(slog.DiscardHandler),
		SelectResources:   nil,
		AllowRequirements: nil,
		OutDir:            outDir,
		TmpDirPrefix:      "",
		OnError:           "",
		ContainerExecutor: cwlexec.NewDockerCLIExecutor(),
		OutputResolver:    cwlexec.LocalResolver(),
		Containers: cwlexec.ContainerPolicy{
			Disabled:    false,
			NoMatchUser: false,
			NoReadOnly:  false,
			Keep:        false,
			NoBindMount: false,
		},
		Resources:           cwlexec.ResourceBudget{Cores: 0, RAMMiB: 0, TmpDirMiB: 0, OutDirMiB: 0},
		EvalTimeout:         0,
		MaxParallel:         0,
		LenientRequirements: false,
		NoComputeChecksum:   false,
		JSGlobals:           nil,
		JSTimeSource:        nil,
		ExecuteFunc:         nil,
		MaxLoopIterations:   0,
	}
	registry := cwlexec.NewRegistry()

	runner, err := cwlexec.NewRunner(ctx, process, registry, settings)
	if err != nil {
		return nil, err
	}

	result, err := runner.Run(ctx, inputs)
	if err != nil {
		return nil, err
	}

	return outputsFromResult(&result)
}

// outputsFromResult extracts the output object from a run result.
func outputsFromResult(result *cwlexec.RunResult) (map[string]any, error) {
	if result.Status != cwlexec.StatusSuccess {
		return nil, fmt.Errorf("%w: it ended with status %q and no explanation", errRun, result.Status)
	}

	return result.Outputs, nil
}

// outputObject renders outputs in the CWL wire shape via [cwlcore.ToExpressionValue].
func outputObject(outputs map[string]any) map[string]any {
	object := make(map[string]any, len(outputs))

	for name, value := range outputs {
		// Emit null explicitly; a missing key is not the same as null.
		if value == nil {
			object[name] = nil

			continue
		}

		object[name] = cwlcore.ToExpressionValue(value)
	}

	return object
}

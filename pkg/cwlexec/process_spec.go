package cwlexec

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// The process a CommandLineTool invocation runs, and the requirements that shape it. Running it on this
// host is clt_exec.go.

// Errors reported while running a tool's process. Use [errors.Is] to test.
var (
	// ErrEmptyCommand reports an empty argv.
	ErrEmptyCommand = errors.New("command line is empty")
	// ErrToolTimeLimit reports a tool killed for exceeding its time limit.
	ErrToolTimeLimit = errors.New("tool exceeded its ToolTimeLimit")
	// ErrTimeLimitValue reports a timelimit that is not a non-negative number.
	ErrTimeLimitValue = errors.New("ToolTimeLimit timelimit is not a non-negative number of seconds")
)

// Spec-defined environment variables for a tool's process.
const (
	envHome   = "HOME"
	envTmpDir = "TMPDIR"
	envPath   = "PATH"
)

// shellPath is the POSIX shell used for ShellCommandRequirement.
const shellPath = "/bin/sh"

// ProcessSpec is the resolved process to run for a CommandLineTool invocation.
type ProcessSpec struct {
	Command *CommandLine  // argv and shell flag
	Dir     string        // working directory (output directory)
	Stdin   string        // file for stdin, or "" for none
	Stdout  string        // file for stdout, or "" to discard
	Stderr  string        // file for stderr, or "" to discard
	Env     []string      // complete environment as KEY=VALUE strings
	Timeout time.Duration // wall-clock limit; zero means unlimited
}

// argv renders the command line as the argument vector to spawn.
func (s *ProcessSpec) argv() []string {
	if s.Command == nil {
		return nil
	}

	if s.Command.Shell {
		return []string{shellPath, "-c", s.Command.ShellCommand()}
	}

	return s.Command.Argv()
}

// ToolEnvironment builds a clean environment per the CWL spec: HOME, TMPDIR, PATH, plus EnvVarRequirement.
func ToolEnvironment(scope *cwlcore.RequirementScope, inputs map[string]any,
	eval *cwlcore.Evaluator, rt cwlcore.RuntimeContext,
) ([]string, error) {
	env := map[string]string{
		envHome:   rt.Outdir,
		envTmpDir: rt.Tmpdir,
		envPath:   hostPath(),
	}

	err := applyEnvVars(env, scope, inputs, eval, rt)
	if err != nil {
		return nil, err
	}

	rendered := make([]string, 0, len(env))
	for name, value := range env {
		rendered = append(rendered, name+"="+value)
	}

	slices.Sort(rendered)

	return rendered, nil
}

// applyEnvVars adds variables from an EnvVarRequirement, evaluating expression values.
func applyEnvVars(env map[string]string, scope *cwlcore.RequirementScope, inputs map[string]any,
	eval *cwlcore.Evaluator, rt cwlcore.RuntimeContext,
) error {
	declared, found := envVarRequirement(scope)
	if !found {
		return nil
	}

	symbols := &cwlcore.EvalContext{Inputs: outExpressionObject(inputs), Self: nil, Runtime: rt}

	for index := range declared.EnvDef {
		definition := &declared.EnvDef[index]

		value, err := eval.EvalString(string(definition.EnvValue), symbols)
		if err != nil {
			return fmt.Errorf("environment variable %q: %w", definition.EnvName, err)
		}

		env[definition.EnvName] = value
	}

	return nil
}

// envVarDeclares reports whether an EnvVarRequirement explicitly sets the named variable.
func envVarDeclares(scope *cwlcore.RequirementScope, name string) bool {
	declared, found := envVarRequirement(scope)
	if !found {
		return false
	}

	return slices.ContainsFunc(declared.EnvDef, func(definition cwlcore.EnvironmentDef) bool {
		return definition.EnvName == name
	})
}

// withoutInheritedPath drops the inherited PATH (for container use). Keeps EnvVarRequirement-declared PATH.
func withoutInheritedPath(env []string, scope *cwlcore.RequirementScope) []string {
	if envVarDeclares(scope, envPath) {
		return env
	}

	prefix := envPath + "="

	kept := make([]string, 0, len(env))
	for _, variable := range env {
		if !strings.HasPrefix(variable, prefix) {
			kept = append(kept, variable)
		}
	}

	return kept
}

// ToolNetworkAccess reports whether the tool's NetworkAccess requirement allows network access. Default is false.
func ToolNetworkAccess(scope *cwlcore.RequirementScope, inputs map[string]any,
	eval *cwlcore.Evaluator, rt cwlcore.RuntimeContext,
) (bool, error) {
	declared, found := networkAccess(scope)
	if !found || !declared.NetworkAccess.IsSet() {
		return false, nil
	}

	if declared.NetworkAccess.Kind() != cwlcore.ValueExpression {
		return declared.NetworkAccess.Bool(), nil
	}

	return eval.EvalBool(string(declared.NetworkAccess.Expression()),
		&cwlcore.EvalContext{Inputs: outExpressionObject(inputs), Self: nil, Runtime: rt})
}

// networkAccess resolves the NetworkAccess requirement in scope.
func networkAccess(scope *cwlcore.RequirementScope) (*cwlcore.NetworkAccess, bool) {
	if scope == nil {
		return nil, false
	}

	requirement, found, _ := scope.GetRequirement(cwlcore.ClassNetworkAccess)
	if !found {
		return nil, false
	}

	typed, ok := requirement.(*cwlcore.NetworkAccess)

	return typed, ok
}

// envVarRequirement resolves the EnvVarRequirement in scope.
func envVarRequirement(scope *cwlcore.RequirementScope) (*cwlcore.EnvVarRequirement, bool) {
	if scope == nil {
		return nil, false
	}

	requirement, found, _ := scope.GetRequirement(cwlcore.ClassEnvVarRequirement)
	if !found {
		return nil, false
	}

	typed, ok := requirement.(*cwlcore.EnvVarRequirement)

	return typed, ok
}

// ToolTimeLimit returns the tool's time limit, or zero for unlimited.
func ToolTimeLimit(scope *cwlcore.RequirementScope, inputs map[string]any,
	eval *cwlcore.Evaluator, rt cwlcore.RuntimeContext,
) (time.Duration, error) {
	declared, found := toolTimeLimit(scope)
	if !found {
		return 0, nil
	}

	seconds, err := timeLimitSeconds(declared.Timelimit, inputs, eval, rt)
	if err != nil {
		return 0, err
	}

	if seconds < 0 {
		return 0, fmt.Errorf("%w: %d", ErrTimeLimitValue, seconds)
	}

	return time.Duration(seconds) * time.Second, nil
}

// timeLimitSeconds resolves a timelimit literal or expression to seconds.
func timeLimitSeconds(declared cwlcore.ExprLong, inputs map[string]any,
	eval *cwlcore.Evaluator, rt cwlcore.RuntimeContext,
) (int64, error) {
	if declared.Kind() != cwlcore.ValueExpression {
		return declared.Int(), nil
	}

	value, err := eval.Eval(string(declared.Expression()),
		&cwlcore.EvalContext{Inputs: outExpressionObject(inputs), Self: nil, Runtime: rt})
	if err != nil {
		return 0, err
	}

	seconds, ok := outNumber(value)
	if !ok {
		return 0, fmt.Errorf("%w: got %s", ErrTimeLimitValue, cwlcore.TypeName(value))
	}

	return seconds, nil
}

// toolTimeLimit resolves the ToolTimeLimit in scope.
func toolTimeLimit(scope *cwlcore.RequirementScope) (*cwlcore.ToolTimeLimit, bool) {
	if scope == nil {
		return nil, false
	}

	requirement, found, _ := scope.GetRequirement(cwlcore.ClassToolTimeLimit)
	if !found {
		return nil, false
	}

	typed, ok := requirement.(*cwlcore.ToolTimeLimit)

	return typed, ok
}

package cwlcore

import (
	"errors"
	"fmt"
	"strings"

	"github.com/yardrail/cwl-go/pkg/salad"
)

// The cwltool:Loop extension: repeat one workflow step while a condition holds. The decoder lifts the
// requirement off the step into [WorkflowStep.Loop], so it never appears in a requirement scope.

// ClassLoop is the class IRI of the cwltool:Loop extension requirement.
const ClassLoop = cwltoolNamespace + "Loop"

// LoopOutputMethod selects what a loop step publishes when it terminates.
type LoopOutputMethod string

const (
	// LoopLastIteration publishes the final iteration's outputs (cwltool:Loop "last"). Default.
	LoopLastIteration LoopOutputMethod = "last_iteration"
	// LoopAllIterations publishes, per port, an array of every iteration's value (cwltool:Loop "all").
	LoopAllIterations LoopOutputMethod = "all_iterations"
)

// StepLoop is a step's iteration rule, lifted from its cwltool:Loop requirement.
type StepLoop struct {
	// When is the loop condition (loopWhen), evaluated before every iteration.
	When Expression
	// OutputMethod is what the step publishes; empty means [LoopLastIteration].
	OutputMethod LoopOutputMethod
	// Inputs are the rules that set step inputs for the next iteration. With none, nothing can change
	// between iterations, and the engine runs the step once when When holds, as cwltool does.
	Inputs []LoopInput
}

// LoopInput says how one step input is set for the next iteration.
type LoopInput struct {
	// Default replaces a null loopSource value, or stands alone without one. An explicit null is kept as a
	// null node, so an entry whose only field is default: null sets its input to null, as in cwltool; nil
	// means the entry declares no default.
	Default salad.Node
	// ID is the resolved id of an entry of the step's `in`.
	ID string
	// ValueFrom computes the next value, with self the sourced value and inputs the previous iteration's.
	ValueFrom Expression
	// LinkMerge merges several loopSource values; empty means the CWL default.
	LinkMerge LinkMergeMethod
	// PickValue filters the merged loopSource values; empty means none.
	PickValue PickValueMethod
	// Source lists the resolved ids of entries of the step's `out` (loopSource).
	Source []string
}

// ErrInvalidLoop reports a cwltool:Loop that breaks one of the extension's rules.
var ErrInvalidLoop = errors.New("invalid cwltool:Loop")

// CheckStepLoop reports the first rule step.Loop breaks, wrapping [ErrInvalidLoop]. A nil Loop passes.
func CheckStepLoop(step *WorkflowStep) error {
	loop := step.Loop
	if loop == nil {
		return nil
	}

	switch {
	case strings.TrimSpace(string(loop.When)) == "":
		return loopError(step, "it declares no loopWhen condition")
	case step.When != "":
		return loopError(step, "the step also declares when; use loopWhen alone")
	case len(step.Scatter) > 0:
		return loopError(step, "the step also declares scatter, which a loop cannot combine with")
	case !knownOutputMethod(loop.OutputMethod):
		return loopError(step, fmt.Sprintf("outputMethod %q is not one of %s or %s",
			loop.OutputMethod, LoopLastIteration, LoopAllIterations))
	}

	return checkLoopInputs(step)
}

// checkLoopInputs checks that every loop entry names a step input once, reads only step outputs, and does something.
func checkLoopInputs(step *WorkflowStep) error {
	ins := make(map[string]bool, len(step.In))
	for index := range step.In {
		ins[step.In[index].ID] = true
	}

	outs := make(map[string]bool, len(step.Out))
	for _, out := range step.Out {
		outs[out.ID] = true
	}

	seen := make(map[string]bool, len(step.Loop.Inputs))

	for index := range step.Loop.Inputs {
		entry := &step.Loop.Inputs[index]

		err := checkLoopInput(step, entry, ins, outs, seen)
		if err != nil {
			return err
		}

		seen[entry.ID] = true
	}

	return nil
}

// checkLoopInput checks one loop entry against the step's ports and the entries before it.
func checkLoopInput(step *WorkflowStep, entry *LoopInput, ins, outs, seen map[string]bool) error {
	switch {
	case !ins[entry.ID]:
		return loopError(step, fmt.Sprintf("loop entry %q names no input of the step", entry.ID))
	case seen[entry.ID]:
		return loopError(step, fmt.Sprintf("input %q has more than one loop entry", entry.ID))
	case len(entry.Source) == 0 && entry.ValueFrom == "" && entry.Default == nil:
		return loopError(step, fmt.Sprintf("loop entry %q has no loopSource, valueFrom or default", entry.ID))
	}

	for _, source := range entry.Source {
		if !outs[source] {
			return loopError(step, fmt.Sprintf("loop entry %q reads %q, which is not an output of the step",
				entry.ID, source))
		}
	}

	return nil
}

// knownOutputMethod reports whether method is a typed output method, or empty.
func knownOutputMethod(method LoopOutputMethod) bool {
	return method == "" || method == LoopLastIteration || method == LoopAllIterations
}

// loopError renders one broken loop rule for step, naming the step by its id within the document.
func loopError(step *WorkflowStep, reason string) error {
	name := step.ID
	if _, fragment, found := strings.Cut(name, "#"); found {
		name = fragment
	}

	return fmt.Errorf("%w on step %q: %s", ErrInvalidLoop, name, reason)
}

// loopOutputMethod maps a decoded outputMethod symbol, cwltool's or the CWL v1.3 alias, onto the typed value.
// Unknown symbols are returned as they are, for [CheckStepLoop] to reject.
func loopOutputMethod(symbol string) LoopOutputMethod {
	if index := strings.LastIndexAny(symbol, "#/"); index >= 0 {
		symbol = symbol[index+1:]
	}

	switch symbol {
	case "", "last", string(LoopLastIteration):
		return LoopLastIteration
	case "all", string(LoopAllIterations):
		return LoopAllIterations
	default:
		return LoopOutputMethod(symbol)
	}
}

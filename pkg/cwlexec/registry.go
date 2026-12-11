package cwlexec

import (
	"errors"
	"fmt"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// ErrWorkflowHandler reports a handler offered for steps that run a Workflow. The engine runs those itself,
// inside the run's dispatch loop, so no handler can be registered for the Workflow class, and [NewRunner]
// rejects a document in which a step at any depth runs a workflow of an extension class that has a handler.
// A registry [WithSubworkflows] gives nested runs is checked when a nested run is started.
var ErrWorkflowHandler = errors.New("subworkflow steps are run by the engine and take no handler")

// registration is one class's entry in a [Registry].
type registration struct {
	handler    StepHandler
	unbudgeted bool
}

// errRegisterMisuse is what [Registry.Register] panics with, wrapped, on an empty class or a nil handler.
var errRegisterMisuse = errors.New("cwlexec: invalid Register call")

// RegisterOption configures one class registration. See [Unbudgeted].
type RegisterOption func(*registration)

// Unbudgeted exempts a class from resource selection.
func Unbudgeted() RegisterOption {
	return func(r *registration) {
		r.unbudgeted = true
	}
}

// Registry maps process classes to handlers. Not safe for concurrent registration.
type Registry struct {
	entries map[Class]registration
}

// NewRegistry returns a Registry with built-in handlers for ExpressionTool, Operation and CommandLineTool.
// Steps that run a Workflow need none: the engine runs them.
func NewRegistry() *Registry {
	registry := &Registry{entries: nil}

	registry.Register(Class(cwlcore.ClassExpressionTool), expressionToolHandler{})
	registry.Register(Class(cwlcore.ClassOperation), operationHandler{})
	registry.Register(Class(cwlcore.ClassCommandLineTool), commandLineToolPlaceholder())

	return registry
}

// Register binds a handler to a class, replacing any existing binding. Panics on an empty class or a nil
// handler, and on the Workflow class; every panic value is an error, which for the Workflow class wraps
// [ErrWorkflowHandler].
func (r *Registry) Register(class Class, handler StepHandler, opts ...RegisterOption) {
	if class == "" {
		panic(fmt.Errorf("%w: empty process class", errRegisterMisuse))
	}

	if class == Class(cwlcore.ClassWorkflow) {
		panic(fmt.Errorf("cwlexec: Register called for class %s: %w", class, ErrWorkflowHandler))
	}

	if handler == nil {
		panic(fmt.Errorf("%w: nil handler for class %s", errRegisterMisuse, class))
	}

	entry := registration{handler: handler, unbudgeted: false}
	for _, opt := range opts {
		opt(&entry)
	}

	if r.entries == nil {
		r.entries = make(map[Class]registration)
	}

	r.entries[class] = entry
}

// Handler returns the handler for class, or false if unregistered.
func (r *Registry) Handler(class Class) (StepHandler, bool) {
	entry, found := r.entries[class]

	return entry.handler, found
}

// IsUnbudgeted reports whether class was registered with [Unbudgeted].
func (r *Registry) IsUnbudgeted(class Class) bool {
	return r.entries[class].unbudgeted
}

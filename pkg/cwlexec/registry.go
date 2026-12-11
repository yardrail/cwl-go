package cwlexec

import (
	"errors"
	"fmt"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// ErrWorkflowHandler reports a handler offered for steps that run a Workflow. The engine runs those itself,
// inside the run's dispatch loop, so no handler can be registered for the Workflow class, and a step whose
// run is a workflow of an extension class that has a handler is rejected by [NewRunner].
var ErrWorkflowHandler = errors.New("subworkflow steps are run by the engine and take no handler")

// registration is one class's entry in a [Registry].
type registration struct {
	handler    StepHandler
	unbudgeted bool
}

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

// Register binds a handler to a class, replacing any existing binding. Panics on empty class or nil handler,
// and with an error wrapping [ErrWorkflowHandler] for the Workflow class.
func (r *Registry) Register(class Class, handler StepHandler, opts ...RegisterOption) {
	if class == "" {
		panic("cwlexec: Register called with an empty process class")
	}

	if class == Class(cwlcore.ClassWorkflow) {
		panic(fmt.Errorf("cwlexec: Register called for class %s: %w", class, ErrWorkflowHandler))
	}

	if handler == nil {
		panic("cwlexec: Register called with a nil handler for class " + string(class))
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

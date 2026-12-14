package cwlcore

import (
	"errors"
	"fmt"
	"slices"

	"github.com/yardrail/cwl-go/pkg/salad"
)

// Extensions a [Loader] can enable. Each one is a single [extensionSpec]: the schema it merges into the
// CWL v1.2 schema and the decode hooks it adds. A loader's decoders read the hooks from the loader, so no
// entry point can decode with half an extension.

// Extension is something a [Loader] can enable: [Loop] or a [SchemaExtension]. Only the values those
// two functions return are extensions; [NewLoader] rejects any other implementation, including a type
// that embeds one.
type Extension interface {
	// Name identifies the extension in errors and listings.
	Name() string

	spec() (*extensionSpec, error)
}

// ErrInvalidExtension reports an [Extension] a [Loader] cannot enable, or an extension schema that does
// not merge into the CWL schema.
var ErrInvalidExtension = errors.New("invalid extension")

// extensionSpec is everything one extension contributes. Nil hooks are skipped. Every extension applies
// to documents declaring CWL v1.2 only: its schema is merged into the v1.2 schema alone, and its hooks
// run only on documents that declared v1.2 (or no version).
type extensionSpec struct {
	// name identifies the extension in errors and listings.
	name string
	// key identifies the extension for de-duplication: two specs with one key are one extension.
	key any
	// builtin marks an extension this package implements. Its v1.2 merge is memoized process-wide per
	// set of enabled built-ins (see builtinBase); a host schema merges per loader.
	builtin bool
	// owns lists the class IRIs the extension defines. A host schema may not define them: enabling the
	// class without the extension's decode hooks is the half-enabled state a Loader exists to prevent.
	owns []string
	// schema returns the unflattened schema the extension merges into the CWL v1.2 schema.
	schema func() (*salad.LoadedSchema, error)
	// liftStepRequirement takes a step requirement off the step. handled=false leaves it alone.
	liftStepRequirement func(d *decoder, lifted *stepLift, item salad.Node) (handled bool)
	// rejectMisplaced fails a class found where the extension forbids it.
	rejectMisplaced func(d *decoder, m *salad.MapNode, class, where string)
	// checkStep validates a decoded step against what was lifted off it.
	checkStep func(d *decoder, step *WorkflowStep, lifted *stepLift)
	// rejectInactive fails a requirement of a class the extension owns when the extension's decode rules do
	// not apply (the loader lacks it, or the document is older than v1.2), for the reason given. Built-in
	// extensions only.
	rejectInactive func(d *decoder, m *salad.MapNode, class, reason string)
}

// stepLift holds what extensions lifted off one workflow step's requirements.
type stepLift struct {
	// loop is the step's cwltool:Loop, or nil.
	loop *StepLoop
	// loopAt is the loop requirement's node, for error locations.
	loopAt salad.Node
}

// specOf returns the spec of one of this package's extensions, rejecting nil and anything else.
func specOf(ext Extension) (*extensionSpec, error) {
	switch e := ext.(type) {
	case builtinExtension:
		return e.spec()
	case schemaExtension:
		return e.spec()
	case nil:
		return nil, fmt.Errorf("%w: the extension is nil", ErrInvalidExtension)
	default:
		return nil, fmt.Errorf("%w: %T is not an extension this package provides; use Loop or SchemaExtension",
			ErrInvalidExtension, ext)
	}
}

// builtinExtension is an extension implemented by this package.
type builtinExtension struct {
	s *extensionSpec
}

// Name implements [Extension].
func (b builtinExtension) Name() string {
	return b.s.name
}

func (b builtinExtension) spec() (*extensionSpec, error) {
	return b.s, nil
}

// loopSpec is the cwltool:Loop extension.
var loopSpec = &extensionSpec{
	name:    "cwltool:Loop",
	key:     ClassLoop,
	builtin: true,
	owns:    []string{ClassLoop, cwltoolNamespace + "LoopInput"},
	schema:  loopSchema,
	liftStepRequirement: func(d *decoder, lifted *stepLift, item salad.Node) bool {
		loopNode, isLoop := asLoopNode(item)
		if !isLoop {
			return false
		}

		if lifted.loop != nil {
			d.failLoop(item.Loc(), "a step may declare only one cwltool:Loop")

			return true
		}

		lifted.loop, lifted.loopAt = d.stepLoop(loopNode), item

		return true
	},
	rejectMisplaced: func(d *decoder, m *salad.MapNode, class, where string) {
		if class == ClassLoop {
			d.failLoop(m.Loc(), "it is valid only under the requirements of a workflow step, not "+where)
		}
	},
	checkStep: func(d *decoder, step *WorkflowStep, lifted *stepLift) {
		if lifted.loop == nil {
			return
		}

		err := CheckStepLoop(step)
		if err != nil {
			d.failCause(nodeLoc(lifted.loopAt), err)
		}
	},
	rejectInactive: func(d *decoder, m *salad.MapNode, class, reason string) {
		if class == ClassLoop {
			d.failLoop(m.Loc(), "the loop would run its step once: "+reason)
		}
	},
}

// Loop is the cwltool:Loop extension. A loader with it validates documents declaring CWL v1.2 against
// the extension's schema, lifts a loop off its step into [WorkflowStep.Loop], checks it with
// [CheckStepLoop], and rejects a Loop anywhere else (under hints, or in a process's requirements).
//
// Like every extension it applies to v1.2 documents only. A loop requirement is never silently dropped:
// wherever its rules do not apply (a loader without this extension, or a document declaring v1.0 or v1.1)
// the requirement is rejected, wrapping [ErrInvalidLoop], whether or not validation is strict and
// whatever schema describes the class. A Loop hint is kept as a [RawHint]. A [SchemaExtension] may not
// define the class; enable this extension instead.
func Loop() Extension {
	return builtinExtension{s: loopSpec}
}

// schemaExtension is a host schema enabled by [SchemaExtension].
type schemaExtension struct {
	ext *salad.LoadedSchema
}

// SchemaExtension enables the classes an extension Schema Salad schema describes. The schema is merged
// into the CWL v1.2 type graph before validation: extension types that extend Process become valid
// document roots and valid inline run targets, their fields are schema-validated, and a type that extends
// Workflow decodes as an [ExtensionWorkflow]. Older documents are validated without host schemas; pkg/salad
// does not check `class` names, so such a class in a v1.0 or v1.1 document decodes as a raw process. ext
// must come from
// [salad.LoadExtensionSchema], which keeps the SchemaDoc a merge needs, and may not define a class a
// built-in extension owns (use [Loop] for cwltool:Loop).
func SchemaExtension(ext *salad.LoadedSchema) Extension {
	return schemaExtension{ext: ext}
}

// Name implements [Extension]. It names the schema by its $base when it declares one.
func (s schemaExtension) Name() string {
	if s.ext == nil || s.ext.Metadata == nil {
		return "schema extension"
	}

	if base, ok := s.ext.Metadata.Get("$base"); ok {
		if text, isText := salad.AsString(base); isText {
			return "schema extension " + text
		}
	}

	return "schema extension"
}

func (s schemaExtension) spec() (*extensionSpec, error) {
	if s.ext == nil {
		return nil, fmt.Errorf("%w: SchemaExtension was given no schema", ErrInvalidExtension)
	}

	if s.ext.SchemaDoc == nil {
		return nil, fmt.Errorf("%w: the schema given to SchemaExtension has no SchemaDoc; load it with "+
			"salad.LoadExtensionSchema", ErrInvalidExtension)
	}

	err := checkNoBuiltinClasses(s.Name(), s.ext.SchemaDoc)
	if err != nil {
		return nil, err
	}

	ext := s.ext

	return &extensionSpec{
		name:                s.Name(),
		key:                 ext,
		builtin:             false,
		owns:                nil,
		schema:              func() (*salad.LoadedSchema, error) { return ext, nil },
		liftStepRequirement: nil,
		rejectMisplaced:     nil,
		checkStep:           nil,
		rejectInactive:      nil,
	}, nil
}

// checkNoBuiltinClasses fails when a host schema defines a class a built-in extension owns.
func checkNoBuiltinClasses(name string, schemaDoc salad.Node) error {
	for _, def := range definitionNames(schemaDoc) {
		for _, builtin := range builtinOrder {
			if slices.Contains(builtin.owns, def) {
				return fmt.Errorf("%w: the %s defines %s, which the built-in %s extension owns; enable that "+
					"extension instead, so its decode rules apply too", ErrInvalidExtension, name, def, builtin.name)
			}
		}
	}

	return nil
}

// definitionNames lists the names a schema document defines, from its $graph or top-level list.
func definitionNames(schemaDoc salad.Node) []string {
	items, _ := graphNodes(schemaDoc)
	names := make([]string, 0, len(items))

	for _, item := range items {
		m, ok := salad.AsMap(item)
		if !ok {
			continue
		}

		if name := lenientText(m, keyName); name != "" {
			names = append(names, name)
		}
	}

	return names
}

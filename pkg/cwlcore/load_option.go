package cwlcore

import "github.com/yardrail/cwl-go/pkg/salad"

// loadConfig holds the resolved configuration for a Load call.
type loadConfig struct {
	validateOpts []salad.ValidateOption
	extensions   []*salad.LoadedSchema
	premerged    *salad.LoadedSchema
	loop         bool
}

// LoadOption configures a Load call.
type LoadOption func(*loadConfig)

// WithValidateOptions passes salad validation options through to the schema
// validator.
func WithValidateOptions(opts ...salad.ValidateOption) LoadOption {
	return func(c *loadConfig) {
		c.validateOpts = append(c.validateOpts, opts...)
	}
}

// Strict is shorthand for WithValidateOptions(salad.Strict(strict)).
func Strict(strict bool) LoadOption {
	return func(c *loadConfig) {
		c.validateOpts = append(c.validateOpts, salad.Strict(strict))
	}
}

// WithExtensionSchema merges an extension Schema Salad schema into the CWL type
// graph before validation. Extension types that extend Process become valid
// document roots and valid inline run targets, and their fields are
// schema-validated. The extension must have been loaded with salad.LoadSchema.
func WithExtensionSchema(ext *salad.LoadedSchema) LoadOption {
	return func(c *loadConfig) {
		c.extensions = append(c.extensions, ext)
	}
}

// WithPremergedSchema supplies a schema that already includes the CWL base
// merged with all extension schemas. When set, Load skips schemaFor and the
// per-extension MergeSchemas loop entirely, using this schema directly.
// Build one with [MergeExtensionSchemas].
func WithPremergedSchema(merged *salad.LoadedSchema) LoadOption {
	return func(c *loadConfig) {
		c.premerged = merged
	}
}

// WithLoopExtension enables the cwltool:Loop extension requirement on documents declaring CWL v1.2.
// Documents declaring an earlier version are validated without it, so a loop in one is still an error.
// A loop is lifted off its step into [WorkflowStep.Loop] and checked with [CheckStepLoop], and a Loop
// anywhere else (under hints, or in a process's requirements) is rejected.
//
// Without this option a load treats the class like any other: a hint is kept as a [RawHint], and a
// requirement fails validation unless a host-supplied schema describes it, in which case it is kept as a
// [RawRequirement]. With [WithPremergedSchema] the option does not change the schema; merge
// [LoopExtensionSchema] into it, and pass this option to enable the loop semantics.
func WithLoopExtension() LoadOption {
	return func(c *loadConfig) {
		c.loop = true
	}
}

// decoderOptions renders the load's settings as the options its decoder runs with. A nil config has none.
func (c *loadConfig) decoderOptions() []decoderOption {
	if c == nil || !c.loop {
		return nil
	}

	return []decoderOption{withLoop()}
}

func buildLoadConfig(opts []LoadOption) *loadConfig {
	cfg := &loadConfig{validateOpts: nil, extensions: nil, premerged: nil, loop: false}
	for _, o := range opts {
		o(cfg)
	}

	return cfg
}

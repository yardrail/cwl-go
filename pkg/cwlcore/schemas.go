package cwlcore

import (
	"embed"
	"fmt"
	"sync"

	"github.com/yardrail/cwl-go/pkg/salad"
)

// Schema selection: one vendored schema per CWL version (v1.0, v1.1, v1.2).

// Synthetic file URLs for loading embedded schemas.
// Each version gets a distinct mount to avoid cross-version $import collisions.
const (
	schemaMountURL = "file:///cwl-go/cwl-v1.2/"
	schemaRootRef  = "schema/CommonWorkflowLanguage.yml"

	schemaV11MountURL = "file:///cwl-go/cwl-v1.1/"
	schemaV11RootRef  = "schema-v1.1/CommonWorkflowLanguage.yml"

	schemaV10MountURL = "file:///cwl-go/cwl-v1.0/"
	schemaV10RootRef  = "schema-v1.0/CommonWorkflowLanguage.yml"

	schemaExtMountURL = "file:///cwl-go/extensions/"
	loopSchemaRef     = "schema-ext/cwltool-loop.yml"
)

// schemaSet describes one vendored schema tree.
type schemaSet struct {
	files    embed.FS
	mountURL string
	rootRef  string
}

// sourceURL is the absolute URL of the root schema document.
func (s schemaSet) sourceURL() string {
	return s.mountURL + s.rootRef
}

// The three vendored schema trees.
var (
	schemaSetV12 = schemaSet{files: schemaFS, mountURL: schemaMountURL, rootRef: schemaRootRef}
	schemaSetV11 = schemaSet{files: schemaV11FS, mountURL: schemaV11MountURL, rootRef: schemaV11RootRef}
	schemaSetV10 = schemaSet{files: schemaV10FS, mountURL: schemaV10MountURL, rootRef: schemaV10RootRef}
)

// Each schema loaded and flattened at most once.
var (
	cwlSchemaV12 = sync.OnceValues(func() (*salad.LoadedSchema, error) { return loadEmbeddedSchema(schemaSetV12) })
	cwlSchemaV11 = sync.OnceValues(func() (*salad.LoadedSchema, error) { return loadEmbeddedSchema(schemaSetV11) })
	cwlSchemaV10 = sync.OnceValues(func() (*salad.LoadedSchema, error) { return loadEmbeddedSchema(schemaSetV10) })
	loopSchema   = sync.OnceValues(loadLoopSchema)
	cwlLoopV12   = sync.OnceValues(mergeLoopV12)
)

// schemaFor returns the schema for the given CWL version.
// Empty version defaults to v1.2; unknown versions return ErrUnsupportedVersion.
func schemaFor(version string) (*salad.LoadedSchema, error) {
	switch version {
	case "", CWLVersionV12:
		return cwlSchemaV12()
	case CWLVersionV11:
		return cwlSchemaV11()
	case CWLVersionV10:
		return cwlSchemaV10()
	default:
		return nil, fmt.Errorf("%w: %q is not one of %s, %s or %s",
			ErrUnsupportedVersion, version, CWLVersionV10, CWLVersionV11, CWLVersionV12)
	}
}

// resolveSchema returns the schema for a Load call: either a premerged
// schema (fast path) or the base schema merged with each extension.
func resolveSchema(version string, cfg *loadConfig) (*salad.LoadedSchema, error) {
	if cfg.premerged != nil {
		return cfg.premerged, nil
	}

	loaded, err := baseSchemaFor(version, cfg)
	if err != nil {
		return nil, err
	}

	for _, ext := range cfg.extensions {
		loaded, err = salad.MergeSchemas(loaded, ext)
		if err != nil {
			return nil, fmt.Errorf("merging extension schema: %w", err)
		}
	}

	return loaded, nil
}

// baseSchemaFor returns the schema for version, with the cwltool:Loop extension merged in when the
// load asked for it and the document declares CWL v1.2.
func baseSchemaFor(version string, cfg *loadConfig) (*salad.LoadedSchema, error) {
	if cfg.loop && (version == "" || version == CWLVersionV12) {
		return cwlLoopV12()
	}

	return schemaFor(version)
}

// LoopExtensionSchema returns the cwltool:Loop extension schema, unflattened, for hosts that build
// their own schema with [MergeExtensionSchemas] and load with [WithPremergedSchema]. Callers of
// [Load] and [LoadFile] use [WithLoopExtension] instead.
func LoopExtensionSchema() (*salad.LoadedSchema, error) {
	return loopSchema()
}

// loadLoopSchema loads the vendored cwltool:Loop extension schema.
func loadLoopSchema() (*salad.LoadedSchema, error) {
	return salad.LoadExtensionSchema(
		schemaExtMountURL+loopSchemaRef,
		salad.WithFetcher(salad.NewFSFetcher(schemaExtFS, schemaExtMountURL)),
		salad.WithBaseURL(schemaExtMountURL),
	)
}

// mergeLoopV12 merges the cwltool:Loop extension onto the CWL v1.2 schema.
func mergeLoopV12() (*salad.LoadedSchema, error) {
	loop, err := loopSchema()
	if err != nil {
		return nil, err
	}

	return MergeExtensionSchemas([]*salad.LoadedSchema{loop})
}

// MergeExtensionSchemas merges a set of extension schemas onto the CWL v1.2
// base schema and returns the combined result. The result can be passed to
// [WithPremergedSchema] so that [Load] skips per-call merging.
func MergeExtensionSchemas(extensions []*salad.LoadedSchema) (*salad.LoadedSchema, error) {
	loaded, err := schemaFor(CWLVersionV12)
	if err != nil {
		return nil, err
	}

	for _, ext := range extensions {
		loaded, err = salad.MergeSchemas(loaded, ext)
		if err != nil {
			return nil, fmt.Errorf("merging extension schema: %w", err)
		}
	}

	return loaded, nil
}

// loadEmbeddedSchema loads and flattens one vendored schema from its [embed.FS].
func loadEmbeddedSchema(set schemaSet) (*salad.LoadedSchema, error) {
	return salad.LoadSchema(
		set.sourceURL(),
		salad.WithFetcher(salad.NewFSFetcher(set.files, set.mountURL)),
		salad.WithBaseURL(set.mountURL),
	)
}

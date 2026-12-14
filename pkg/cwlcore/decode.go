package cwlcore

import (
	"cmp"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/yardrail/cwl-go/pkg/salad"
)

// Decoding a validated Schema Salad document tree into the typed CWL model.

// Vocabulary prefixes stripped from resolved discriminators.
const (
	cwlNamespace   = "https://w3id.org/cwl/cwl#"
	saladNamespace = "https://w3id.org/cwl/salad#"
	cwlPrefix      = "cwl:"
	saladPrefix    = "sld:"
)

// Entry-point identifiers for $graph documents.
const (
	graphMainName     = "main"
	graphMainFragment = "#" + graphMainName
	blankNodePrefix   = "_:"
)

// invalidDocument wraps a validation error with the document URI and CWL version.
func invalidDocument(baseURI, version string, invalid error) error {
	where := salad.SourceLine{
		File:  baseURI,
		Start: salad.Position{Line: 0, Column: 0, Offset: 0},
		End:   salad.Position{Line: 0, Column: 0, Offset: 0},
	}
	heading := fmt.Sprintf("%s is not valid CWL %s, because", baseURI, cmp.Or(version, CWLVersionV12))

	if nested, ok := errors.AsType[*salad.Error](invalid); ok {
		return salad.Group(where, heading, nested)
	}

	return salad.Errorf(where, "%s %s", heading, invalid)
}

// documentFetcher is the process-wide fetcher for instance documents.
var documentFetcher = sync.OnceValue(func() salad.Fetcher { return salad.NewDefaultFetcher() })

// fetchDocument resolves a document reference and returns the absolute URL and raw bytes.
func fetchDocument(ref string) (_ string, _ []byte, _ error) {
	fetcher := documentFetcher()

	url, err := fetcher.Normalize("", ref)
	if err != nil {
		return "", nil, salad.Errorf(
			salad.SourceLine{
				File:  "",
				Start: salad.Position{Line: 0, Column: 0, Offset: 0},
				End:   salad.Position{Line: 0, Column: 0, Offset: 0},
			},
			"cannot resolve document reference %q: %s",
			ref,
			err,
		)
	}

	src, err := fetcher.FetchText(url)
	if err != nil {
		return url, nil, salad.Errorf(
			salad.SourceLine{
				File:  url,
				Start: salad.Position{Line: 0, Column: 0, Offset: 0},
				End:   salad.Position{Line: 0, Column: 0, Offset: 0},
			},
			"cannot fetch %s: %s",
			url,
			err,
		)
	}

	return url, src, nil
}

// LoadedSchema returns the embedded CWL v1.2 schema with its loader and context.
func LoadedSchema() (*salad.LoadedSchema, error) {
	return cwlSchemaV12()
}

// documentPart strips the fragment identifier from a URI.
func documentPart(uri string) string {
	base, _, _ := strings.Cut(uri, "#")

	return base
}

// fragmentPart returns the fragment identifier from a URI, or "".
func fragmentPart(uri string) string {
	_, fragment, _ := strings.Cut(uri, "#")

	return fragment
}

// Schema returns the embedded CWL v1.2 salad schema and its vendored version tag.
// Nil schema means the embedded snapshot is corrupt.
func Schema() (_ *salad.Schema, _ string) {
	loaded, err := cwlSchemaV12()

	return schemaOrNil(loaded, err), SchemaVersion()
}

// schemaOrNil returns loaded's schema, or nil on error.
func schemaOrNil(loaded *salad.LoadedSchema, err error) *salad.Schema {
	if err != nil {
		return nil
	}

	return loaded.Schema
}

// Compile-time assertion that Schema keeps its signature.
var _ func() (*salad.Schema, string) = Schema

// graphNodes returns the process nodes of a document root and whether it is a $graph.
func graphNodes(root salad.Node) ([]salad.Node, bool) {
	if seq, ok := salad.AsSeq(root); ok {
		return seq.Items(), true
	}

	if m, ok := salad.AsMap(root); ok {
		if seq, isSeq := salad.AsSeq(fieldNode(m, keyGraph)); isSeq {
			return seq.Items(), true
		}
	}

	return []salad.Node{root}, false
}

// selectMain picks the "#main" process from a $graph.
func selectMain(nodes []salad.Node, baseURI string) (salad.Node, error) {
	found := make([]string, 0, len(nodes))

	for _, node := range nodes {
		m, ok := salad.AsMap(node)
		if !ok {
			continue
		}

		id := lenientText(m, keyID)
		if isMainID(id) {
			return node, nil
		}

		found = append(found, strconv.Quote(id))
	}

	return nil, salad.Errorf(
		salad.SourceLine{
			File:  baseURI,
			Start: salad.Position{Line: 0, Column: 0, Offset: 0},
			End:   salad.Position{Line: 0, Column: 0, Offset: 0},
		},
		"the document declares no process with an id of %q or %q, so there is nothing to run; it declares %s",
		graphMainFragment,
		graphMainName,
		joinOrNone(found),
	)
}

// selectFragment picks the node matching a fragment identifier.
func selectFragment(nodes []salad.Node, fragment, baseURI string) (salad.Node, error) {
	found := make([]string, 0, len(nodes))

	for _, node := range nodes {
		m, ok := salad.AsMap(node)
		if !ok {
			continue
		}

		id := lenientText(m, keyID)
		if idFragment(id) == fragment {
			return node, nil
		}

		found = append(found, strconv.Quote(id))
	}

	return nil, salad.Errorf(
		salad.SourceLine{
			File:  baseURI,
			Start: salad.Position{Line: 0, Column: 0, Offset: 0},
			End:   salad.Position{Line: 0, Column: 0, Offset: 0},
		},
		"the document declares no object with the identifier %q; it declares %s",
		"#"+fragment,
		joinOrNone(found),
	)
}

// isMainID reports whether id names the graph's entry point.
func isMainID(id string) bool {
	return idFragment(id) == graphMainName
}

// idFragment returns the part after "#", or the whole string if no "#" is present.
func idFragment(id string) string {
	before, after, ok := strings.Cut(id, "#")
	if !ok {
		return before
	}

	return after
}

// joinOrNone joins identifiers for error messages, returning "none" if empty.
func joinOrNone(ids []string) string {
	if len(ids) == 0 {
		return "none"
	}

	return strings.Join(ids, ", ")
}

// process decodes one process node, dispatching on its class.
func (d *decoder) process(node salad.Node) Process {
	m := d.mapping(node, "a process")
	if m == nil {
		return nil
	}

	class := d.text(m, keyClass)
	if class == "" {
		d.failf(m.Loc(), "a process must declare a class")

		return nil
	}

	switch shortName(class) {
	case ClassCommandLineTool:
		return d.commandLineTool(m)
	case ClassWorkflow:
		return d.workflow(m)
	case ClassExpressionTool:
		return d.expressionTool(m)
	case ClassOperation:
		return d.operation(m)
	default:
		if d.extendsWorkflow(class) {
			return d.extensionWorkflow(m, class)
		}

		return d.rawProcess(m, class)
	}
}

// shortName strips CWL/salad namespace prefixes from a resolved discriminator.
func shortName(name string) string {
	for _, prefix := range []string{cwlNamespace, saladNamespace, cwlPrefix, saladPrefix} {
		if rest, ok := strings.CutPrefix(name, prefix); ok {
			return rest
		}
	}

	return name
}

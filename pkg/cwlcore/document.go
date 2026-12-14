package cwlcore

import (
	"context"

	"github.com/yardrail/cwl-go/pkg/salad"
)

// Document is a resolved CWL document in v1.2 form, bound to the [Loader] that produced it. Every
// process decoded from it carries that loader's extensions. Build one with [Loader.LoadDocument],
// [Loader.LoadFileDocument] or [Loader.Adopt].
type Document struct {
	loader *Loader
	doc    *salad.Document
	// schema is the schema the document was validated against; it answers the decoder's class lookups.
	schema *salad.LoadedSchema
	// declared is the cwlVersion the document declared before upgrade; "" when absent.
	declared string
}

// Root returns the resolved document tree.
func (d *Document) Root() salad.Node {
	if !d.bound() {
		return nil
	}

	return d.doc.Root
}

// Metadata returns the document's top-level $namespaces, $schemas and $base directives, or nil.
func (d *Document) Metadata() *salad.MapNode {
	if !d.bound() {
		return nil
	}

	return d.doc.Metadata
}

// BaseURI returns the normalized URL the document was loaded from.
func (d *Document) BaseURI() string {
	if !d.bound() {
		return ""
	}

	return d.doc.BaseURI
}

// DeclaredVersion returns the cwlVersion the document declared before it was upgraded to v1.2, or ""
// when it declared none.
func (d *Document) DeclaredVersion() string {
	if d == nil {
		return ""
	}

	return d.declared
}

// Loader returns the loader that produced the document, or nil for a zero Document.
func (d *Document) Loader() *Loader {
	if d == nil {
		return nil
	}

	return d.loader
}

// Decode decodes the document's entry process: the root, or the "#main" process of a $graph. Local run
// references are linked; external ones are left as references, since following them needs I/O
// ([Loader.Load] and [Loader.LoadFile] follow them).
func (d *Document) Decode() (Process, error) {
	if !d.bound() {
		return nil, ErrUnboundDocument
	}

	return d.decodeTarget("")
}

// DecodeAll decodes every top-level process, keyed by identifier. Local run references are linked.
func (d *Document) DecodeAll() (map[string]Process, error) {
	if !d.bound() {
		return nil, ErrUnboundDocument
	}

	nodes, _ := graphNodes(d.doc.Root)
	dec := d.decoder()
	decoded := dec.decodeProcesses(nodes, nil)

	err := dec.err()
	if err != nil {
		return nil, err
	}

	linkLocalRuns(decoded.procs)

	out := make(map[string]Process, len(decoded.procs))

	for _, process := range decoded.procs {
		err = checkRunCycles(process)
		if err != nil {
			return nil, err
		}

		out[process.Base().ID] = process
	}

	return out, nil
}

// DecodeNode decodes a single process node of the document: its root, a $graph entry, or an inline run
// target. Run references are not linked.
func (d *Document) DecodeNode(node salad.Node) (Process, error) {
	if !d.bound() {
		return nil, ErrUnboundDocument
	}

	return d.decoder().single(node)
}

// Document directives recorded on decoded processes.
const (
	dirNamespaces = "$namespaces"
	dirSchemas    = "$schemas"
)

// decoder starts a decode run over the document with its loader, recording the document's vocabulary on
// every process.
func (d *Document) decoder() *decoder {
	dec := d.loader.decoder(d.schema, d.declared)
	dec.vocab = documentVocabulary(d.doc.Metadata)

	return dec
}

// vocabulary is a document's $namespaces (prefix to IRI) and $schemas.
type vocabulary struct {
	namespaces map[string]string
	schemas    []string
}

// documentVocabulary reads the $namespaces and $schemas directives of a document's metadata. Entries
// that are not strings are skipped; the schema validator has already reported them.
func documentVocabulary(meta *salad.MapNode) vocabulary {
	vocab := vocabulary{namespaces: nil, schemas: nil}
	if meta == nil {
		return vocab
	}

	if spaces, ok := meta.Get(dirNamespaces); ok {
		if m, isMap := salad.AsMap(spaces); isMap {
			vocab.namespaces = make(map[string]string, m.Len())

			for prefix, value := range m.All() {
				if iri, isText := salad.AsString(value); isText {
					vocab.namespaces[prefix] = iri
				}
			}
		}
	}

	declared, _ := meta.Get(dirSchemas)
	vocab.schemas = stringItems(declared)

	return vocab
}

// stringItems returns a string node, or the strings of a sequence node, as a list; nil for anything else.
func stringItems(node salad.Node) []string {
	if s, ok := salad.AsString(node); ok {
		return []string{s}
	}

	seq, ok := salad.AsSeq(node)
	if !ok {
		return nil
	}

	out := make([]string, 0, seq.Len())

	for _, item := range seq.Items() {
		if s, isText := salad.AsString(item); isText {
			out = append(out, s)
		}
	}

	return out
}

// bound reports whether a Loader produced the document, rather than it being a zero value. A Loader sets
// loader and doc together, so either one tells.
func (d *Document) bound() bool {
	return d != nil && d.loader != nil
}

// resolve decodes the process a fragment names, or the entry process without one, and follows its
// external run references.
func (d *Document) resolve(ctx context.Context, fragment string) (Process, error) {
	process, err := d.decodeTarget(fragment)
	if err != nil {
		return nil, err
	}

	err = resolveExternalRuns(ctx, d.loader, process, d.BaseURI(), fragment)
	if err != nil {
		return nil, err
	}

	return process, nil
}

// decodeTarget decodes the process a fragment names, or the entry process without one, linking local run
// references.
func (d *Document) decodeTarget(fragment string) (Process, error) {
	nodes, isGraph := graphNodes(d.doc.Root)

	var (
		entry = d.doc.Root
		err   error
	)

	if fragment != "" {
		entry, err = selectFragment(nodes, fragment, d.BaseURI())
	} else if isGraph {
		entry, err = selectMain(nodes, d.BaseURI())
	}

	if err != nil {
		return nil, err
	}

	return d.decodeLinked(nodes, entry)
}

// decodeLinked decodes all processes, links local run references, and returns the entry process.
func (d *Document) decodeLinked(nodes []salad.Node, entry salad.Node) (Process, error) {
	dec := d.decoder()

	decoded := dec.decodeProcesses(nodes, entry)
	if decoded.selected == nil {
		return nil, dec.errOr(nodeLoc(entry), "the node could not be decoded as a process")
	}

	err := dec.err()
	if err != nil {
		return nil, err
	}

	linkLocalRuns(decoded.procs)

	err = checkRunCycles(decoded.selected)
	if err != nil {
		return nil, err
	}

	return decoded.selected, nil
}

// decodedDocument holds all decoded processes and the selected entry process.
type decodedDocument struct {
	selected Process
	procs    []Process
}

// decodeProcesses decodes all nodes and identifies the entry process.
func (d *decoder) decodeProcesses(nodes []salad.Node, entry salad.Node) decodedDocument {
	decoded := decodedDocument{selected: nil, procs: make([]Process, 0, len(nodes))}

	for _, node := range nodes {
		process := d.process(node)
		if process == nil {
			continue
		}

		decoded.procs = append(decoded.procs, process)

		if node == entry {
			decoded.selected = process
		}
	}

	return decoded
}

// single decodes one process node.
func (d *decoder) single(node salad.Node) (Process, error) {
	process := d.process(node)
	if process == nil {
		return nil, d.errOr(nodeLoc(node), "the node could not be decoded as a process")
	}

	err := d.err()
	if err != nil {
		return nil, err
	}

	return process, nil
}

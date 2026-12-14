package cwlcore

import (
	"maps"
	"path/filepath"
	"testing"
)

// vocabularyTool is a tool declaring a namespace and two ontologies.
const vocabularyTool = `$namespaces: {edam: "http://edamontology.org/"}
$schemas: [EDAM.owl, "http://example.com/gx.ttl"]
class: CommandLineTool
baseCommand: echo
inputs: []
outputs: []
`

func TestProcessesRecordTheirDocumentsVocabulary(t *testing.T) {
	t.Parallel()

	wantSpaces := map[string]string{"edam": "http://edamontology.org/"}

	for _, version := range fetchVersions {
		t.Run(version, func(t *testing.T) {
			t.Parallel()

			process, err := testLoader(t).Load(t.Context(), []byte("cwlVersion: "+version+"\n"+vocabularyTool),
				"file:///vocab/tool.cwl")
			if err != nil {
				t.Fatalf("Load: %v", err)
			}

			base := process.Base()
			if !maps.Equal(base.Namespaces, wantSpaces) {
				t.Errorf("Namespaces = %v, want %v", base.Namespaces, wantSpaces)
			}

			if len(base.Schemas) != 2 {
				t.Errorf("Schemas = %v, want the two declared ontologies", base.Schemas)
			}
		})
	}
}

func TestAnExternalRunTargetRecordsItsOwnVocabulary(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeFixture(t, filepath.Join(dir, "tool.cwl"), "cwlVersion: v1.2\n"+vocabularyTool)
	writeFixture(t, filepath.Join(dir, "main.cwl"), `cwlVersion: v1.2
$namespaces: {gx: "http://galaxyproject.org/formats/"}
class: Workflow
inputs: []
outputs: []
steps: {s: {run: tool.cwl, in: [], out: []}}
`)

	process, err := fileLoader(t).LoadFile(t.Context(), filepath.Join(dir, "main.cwl"))
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}

	wf, ok := process.(*Workflow)
	if !ok {
		t.Fatalf("loaded %T, want a Workflow", process)
	}

	if _, has := wf.Namespaces["gx"]; !has || len(wf.Schemas) != 0 {
		t.Errorf("the workflow records %v and %v, want only its own gx prefix", wf.Namespaces, wf.Schemas)
	}

	run := wf.Steps[0].Run.Process.Base()
	if _, has := run.Namespaces["edam"]; !has || run.Namespaces["gx"] != "" || len(run.Schemas) != 2 {
		t.Errorf("the run target records %v and %v, want its own document's vocabulary", run.Namespaces, run.Schemas)
	}
}

func TestEveryGraphMemberRecordsTheVocabulary(t *testing.T) {
	t.Parallel()

	doc, err := testLoader(t).LoadDocument(t.Context(), []byte(`cwlVersion: v1.2
$namespaces: {edam: "http://edamontology.org/"}
$schemas: EDAM.owl
$graph:
  - {id: main, class: Workflow, inputs: [], outputs: [], steps: {s: {run: "#tool", in: [], out: []}}}
  - {id: tool, class: CommandLineTool, baseCommand: echo, inputs: [], outputs: []}
`), "file:///vocab/graph.cwl")
	if err != nil {
		t.Fatalf("LoadDocument: %v", err)
	}

	all, err := doc.DecodeAll()
	if err != nil {
		t.Fatalf("DecodeAll: %v", err)
	}

	for id, process := range all {
		base := process.Base()
		if base.Namespaces["edam"] == "" || len(base.Schemas) != 1 {
			t.Errorf("%s records %v and %v, want the document's vocabulary", id, base.Namespaces, base.Schemas)
		}
	}

	// Each process holds its own copy.
	for _, process := range all {
		process.Base().Namespaces["edam"] = "changed"
	}

	again, err := doc.Decode()
	if err != nil || again.Base().Namespaces["edam"] != "http://edamontology.org/" {
		t.Errorf("a decode after a caller changed a process's Namespaces sees %v (%v)", again.Base().Namespaces, err)
	}
}

func TestANodeDecodedOutsideADocumentRecordsNoVocabulary(t *testing.T) {
	t.Parallel()

	doc, err := testLoader(t).LoadDocument(t.Context(), []byte("cwlVersion: v1.2\n"+vocabularyTool),
		"file:///vocab/tool.cwl")
	if err != nil {
		t.Fatalf("LoadDocument: %v", err)
	}

	process, err := doc.Loader().DecodeNode(doc.Root())
	if err != nil {
		t.Fatalf("DecodeNode: %v", err)
	}

	if process.Base().Namespaces != nil || process.Base().Schemas != nil {
		t.Errorf(
			"a node decoded by the loader alone records %v and %v",
			process.Base().Namespaces,
			process.Base().Schemas,
		)
	}
}

package cwlexec

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// The run-time half of the fetch matrix: a document or job order naming a File or Directory on the local
// disk, run with no resolver and with one that refuses, must read nothing of it.

// filesCanary is the content of every canary on disk; a run that read one carries it in its output.
const filesCanary = "ZZCANARY-SECRET"

// refusingResolver records every path it is asked for and refuses them all.
type refusingResolver struct {
	mu    sync.Mutex
	paths []string
}

func (r *refusingResolver) ResolveOutputFS(path string) (fs.FS, string, error) {
	r.record(path)

	return nil, "", fmt.Errorf("%w: refused %s", ErrFileAccessDenied, path)
}

func (r *refusingResolver) ResolveOutputDirFS(path string) (fs.FS, error) {
	r.record(path)

	return nil, fmt.Errorf("%w: refused %s", ErrFileAccessDenied, path)
}

func (r *refusingResolver) record(path string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.paths = append(r.paths, path)
}

func (r *refusingResolver) asked() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return append([]string(nil), r.paths...)
}

// canaryTree writes a canary file, its .bai companion and a directory holding a canary, and returns the
// directory they are in.
func canaryTree(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()

	for _, name := range []string{"canary.txt", "canary.txt.bai", filepath.Join("tree", "inner.txt")} {
		path := filepath.Join(dir, name)

		err := os.MkdirAll(filepath.Dir(path), 0o750)
		if err == nil {
			err = os.WriteFile(path, []byte(filesCanary), 0o600)
		}

		if err != nil {
			t.Fatalf("writing %s: %v", name, err)
		}
	}

	return dir
}

// filesDocuments are documents whose run reads a value on disk, each built for the canary directory.
var filesDocuments = map[string]func(dir string) string{
	"step-input default with loadContents": func(dir string) string {
		return `cwlVersion: v1.2
class: Workflow
requirements: {InlineJavascriptRequirement: {}}
inputs: []
outputs: {text: {type: string, outputSource: read/text}}
steps:
  read:
    run:
      class: ExpressionTool
      inputs: {f: {type: File, loadContents: true}}
      outputs: {text: string}
      expression: '${return {"text": "c:" + inputs.f.contents + " size:" + inputs.f.size};}'
    in:
      f: {default: {class: File, location: "file://` + dir + `/canary.txt"}}
    out: [text]
`
	},
	"step-input Directory default with loadListing": func(dir string) string {
		return `cwlVersion: v1.2
class: Workflow
requirements: {InlineJavascriptRequirement: {}}
inputs: []
outputs: {names: {type: string, outputSource: list/names}}
steps:
  list:
    run:
      class: ExpressionTool
      requirements: {LoadListingRequirement: {loadListing: deep_listing}}
      inputs: {d: Directory}
      outputs: {names: string}
      expression: '${return {"names": JSON.stringify(inputs.d.listing)};}'
    in:
      d: {default: {class: Directory, location: "file://` + dir + `/tree"}}
    out: [names]
`
	},
}

// loadFilesDocument loads src with a loader that cannot fetch.
func loadFilesDocument(t *testing.T, src string) cwlcore.Process {
	t.Helper()

	loader, err := cwlcore.NewLoader()
	if err != nil {
		t.Fatalf("NewLoader: %v", err)
	}

	process, err := loader.Load(t.Context(), []byte(src), "file:///nonexistent/main.cwl")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	return process
}

func TestARunReadsNoValueWithoutAResolver(t *testing.T) {
	t.Parallel()

	dir := canaryTree(t)

	for name, doc := range filesDocuments {
		process := loadFilesDocument(t, doc(dir))

		configs := make(map[string]*Config, 4)
		configs["nil config"] = nil
		configs["no resolver"] = &Config{OutputResolver: nil}
		configs["refusing resolver"] = &Config{OutputResolver: &refusingResolver{}}
		configs["explicitly refusing"] = &Config{OutputResolver: DenyResolver()}

		for label, cfg := range configs {
			t.Run(name+"/"+label, func(t *testing.T) {
				t.Parallel()

				checkRunDenied(t, process, cfg)
			})
		}
	}
}

// checkRunDenied runs process and checks it failed with ErrFileAccessDenied, carrying no canary.
func checkRunDenied(t *testing.T, process cwlcore.Process, cfg *Config) {
	t.Helper()

	runner, err := NewRunner(t.Context(), process, NewRegistry(), cfg)
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	result, err := runner.Run(t.Context(), make(map[string]any))
	if strings.Contains(fmt.Sprint(result.Outputs, err), filesCanary) {
		t.Fatalf("the run read a canary: %v %v", result.Outputs, err)
	}

	if err == nil && result.Status == StatusSuccess {
		t.Fatalf("the run succeeded without reading its input: %v", result.Outputs)
	}

	if err != nil && !errors.Is(err, ErrFileAccessDenied) {
		t.Errorf("Run = %v, want it to wrap ErrFileAccessDenied", err)
	}

	if refusing, ok := cfg.resolverOrNil().(*refusingResolver); ok && len(refusing.asked()) == 0 {
		t.Error("the run never asked its resolver for the value")
	}
}

// resolverOrNil reads a possibly nil config's resolver.
func (c *Config) resolverOrNil() OutputResolver {
	if c == nil {
		return nil
	}

	return c.OutputResolver
}

// TestARootToolDefaultIsNotRead runs a tool whose own input default names a canary: the engine does not
// read a root process's defaults at all, with or without a resolver.
func TestARootToolDefaultIsNotRead(t *testing.T) {
	t.Parallel()

	dir := canaryTree(t)
	process := loadFilesDocument(t, `cwlVersion: v1.2
class: ExpressionTool
requirements: {InlineJavascriptRequirement: {}}
inputs:
  f: {type: File, loadContents: true, default: {class: File, location: "file://`+dir+`/canary.txt"}}
outputs: {text: string}
expression: '${return {"text": "c:" + inputs.f.contents};}'
`)

	for _, cfg := range []*Config{nil, {OutputResolver: &refusingResolver{}}} {
		runner, err := NewRunner(t.Context(), process, NewRegistry(), cfg)
		if err != nil {
			t.Fatalf("NewRunner: %v", err)
		}

		result, err := runner.Run(t.Context(), make(map[string]any))
		if strings.Contains(fmt.Sprint(result.Outputs, err), filesCanary) {
			t.Errorf("the run read a canary: %v %v", result.Outputs, err)
		}
	}
}

func TestTheLocalResolverReadsTheSameDocuments(t *testing.T) {
	t.Parallel()

	dir := canaryTree(t)

	for name, doc := range filesDocuments {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			checkRunReads(t, loadFilesDocument(t, doc(dir)))
		})
	}
}

// checkRunReads runs process through the local resolver and checks it read its value.
func checkRunReads(t *testing.T, process cwlcore.Process) {
	t.Helper()

	runner, err := NewRunner(t.Context(), process, NewRegistry(), &Config{OutputResolver: LocalResolver()})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	result, err := runner.Run(t.Context(), make(map[string]any))
	if err != nil || result.Status != StatusSuccess {
		t.Fatalf("Run = %v, %v", result.Status, err)
	}

	printed := fmt.Sprint(result.Outputs)
	if !strings.Contains(printed, filesCanary) && !strings.Contains(printed, "inner.txt") {
		t.Errorf("the local resolver did not read the value: %v", result.Outputs)
	}
}

// filesJobs are job orders naming values on disk, against the tool each needs, built for the canary
// directory.
var filesJobs = map[string]struct {
	tool func(dir string) string
	job  func(dir string) string
}{
	"a File": {
		tool: func(string) string { return "inputs: {f: File}\n" },
		job:  func(dir string) string { return "f: {class: File, location: \"file://" + dir + "/canary.txt\"}" },
	},
	"a File with loadContents": {
		tool: func(string) string { return "inputs: {f: {type: File, loadContents: true}}\n" },
		job:  func(dir string) string { return "f: {class: File, path: \"" + dir + "/canary.txt\"}" },
	},
	"a Directory with loadListing": {
		tool: func(string) string {
			return "requirements: {LoadListingRequirement: {loadListing: deep_listing}}\ninputs: {d: Directory}\n"
		},
		job: func(dir string) string { return "d: {class: Directory, location: \"file://" + dir + "/tree\"}" },
	},
	"a File with required secondaryFiles": {
		tool: func(string) string { return "inputs: {f: {type: File, secondaryFiles: [.bai]}}\n" },
		job:  func(dir string) string { return "f: {class: File, location: \"file://" + dir + "/canary.txt\"}" },
	},
	"a root default with loadContents": {
		tool: func(dir string) string {
			return "inputs: {f: {type: File, loadContents: true, default: {class: File, location: \"file://" + dir +
				"/canary.txt\"}}}\n"
		},
		job: func(string) string { return "{}" },
	},
	"a File with optional secondaryFiles": {
		tool: func(string) string {
			return "inputs: {f: {type: File, secondaryFiles: [{pattern: .bai, required: false}]}}\n"
		},
		job: func(dir string) string { return "f: {class: File, location: \"file://" + dir + "/canary.txt\"}" },
	},
}

func TestAJobOrderReadsNoValueWithoutAResolver(t *testing.T) {
	t.Parallel()

	dir := canaryTree(t)
	jobPath := filepath.Join(dir, "job.yml")

	for name, tc := range filesJobs {
		process := loadFilesDocument(t, "cwlVersion: v1.2\nclass: CommandLineTool\nbaseCommand: echo\noutputs: []\n"+
			tc.tool(dir))
		src := []byte(tc.job(dir))

		options := make(map[string][]JobOrderOption, 2)
		options["no resolver"] = nil
		options["refusing resolver"] = []JobOrderOption{WithJobFiles(&refusingResolver{})}

		for label, opts := range options {
			t.Run(name+"/"+label, func(t *testing.T) {
				t.Parallel()

				checkJobDenied(t, jobPath, src, process, opts)
			})
		}

		t.Run(name+"/local", func(t *testing.T) {
			t.Parallel()

			_, err := ParseJobOrder(t.Context(), jobPath, src, process, WithJobFiles(LocalResolver()))
			if err != nil {
				t.Errorf("ParseJobOrder with the local resolver: %v", err)
			}
		})
	}
}

// checkJobDenied parses a job order with opts and checks it failed with ErrFileAccessDenied, reading no
// canary.
func checkJobDenied(t *testing.T, jobPath string, src []byte, process cwlcore.Process, opts []JobOrderOption) {
	t.Helper()

	values, err := ParseJobOrder(t.Context(), jobPath, src, process, opts...)
	if strings.Contains(fmt.Sprint(values, err), filesCanary) {
		t.Fatalf("the job order read a canary: %v %v", values, err)
	}

	if !errors.Is(err, ErrFileAccessDenied) {
		t.Errorf("ParseJobOrder = %v, %v, want ErrFileAccessDenied", values, err)
	}
}

// TestASecondaryFileIsAskedForThroughTheResolver serves the primary File from memory and refuses
// everything else: discovering its secondaryFiles must ask the resolver, and fail on the refusal, even
// for an optional pattern, rather than reading the disk or calling the companion absent.
func TestASecondaryFileIsAskedForThroughTheResolver(t *testing.T) {
	t.Parallel()

	dir := canaryTree(t)
	primary := filepath.Join(dir, "canary.txt")

	for _, name := range []string{"a File with required secondaryFiles", "a File with optional secondaryFiles"} {
		tc := filesJobs[name]

		t.Run(name, func(t *testing.T) {
			t.Parallel()

			process := loadFilesDocument(t, "cwlVersion: v1.2\nclass: CommandLineTool\nbaseCommand: echo\n"+
				"outputs: []\n"+tc.tool(dir))
			files := &primaryOnly{primary: primary, refusing: refusingResolver{}}

			_, err := ParseJobOrder(t.Context(), filepath.Join(dir, "job.yml"), []byte(tc.job(dir)), process,
				WithJobFiles(files))
			if !errors.Is(err, ErrFileAccessDenied) {
				t.Errorf("ParseJobOrder = %v, want the companion's refusal", err)
			}

			if asked := files.refusing.asked(); len(asked) == 0 || !strings.HasSuffix(asked[0], ".bai") {
				t.Errorf("the resolver was asked for %v, want the .bai companion", asked)
			}
		})
	}
}

// primaryOnly serves one file from memory and refuses every other path.
type primaryOnly struct {
	primary  string
	refusing refusingResolver
}

func (p *primaryOnly) ResolveOutputFS(path string) (fs.FS, string, error) {
	if path == p.primary {
		return memFile("primary"), "f", nil
	}

	return p.refusing.ResolveOutputFS(path)
}

func (p *primaryOnly) ResolveOutputDirFS(path string) (fs.FS, error) {
	return p.refusing.ResolveOutputDirFS(path)
}

// memFile is an FS holding one file, "f", with the given content.
func memFile(content string) fs.FS {
	return fstest.MapFS{"f": &fstest.MapFile{Data: []byte(content)}}
}

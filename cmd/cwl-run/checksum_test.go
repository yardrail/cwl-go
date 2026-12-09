package main

import (
	"fmt"
	"testing"
)

// directoryTool writes a Directory output holding one file, f.
const directoryTool = "directory_output.cwl"

// TestRunNoComputeChecksumLeavesTheChecksumOut covers -no-compute-checksum on a tool and on a tool
// nested two workflows deep: each output File keeps its size and has no checksum, while without the
// flag it has both.
func TestRunNoComputeChecksumLeavesTheChecksumOut(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		document string
		port     string
	}{
		"a tool":                  {document: echoTool, port: "out"},
		"a tool in a subworkflow": {document: nestedWorkflow, port: "result"},
	}

	for name, testCase := range cases {
		for _, flags := range [][]string{nil, {"-no-compute-checksum"}} {
			t.Run(fmt.Sprintf("%s, flags %v", name, flags), func(t *testing.T) {
				t.Parallel()
				requireChecksumFlagHonoured(t, testCase.document, testCase.port, flags)
			})
		}
	}
}

// requireChecksumFlagHonoured runs document with flags, which are none or -no-compute-checksum, and
// checks the File on port carries a checksum exactly when the flag was not given.
func requireChecksumFlagHonoured(t *testing.T, document, port string, flags []string) {
	t.Helper()

	skip := len(flags) > 0

	got := exerciseIn(t, t.TempDir(), append(flags, fixture(document))...)
	if got.err != nil {
		t.Fatalf("run: %v\n%s", got.err, got.stderr)
	}

	file, ok := got.outputs(t)[port].(map[string]any)
	if !ok {
		t.Fatalf("%s = %v, want a File object", port, got.outputs(t)[port])
	}

	if _, hashed := file["checksum"]; hashed == skip {
		t.Errorf("File = %v, want a checksum only without the flag", file)
	}

	if file["size"] != float64(len("hello\n")) {
		t.Errorf("size = %v, want %d", file["size"], len("hello\n"))
	}
}

// TestRunNoComputeChecksumLeavesADirectoryListingUnhashed covers -no-compute-checksum on a tool's
// Directory output, whose listing the run fills in as it assembles its own output object: the listed
// File keeps its size and has no checksum, while without the flag it has both.
func TestRunNoComputeChecksumLeavesADirectoryListingUnhashed(t *testing.T) {
	t.Parallel()

	for _, flags := range [][]string{nil, {"-no-compute-checksum"}} {
		t.Run(fmt.Sprintf("flags %v", flags), func(t *testing.T) {
			t.Parallel()

			skip := len(flags) > 0

			got := exerciseIn(t, t.TempDir(), append(flags, fixture(directoryTool))...)
			if got.err != nil {
				t.Fatalf("run: %v\n%s", got.err, got.stderr)
			}

			listed := listedFile(t, got.outputs(t)["d"])

			if _, hashed := listed["checksum"]; hashed == skip {
				t.Errorf("listed File = %v, want a checksum only without the flag", listed)
			}

			if listed["size"] != float64(len("hello\n")) {
				t.Errorf("size = %v, want %d", listed["size"], len("hello\n"))
			}
		})
	}
}

// listedFile requires value to be a Directory object listing exactly one File object and returns it.
func listedFile(t *testing.T, value any) map[string]any {
	t.Helper()

	dir, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("d = %v, want a Directory object", value)
	}

	listing, ok := dir["listing"].([]any)
	if !ok || len(listing) != 1 {
		t.Fatalf("listing = %v, want one entry", dir["listing"])
	}

	file, ok := listing[0].(map[string]any)
	if !ok || file["class"] != classFile {
		t.Fatalf("listing[0] = %v, want a File object", listing[0])
	}

	return file
}

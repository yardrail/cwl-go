package conformance

import (
	"path/filepath"
	"testing"

	conf "github.com/yardrail/cwl-go/pkg/cwlcore/conformance"
	"github.com/yardrail/cwl-go/pkg/cwlexec"
)

// loopExtRoot is the vendored cwltool:Loop extension suite.
const loopExtRoot = "testdata/loop-ext"

// TestInProcessLoopExtension runs cwltool's loop extension tests, transcribed into a cwltest
// manifest, through the in-process driver with the extension enabled. Unlike the CWL corpus it is
// vendored, so it always runs, and it gates: every entry must pass.
func TestInProcessLoopExtension(t *testing.T) {
	t.Parallel()

	entries, err := conf.LoadEntries(loopExtRoot)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}

	root, err := filepath.Abs(loopExtRoot)
	if err != nil {
		t.Fatalf("filepath.Abs: %v", err)
	}

	results := runSuite(t.Context(), root, entries, runOptions{enableExt: true})
	sets := partition(results)

	t.Logf("loop extension: %d/%d passed", len(sets[outcomePass]), len(entries))

	for _, judged := range results {
		if judged.outcome != outcomePass {
			t.Errorf("%s %s: %s", judged.outcome, judged.id, judged.reason)
		}
	}
}

// TestLoopExtensionNeedsEnabling is cwltool's test_validate_loop_fail_no_ext: without the extension a
// loop document does not load.
func TestLoopExtensionNeedsEnabling(t *testing.T) {
	t.Parallel()

	path := filepath.Join(loopExtRoot, "single-var-loop.cwl")

	for _, enabled := range []bool{false, true} {
		run := &invocation{
			process:   path,
			job:       filepath.Join(loopExtRoot, "single-var-loop-job.yml"),
			outDir:    t.TempDir(),
			baseDir:   loopExtRoot,
			enableExt: enabled,
		}

		_, err := produce(t.Context(), run)
		if (err == nil) != enabled {
			t.Errorf("enableExt %v: produce error = %v", enabled, err)
		}
	}

	if got := ExitStatus(cwlexec.ErrLoopLimit); got != ExitFailure {
		t.Errorf("ExitStatus(ErrLoopLimit) = %d, want %d", got, ExitFailure)
	}
}

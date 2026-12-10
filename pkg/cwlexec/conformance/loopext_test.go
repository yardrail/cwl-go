package conformance

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
	conf "github.com/yardrail/cwl-go/pkg/cwlcore/conformance"
	"github.com/yardrail/cwl-go/pkg/cwlexec"
	"github.com/yardrail/cwl-go/pkg/salad"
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

// loopFailure is why a should_fail entry of the loop suite must fail: an error it wraps, when the failure
// has a sentinel, and text its rendered error tree must contain.
type loopFailure struct {
	is   error
	text string
}

// loopFailures maps every should_fail entry of the loop suite to the failure it must produce, so that an
// entry cannot pass by failing for an unrelated reason.
var loopFailures = map[string]loopFailure{
	"loop_single_variable_no_iteration": {
		text: `output "o1": output value does not match its declared type: want int, got null`,
	},
	"loop_fail_scatter":              {is: cwlcore.ErrInvalidLoop, text: "also declares scatter"},
	"loop_fail_when":                 {is: cwlcore.ErrInvalidLoop, text: "also declares when"},
	"loop_fail_no_loop_when":         {text: `the required field "loopWhen" is missing`},
	"loop_fail_on_workflow":          {is: cwlcore.ErrInvalidLoop, text: "not a process's requirements"},
	"loop_fail_on_command_line_tool": {is: cwlcore.ErrInvalidLoop, text: "not a process's requirements"},
	// Upstream's document also has an unresolvable outputSource, which fails first, in cwltool too. The
	// rule it is named for is covered by TestLoadLoopRejects in pkg/cwlcore.
	"loop_fail_on_expression_tool":           {text: "unresolved links"},
	"loop_fail_on_hint":                      {is: cwlcore.ErrInvalidLoop, text: "not hints"},
	"loop_fail_loop_when_exception":          {is: cwlcore.ErrExpressionEval, text: "loopWhen before iteration 1"},
	"loop_fail_non_boolean_loop_when":        {is: cwlexec.ErrWhenNotBoolean, text: "loopWhen before iteration 1"},
	"loop_fail_non_boolean_loop_second_when": {is: cwlexec.ErrWhenNotBoolean, text: "loopWhen before iteration 2"},
	"loop_value_from_fail_no_requirement": {
		is: cwlexec.ErrRequirementNotInScope, text: "StepInputExpressionRequirement",
	},
	"multi_source_loop_input_fail_no_requirement": {
		is: cwlexec.ErrRequirementNotInScope, text: "MultipleInputFeatureRequirement",
	},
}

// TestLoopExtensionFailuresAreTheIntendedOnes runs every should_fail entry of the loop suite and checks it
// fails the way its entry says, not merely that it fails.
func TestLoopExtensionFailuresAreTheIntendedOnes(t *testing.T) {
	t.Parallel()

	entries, err := conf.LoadEntries(loopExtRoot)
	if err != nil {
		t.Fatalf("LoadEntries: %v", err)
	}

	checked := 0

	for index := range entries {
		entry := &entries[index]
		if !entry.ShouldFail {
			continue
		}

		want, known := loopFailures[entry.ID]
		if !known {
			t.Errorf("%s: should_fail entry with no expected failure in loopFailures", entry.ID)

			continue
		}

		checked++

		assertLoopFailure(t, entry, want)
	}

	if checked != len(loopFailures) {
		t.Errorf("checked %d should_fail entries, loopFailures names %d", checked, len(loopFailures))
	}
}

// assertLoopFailure runs one should_fail entry and checks its error against want.
func assertLoopFailure(t *testing.T, entry *conf.Entry, want loopFailure) {
	t.Helper()

	_, err := produce(t.Context(), &invocation{
		process:   filepath.Join(loopExtRoot, filepath.FromSlash(entry.Tool)),
		job:       jobPath(loopExtRoot, entry.Job),
		outDir:    t.TempDir(),
		baseDir:   loopExtRoot,
		enableExt: true,
	})
	if err == nil {
		t.Errorf("%s: the run succeeded", entry.ID)

		return
	}

	if want.is != nil && !errors.Is(err, want.is) {
		t.Errorf("%s: error = %v, want one wrapping %v", entry.ID, err, want.is)
	}

	rendered := err.Error()
	if tree, ok := errors.AsType[*salad.Error](err); ok {
		rendered = tree.Pretty()
	}

	if !strings.Contains(rendered, want.text) {
		t.Errorf("%s: error does not mention %q:\n%s", entry.ID, want.text, rendered)
	}
}

package main

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

const loopFixture = "testdata/loop.cwl"

func TestEnableExtDumpsTheLoop(t *testing.T) {
	t.Parallel()

	got := dump(t, "-enable-ext", formatFlag, "text", loopFixture)
	requireContains(t, got, []string{
		"loopWhen: $(inputs.n < 10)",
		"outputMethod: " + string(cwlcore.LoopAllIterations),
		"loop.cwl#increment/n",
		"loopSource:",
		"loop.cwl#increment/next",
		"default: 0",
	})

	// Every stage that loads the document accepts the loop under the flag.
	for _, stage := range []Stage{StageResolved, StageGraph, StageScope} {
		dump(t, "-enable-ext", stageFlag, string(stage), loopFixture)
	}
}

func TestLoopNeedsEnableExt(t *testing.T) {
	t.Parallel()

	got := exercise(t, loopFixture)
	if got.err == nil || errors.Is(got.err, errUsage) {
		t.Fatalf("run error = %v, want the document refused", got.err)
	}

	requireContains(t, got.stderr, []string{cwlcore.ClassLoop})
}

// TestGraphStageLiftsTheLoop is the regression test for the graph stage dropping the loop: it decoded
// with no extensions, so the loop stayed a raw requirement on the step. Its dump of the step must now
// equal the typed stage's.
func TestGraphStageLiftsTheLoop(t *testing.T) {
	t.Parallel()

	graph := dump(t, "-enable-ext", stageFlag, string(StageGraph), formatFlag, "json", loopFixture)
	typed := dump(t, "-enable-ext", stageFlag, string(StageTyped), formatFlag, "json", loopFixture)

	requireContains(t, graph, []string{`"loopWhen"`})

	if strings.Contains(graph, cwlcore.ClassLoop) {
		t.Errorf("the graph stage kept the loop as a raw %s requirement:\n%s", cwlcore.ClassLoop, graph)
	}

	var (
		dumped struct {
			Processes []any `json:"processes"`
		}
		process any
	)

	err := json.Unmarshal([]byte(graph), &dumped)
	if err != nil {
		t.Fatalf("decoding the graph dump: %v", err)
	}

	err = json.Unmarshal([]byte(typed), &process)
	if err != nil {
		t.Fatalf("decoding the typed dump: %v", err)
	}

	if len(dumped.Processes) != 1 || !reflect.DeepEqual(dumped.Processes[0], process) {
		t.Errorf("the graph stage's process differs from the typed stage's\ngraph: %s\ntyped: %s", graph, typed)
	}
}

// loopStage says how one stage treats the loop fixture.
type loopStage struct {
	// validates: the stage loads the document against the schema, so it refuses a loop without the flag.
	validates bool
	// decodes: the stage decodes the document, so under the flag no raw Loop requirement may survive.
	decodes bool
	// dumpsSteps: the stage's dump includes the steps, so the lifted loop must show.
	dumpsSteps bool
}

// loopStages has one row per stage. A stage missing here fails TestEveryStageHonorsEnableExt, so a new
// stage cannot skip the loop extension unnoticed.
var loopStages = map[Stage]loopStage{
	StageParsed:   {validates: false, decodes: false, dumpsSteps: false},
	StageResolved: {validates: true, decodes: false, dumpsSteps: false},
	StageTyped:    {validates: true, decodes: true, dumpsSteps: true},
	StageGraph:    {validates: true, decodes: true, dumpsSteps: true},
	StageScope:    {validates: true, decodes: true, dumpsSteps: false},
}

func TestEveryStageHonorsEnableExt(t *testing.T) {
	t.Parallel()

	for _, stage := range stageOrder {
		row, ok := loopStages[stage]
		if !ok {
			t.Errorf("stage %q has no row in loopStages; say how it treats the loop extension", stage)

			continue
		}

		t.Run(string(stage), func(t *testing.T) {
			t.Parallel()

			checkLoopStage(t, stage, row)
		})
	}
}

// checkLoopStage dumps the loop fixture at stage with and without -enable-ext.
func checkLoopStage(t *testing.T, stage Stage, row loopStage) {
	t.Helper()

	without := exercise(t, stageFlag, string(stage), formatFlag, "text", loopFixture)
	if row.validates != (without.err != nil) {
		t.Errorf("without -enable-ext: error = %v, want refused = %t", without.err, row.validates)
	}

	with := dump(t, "-enable-ext", stageFlag, string(stage), formatFlag, "text", loopFixture)

	if row.decodes && strings.Contains(with, cwlcore.ClassLoop) {
		t.Errorf("with -enable-ext the dump keeps a raw %s requirement:\n%s", cwlcore.ClassLoop, with)
	}

	if row.dumpsSteps {
		requireContains(t, with, []string{"loopWhen: $(inputs.n < 10)"})
	}
}

// TestAnOlderDocumentsLoopIsRefusedAtEveryDecodingStage checks that every stage that decodes refuses a
// loop requirement in a v1.0 document, with and without -enable-ext, instead of keeping it raw.
func TestAnOlderDocumentsLoopIsRefusedAtEveryDecodingStage(t *testing.T) {
	t.Parallel()

	const older = "testdata/loop_v1_0.cwl"

	for _, stage := range stageOrder {
		if !loopStages[stage].decodes {
			continue
		}

		checkOlderLoop(t, []string{stageFlag, string(stage), older}, "applies to CWL v1.2 documents only")
		checkOlderLoop(
			t,
			[]string{"-enable-ext", stageFlag, string(stage), older},
			"applies to CWL v1.2 documents only",
		)
	}
}

// checkOlderLoop runs the tool and checks it refuses the document with ErrInvalidLoop, saying reason.
func checkOlderLoop(t *testing.T, args []string, reason string) {
	t.Helper()

	got := exercise(t, args...)
	if !errors.Is(got.err, cwlcore.ErrInvalidLoop) || !strings.Contains(got.stderr, reason) {
		t.Errorf("%v: error = %v, want ErrInvalidLoop saying %q\n%s", args, got.err, reason, got.stderr)
	}
}

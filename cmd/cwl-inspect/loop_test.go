package main

import (
	"errors"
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

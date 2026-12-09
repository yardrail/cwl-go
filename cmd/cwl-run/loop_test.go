package main

import (
	"errors"
	"testing"

	"github.com/yardrail/cwl-go/pkg/cwlexec"
)

// loopFixture counts from start to 10 under the cwltool:Loop extension.
const (
	loopFixture = "loop.cwl"
	loopJob     = "loop_job.yml"
	flagExt     = "-enable-ext"
)

func TestRunLoopNeedsEnableExt(t *testing.T) {
	t.Parallel()

	got := exerciseIn(t, t.TempDir(), fixture(loopFixture), fixture(loopJob))
	if got.err == nil {
		t.Fatalf("run accepted a loop without -enable-ext:\n%s", got.stdout)
	}

	if status := exitStatus(got.err); status != 1 {
		t.Errorf("exit status = %d, want 1", status)
	}
}

func TestRunLoopWithEnableExt(t *testing.T) {
	t.Parallel()

	got := exerciseIn(t, t.TempDir(), flagExt, fixture(loopFixture), fixture(loopJob))
	if got.err != nil {
		t.Fatalf("run: %v\n%s", got.err, got.stderr)
	}

	if count := got.outputs(t)["count"]; count != float64(10) {
		t.Errorf("count = %v, want 10", count)
	}
}

func TestRunMaxLoopIterationsReachesTheRun(t *testing.T) {
	t.Parallel()

	tests := []struct {
		wantErr error
		name    string
		limit   string
	}{
		{name: "below what the loop needs", limit: "-max-loop-iterations=3", wantErr: cwlexec.ErrLoopLimit},
		{name: "exactly what the loop needs", limit: "-max-loop-iterations=9"},
		{name: "no limit", limit: "-max-loop-iterations=-1"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := exerciseIn(t, t.TempDir(), flagExt, tc.limit, fixture(loopFixture), fixture(loopJob))
			if !errors.Is(got.err, tc.wantErr) || (tc.wantErr == nil) != (got.err == nil) {
				t.Fatalf("run error = %v, want %v\n%s", got.err, tc.wantErr, got.stderr)
			}
		})
	}
}

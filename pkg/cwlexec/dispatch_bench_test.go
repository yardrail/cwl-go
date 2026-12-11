package cwlexec

import (
	"context"
	"strconv"
	"testing"
)

// benchmarkShards is how wide the scatter over a subworkflow is in BenchmarkPendingMountsAWideScatter.
const benchmarkShards = 500

// BenchmarkPendingMountsAWideScatter measures the first Pending of a run that scatters benchmarkShards ways
// over a two-level subworkflow: Pending builds every shard's nested runners and plans, on the goroutine
// that calls it, before it hands out the first invocation.
func BenchmarkPendingMountsAWideScatter(b *testing.B) {
	shards := make([]any, 0, benchmarkShards)
	for shard := range benchmarkShards {
		shards = append(shards, shard)
	}

	spec := outerSpec(subWorkflow(midURI, subWorkflow(innerURI, nil)), []string{subIn})
	inputs := object(subIn, shards)

	executor := func(loop *DispatchLoop) error {
		b.StartTimer()

		pending := loop.Pending()

		b.StopTimer()

		if len(pending) != benchmarkShards {
			b.Fatalf("first Pending handed out %d invocations, want %d", len(pending), benchmarkShards)
		}

		for _, invocation := range pending {
			result, err := invocation.Run(context.Background())
			loop.Complete(invocation.ID(), result, err)
		}

		return serialExecutor()(loop)
	}

	registry := testRegistry(echoLeafCall)

	runner, err := NewRunner(context.Background(), buildWorkflow(spec), registry, &Config{ExecuteFunc: executor})
	if err != nil {
		b.Fatalf("NewRunner: %v", err)
	}

	b.ReportAllocs()
	b.StopTimer()

	for range b.N {
		_, err := runner.Run(context.Background(), inputs)
		if err != nil {
			b.Fatalf("Run: %v", err)
		}
	}
}

// BenchmarkWideScatterOverASubworkflow measures whole runs, on the default goroutine loop, of a scatter over
// a two-level subworkflow at several widths: the cost of driving many mounted nested runs to completion, one
// completion at a time.
func BenchmarkWideScatterOverASubworkflow(b *testing.B) {
	for _, width := range []int{500, 2000, 8000} {
		b.Run(strconv.Itoa(width), func(b *testing.B) {
			wide := wideScatter(b, width)

			b.ReportAllocs()

			for b.Loop() {
				_, err := wide.runner.Run(context.Background(), wide.inputs)
				if err != nil {
					b.Fatalf("Run: %v", err)
				}
			}
		})
	}
}

// wideRun is a runner and the inputs to run it with.
type wideRun struct {
	runner *Runner
	inputs map[string]any
}

// wideScatter is a runner over a width-way scatter over a two-level subworkflow, and its inputs.
func wideScatter(b *testing.B, width int) wideRun {
	b.Helper()

	shards := make([]any, 0, width)
	for shard := range width {
		shards = append(shards, shard)
	}

	spec := outerSpec(subWorkflow(midURI, subWorkflow(innerURI, nil)), []string{subIn})

	runner, err := NewRunner(context.Background(), buildWorkflow(spec), testRegistry(echoLeafCall), nil)
	if err != nil {
		b.Fatalf("NewRunner: %v", err)
	}

	return wideRun{runner: runner, inputs: object(subIn, shards)}
}

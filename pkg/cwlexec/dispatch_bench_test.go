package cwlexec

import (
	"context"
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

package cwlexec

import (
	"fmt"
	"slices"
	"testing"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// leafSpec is a step reading x from source and publishing a.
func leafSpec(name, source string) stepSpec {
	return stepSpec{name: name, in: []inSpec{{name: subIn, sources: []string{source}}}, out: []string{portA}}
}

// fanWorkflow is a nested workflow p -> q1, q2 whose output reads only q1.
func fanWorkflow() *cwlcore.Workflow {
	return buildWorkflow(&wfSpec{
		inputs:  []string{subIn},
		steps:   []stepSpec{leafSpec("p", subIn), leafSpec("q1", "p/"+portA), leafSpec("q2", "p/"+portA)},
		outputs: []outSpec{{name: portA, sources: []string{"q1/" + portA}}},
	})
}

// sideWorkflow is a nested workflow with two independent steps, inner and side, whose output reads only inner.
func sideWorkflow() *cwlcore.Workflow {
	return buildWorkflow(&wfSpec{
		inputs:  []string{subIn},
		steps:   []stepSpec{leafSpec(subStep, subIn), leafSpec("side", subIn)},
		outputs: []outSpec{{name: portA, sources: []string{subStep + "/" + portA}}},
	})
}

// threeStepWorkflow is a nested workflow a -> b, c whose output reads b.
func threeStepWorkflow() *cwlcore.Workflow {
	return buildWorkflow(&wfSpec{
		inputs:  []string{subIn},
		steps:   []stepSpec{leafSpec("a", subIn), leafSpec("b", "a/"+portA), leafSpec("c", "a/"+portA)},
		outputs: []outSpec{{name: portA, sources: []string{"b/" + portA}}},
	})
}

// shardsWorkflow is a nested workflow that scatters over x into run, publishing the gathered a.
func shardsWorkflow(run cwlcore.Process) *cwlcore.Workflow {
	return buildWorkflow(&wfSpec{
		inputs: []string{subIn},
		steps: []stepSpec{{
			name: stepShards, run: run, scatter: []string{subIn},
			in: []inSpec{{name: subIn, sources: []string{subIn}}}, out: []string{portA},
		}},
		outputs: []outSpec{{name: portA, sources: []string{stepShards + "/" + portA}}},
	})
}

// threeStepCalls lists the handler calls of threeStepWorkflow scattered four ways under prefix.
func threeStepCalls(prefix string) []string {
	calls := make([]string, 0, 12)

	for shard := range 4 {
		for _, step := range []string{"a", "b", "c"} {
			calls = append(calls, fmt.Sprintf("%s[%d]/%s", prefix, shard, step))
		}
	}

	slices.Sort(calls)

	return calls
}

// capacityFixture is a document whose nested runs are wider than the caps it is run under, with its final
// output and every handler call it must make.
type capacityFixture struct {
	spec      *wfSpec
	inputs    map[string]any
	wantFinal any
	name      string
	wantCalls []string
}

// capacityFixtures are run under MaxParallel 1 and 2, below the breadth of what they mount.
func capacityFixtures() []capacityFixture {
	return []capacityFixture{
		{
			name: "scatter of 3 over a subworkflow", spec: outerSpec(subWorkflow(subURI, nil), []string{subIn}),
			inputs:    object(subIn, list("a", "b", "c")),
			wantFinal: list("a", "b", "c"),
			wantCalls: []string{"nested[0]/inner", "nested[1]/inner", "nested[2]/inner"},
		},
		{
			name: "plain step before a subworkflow step",
			spec: &wfSpec{
				inputs: []string{subIn},
				steps: []stepSpec{
					leafSpec(cltSolo, subIn),
					{
						name: stepNested,
						run:  subWorkflow(subURI, nil),
						in:   []inSpec{{name: subIn, sources: []string{subIn}}},
						out:  []string{portA},
					},
				},
				outputs: []outSpec{{name: portFinal, sources: []string{stepNested + "/" + portA}}},
			},
			inputs: object(subIn, valueOne), wantFinal: valueOne,
			wantCalls: []string{pathNestedInner, cltSolo},
		},
		{
			name: "sibling subworkflows, one with a step that feeds no output",
			spec: &wfSpec{
				inputs: []string{subIn},
				steps: []stepSpec{
					{
						name: stepFirst,
						run:  fanWorkflow(),
						in:   []inSpec{{name: subIn, sources: []string{subIn}}},
						out:  []string{portA},
					},
					{
						name: stepSecond,
						run:  sideWorkflow(),
						in:   []inSpec{{name: subIn, sources: []string{subIn}}},
						out:  []string{portA},
					},
				},
				outputs: []outSpec{{name: portFinal, sources: []string{"second/" + portA}}},
			},
			inputs: object(subIn, valueOne), wantFinal: valueOne,
			wantCalls: []string{"first/p", "first/q1", "first/q2", "second/inner", "second/side"},
		},
		{
			name: "four three-step shards at the top", spec: outerSpec(threeStepWorkflow(), []string{subIn}),
			inputs: object(subIn, list("w", "x", "y", "z")), wantFinal: list("w", "x", "y", "z"),
			wantCalls: threeStepCalls(stepNested),
		},
		{
			name: "four three-step shards one level down", spec: outerSpec(shardsWorkflow(threeStepWorkflow()), nil),
			inputs: object(subIn, list("w", "x", "y", "z")), wantFinal: list("w", "x", "y", "z"),
			wantCalls: threeStepCalls(stepNested + "/" + stepShards),
		},
		{
			name:   "four three-step shards two levels down",
			spec:   outerSpec(subWorkflow(midURI, shardsWorkflow(threeStepWorkflow())), nil),
			inputs: object(subIn, list("w", "x", "y", "z")), wantFinal: list("w", "x", "y", "z"),
			wantCalls: threeStepCalls(stepNested + "/inner/" + stepShards),
		},
	}
}

// TestCapBelowMountedBreadth pins that a nested run whose ready work is held back by MaxParallel is not
// taken for finished: every step runs, and the run succeeds with the right outputs, under every executor.
func TestCapBelowMountedBreadth(t *testing.T) {
	t.Parallel()

	shapes := append([]executorShape{{name: shapeDefaultLoop, build: nil}}, executorShapes()...)

	for _, fixture := range capacityFixtures() {
		for _, limit := range []int{1, 2, 3} {
			for _, shape := range shapes {
				t.Run(fmt.Sprintf("%s, MaxParallel %d, %s", fixture.name, limit, shape.name), func(t *testing.T) {
					t.Parallel()

					recorder := &callRecorder{}
					registry := testRegistry(recorder.wrap(echoLeafCall))
					cfg := shapeConfig(shape, &Config{MaxParallel: limit})

					result := runWithin(t, mustRunner(t, fixture.spec, registry, cfg), fixture.inputs)

					assertDeepEqual(t, "handler calls", recorder.sorted(), fixture.wantCalls)
					assertDeepEqual(t, "final", result.Outputs[portFinal], fixture.wantFinal)
				})
			}
		}
	}
}

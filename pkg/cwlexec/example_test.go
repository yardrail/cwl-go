package cwlexec_test

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
	"github.com/yardrail/cwl-go/pkg/cwlexec"
)

// refineDocument loops a workflow while n < 3. Each iteration runs review, an Operation the host implements
// by waiting for a person, then bump, which adds one to the n review approved.
const refineDocument = `
cwlVersion: v1.2
class: Workflow
$namespaces:
  cwltool: "http://commonwl.org/cwltool#"
requirements:
  SubworkflowFeatureRequirement: {}
  InlineJavascriptRequirement: {}
inputs:
  n: int
outputs:
  final:
    type: int
    outputSource: refine/next
steps:
  refine:
    in: {n: n}
    out: [next]
    requirements:
      cwltool:Loop:
        loopWhen: $(inputs.n < 3)
        loop: {n: next}
        outputMethod: last
    run:
      class: Workflow
      inputs: {n: int}
      outputs:
        next: {type: int, outputSource: bump/next}
      steps:
        review:
          in: {n: n}
          out: [approved]
          run:
            class: Operation
            inputs: {n: int}
            outputs: {approved: int}
        bump:
          in: {n: review/approved}
          out: [next]
          run:
            class: ExpressionTool
            inputs: {n: int}
            outputs: {next: int}
            expression: "$({next: inputs.n + 1})"
`

// Example_resumeNested runs a loop whose body is a workflow with a step that suspends. Every iteration's
// review is listed by its full path, and answered by path with [cwlexec.Suspension.Resumed]; the nested
// run, and then the loop, continue from there.
func Example_resumeNested() {
	ctx := context.Background()

	loader, err := cwlcore.NewLoader(cwlcore.WithExtensions(cwlcore.Loop()))
	if err != nil {
		panic(err)
	}

	process, err := loader.Load(ctx, []byte(refineDocument), "file:///refine.cwl")
	if err != nil {
		panic(err)
	}

	registry := cwlexec.NewRegistry()
	registry.Register(cwlexec.Class(cwlcore.ClassOperation), cwlexec.HandlerFunc(
		func(_ context.Context, call *cwlexec.StepCall) (cwlexec.Result, error) {
			// The payload tells the reviewer what to approve.
			payload, encodeErr := json.Marshal(call.Inputs["n"])
			if encodeErr != nil {
				return cwlexec.PermanentFail(encodeErr)
			}

			return call.Suspend("await-review", payload)
		}))

	runner, err := cwlexec.NewRunner(ctx, process, registry, nil)
	if err != nil {
		panic(err)
	}

	result, err := runner.Run(ctx, map[string]any{"n": 0})

	for err == nil && result.Status == cwlexec.StatusSuspended {
		// A host persists the state as JSON between the two calls.
		result, err = runner.Resume(ctx, result.State, approveAll(result.Suspensions))
	}

	if err != nil {
		panic(err)
	}

	fmt.Println("final:", result.Outputs["final"])

	// Output:
	// refine#1/review waits on await-review for 0
	// refine#2/review waits on await-review for 1
	// refine#3/review waits on await-review for 2
	// final: 3
}

// approveAll prints each suspension's path and approves the n it carries, answering it by its path.
func approveAll(suspensions []cwlexec.Suspension) []cwlexec.ResumedStep {
	answers := make([]cwlexec.ResumedStep, 0, len(suspensions))

	for index := range suspensions {
		waiting := &suspensions[index]
		fmt.Printf("%s waits on %s for %s\n", waiting.Path(), waiting.Token, waiting.Payload)

		var approved any

		err := json.Unmarshal(waiting.Payload, &approved)
		if err != nil {
			panic(err)
		}

		answers = append(answers, waiting.Resumed(cwlexec.StatusSuccess, map[string]any{"approved": approved}))
	}

	return answers
}

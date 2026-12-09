package cwlexec

import (
	"errors"
	"testing"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

func TestPlanRefusesALoopItCannotRunYet(t *testing.T) {
	t.Parallel()

	workflow := buildWorkflow(&wfSpec{
		inputs:  []string{"n"},
		steps:   []stepSpec{{name: "iter", in: []inSpec{{name: "n", sources: []string{"n"}}}, out: []string{portA}}},
		outputs: []outSpec{{name: portFinal, sources: []string{"iter/" + portA}}},
	})
	workflow.Steps[0].Loop = &cwlcore.StepLoop{
		When:   "$(inputs.n < 3)",
		Inputs: []cwlcore.LoopInput{{ID: wfID("iter/n"), Source: []string{wfID("iter/" + portA)}}},
	}

	_, err := NewRunner(t.Context(), workflow, NewRegistry(), nil)
	if !errors.Is(err, ErrUnsupportedFeature) {
		t.Fatalf("NewRunner = %v, want ErrUnsupportedFeature", err)
	}
}

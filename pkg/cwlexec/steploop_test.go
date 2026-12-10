package cwlexec

import (
	"encoding/json"
	"maps"
	"testing"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
	"github.com/yardrail/cwl-go/pkg/salad"
)

// valueFromRule builds a loop entry that computes its value, reading sources as self.
func valueFromRule(id, valueFrom string, sources ...string) cwlcore.LoopInput {
	return cwlcore.LoopInput{ID: id, ValueFrom: cwlcore.Expression(valueFrom), Source: sources}
}

// defaultRule builds a loop entry with a default, reading sources.
func defaultRule(id string, def any, sources ...string) cwlcore.LoopInput {
	return cwlcore.LoopInput{ID: id, Default: mustNode(def), Source: sources}
}

// pickRule builds a loop entry merging and picking from several sources.
func pickRule(
	id string, merge cwlcore.LinkMergeMethod, pick cwlcore.PickValueMethod, sources ...string,
) cwlcore.LoopInput {
	return cwlcore.LoopInput{ID: id, LinkMerge: merge, PickValue: pick, Source: sources}
}

// plannedLoopStep plans the loop fixture with out ports a and b and the given entries, returning the step.
func plannedLoopStep(t *testing.T, entries ...cwlcore.LoopInput) *plannedStep {
	t.Helper()

	spec := loopSpec(whileLoop(whenAlways, "", entries...))
	spec.steps[0].out = []string{portA, portB}

	return mustRunner(t, spec, NewRegistry(), nil).plan.byID[stepIter]
}

func TestNextLoopInputs(t *testing.T) {
	t.Parallel()

	for _, tc := range nextLoopInputsCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			step := plannedLoopStep(t, tc.rules...)
			previous := maps.Clone(tc.previous)

			got, err := nextLoopInputs(step, previous, tc.outputs)
			if tc.wantErr != nil {
				assertErrorIs(t, "nextLoopInputs", err, tc.wantErr)

				return
			}

			if err != nil {
				t.Fatalf("nextLoopInputs: %v", err)
			}

			assertDeepEqual(t, "next inputs", got, tc.want)
			assertDeepEqual(t, "previous after the call", previous, tc.previous)
		})
	}
}

// nextLoopInputsCase is one row of [TestNextLoopInputs].
type nextLoopInputsCase struct {
	wantErr  error
	previous map[string]any
	outputs  map[string]any
	want     map[string]any
	name     string
	rules    []cwlcore.LoopInput
}

// nextLoopInputsCases is the table for [TestNextLoopInputs].
func nextLoopInputsCases() []nextLoopInputsCase {
	return append(nextLoopInputsSourceCases(), nextLoopInputsPickCases()...)
}

// nextLoopInputsSourceCases covers sources, valueFrom and defaults.
func nextLoopInputsSourceCases() []nextLoopInputsCase {
	sourced := []cwlcore.LoopInput{sourceRule(inN, portA)}

	return []nextLoopInputsCase{
		{
			name: "source replaces", rules: sourced,
			previous: object(inN, int64(1), inK, int64(7)), outputs: object(portA, int64(2)),
			want: object(inN, int64(2), inK, int64(7)),
		},
		{
			name: "unlisted input kept", rules: sourced,
			previous: object(inN, int64(1), inK, int64(7), "extra", "x"), outputs: object(portA, int64(2)),
			want: object(inN, int64(2), inK, int64(7), "extra", "x"),
		},
		{
			name:     "valueFrom reads inputs",
			rules:    []cwlcore.LoopInput{valueFromRule(inN, "$(inputs.n + inputs.k)")},
			previous: object(inN, int64(1), inK, int64(7)), outputs: object(portA, int64(2)),
			want: object(inN, int64(8), inK, int64(7)),
		},
		{
			name:     "valueFrom self is the source",
			rules:    []cwlcore.LoopInput{valueFromRule(inN, "$(self * 2)", portA)},
			previous: object(inN, int64(1)), outputs: object(portA, int64(5)),
			want: object(inN, int64(10)),
		},
		{
			name:     "self is null without a source",
			rules:    []cwlcore.LoopInput{valueFromRule(inN, "$(self === null)")},
			previous: object(inN, int64(1)), outputs: object(portA, int64(5)),
			want: object(inN, true),
		},
		{
			name: "rules see previous inputs only",
			rules: []cwlcore.LoopInput{
				valueFromRule(inN, "$(inputs.k)"), valueFromRule(inK, "$(inputs.n)"),
			},
			previous: object(inN, int64(1), inK, int64(2)), outputs: object(),
			want: object(inN, int64(2), inK, int64(1)),
		},
		{
			name: "default when source is null", rules: []cwlcore.LoopInput{defaultRule(inN, 5, portA)},
			previous: object(inN, int64(1)), outputs: object(portA, nil), want: object(inN, int64(5)),
		},
		{
			name: "default ignored when source has a value", rules: []cwlcore.LoopInput{defaultRule(inN, 5, portA)},
			previous: object(inN, int64(1)), outputs: object(portA, int64(9)), want: object(inN, int64(9)),
		},
		{
			name:     "null default only",
			rules:    []cwlcore.LoopInput{{ID: inN, Default: salad.NewNullNode(salad.SourceLine{})}},
			previous: object(inN, int64(1)),
			outputs:  object(),
			want:     object(inN, nil),
		},
		{
			name: "default only", rules: []cwlcore.LoopInput{defaultRule(inN, 5)},
			previous: object(inN, int64(1)), outputs: object(), want: object(inN, int64(5)),
		},
		{
			name: "valueFrom fails", rules: []cwlcore.LoopInput{valueFromRule(inN, "$(inputs.missing.x)")},
			previous: object(inN, int64(1)), outputs: object(), wantErr: ErrValueFrom,
		},
	}
}

// nextLoopInputsPickCases covers several sources: linkMerge and pickValue.
func nextLoopInputsPickCases() []nextLoopInputsCase {
	pick := func(method cwlcore.PickValueMethod) []cwlcore.LoopInput {
		return []cwlcore.LoopInput{pickRule(inN, "", method, portA, portB)}
	}

	return []nextLoopInputsCase{
		{
			name: "several sources nest by default", rules: []cwlcore.LoopInput{sourceRule(inN, portA, portB)},
			previous: object(inN, int64(0)), outputs: object(portA, int64(1), portB, int64(2)),
			want: object(inN, list(int64(1), int64(2))),
		},
		{
			name:     "merge_flattened",
			rules:    []cwlcore.LoopInput{pickRule(inN, cwlcore.LinkMergeFlattened, "", portA, portB)},
			previous: object(inN, int64(0)), outputs: object(portA, list(int64(1), int64(2)), portB, int64(3)),
			want: object(inN, list(int64(1), int64(2), int64(3))),
		},
		{
			name: "the_only_non_null", rules: pick(cwlcore.PickTheOnlyNonNull),
			previous: object(inN, int64(0)), outputs: object(portA, nil, portB, int64(8)),
			want: object(inN, int64(8)),
		},
		{
			name: "the_only_non_null, two values", rules: pick(cwlcore.PickTheOnlyNonNull),
			previous: object(inN, int64(0)), outputs: object(portA, int64(1), portB, int64(8)), wantErr: ErrPickValue,
		},
		{
			name: "first_non_null, all null", rules: pick(cwlcore.PickFirstNonNull),
			previous: object(inN, int64(0)), outputs: object(portA, nil, portB, nil), wantErr: ErrPickValue,
		},
		{
			name: "all_non_null", rules: pick(cwlcore.PickAllNonNull),
			previous: object(inN, int64(0)), outputs: object(portA, nil, portB, int64(8)),
			want: object(inN, list(int64(8))),
		},
	}
}

func TestFoldLoopOutputs(t *testing.T) {
	t.Parallel()

	roundTripped := func(value map[string]any) map[string]any {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}

		var decoded map[string]any

		err = json.Unmarshal(encoded, &decoded)
		if err != nil {
			t.Fatalf("json.Unmarshal: %v", err)
		}

		return decoded
	}

	cases := []struct {
		aggregate map[string]any
		outputs   map[string]any
		want      map[string]any
		name      string
		method    cwlcore.LoopOutputMethod
		ports     []string
	}{
		{
			name: "last replaces", method: cwlcore.LoopLastIteration, ports: []string{portA},
			aggregate: object(portA, 1), outputs: object(portA, 2), want: object(portA, 2),
		},
		{
			name: "all from nil", method: cwlcore.LoopAllIterations, ports: []string{portA},
			outputs: object(portA, 2), want: object(portA, list(2)),
		},
		{
			name: "all appends", method: cwlcore.LoopAllIterations, ports: []string{portA},
			aggregate: object(portA, list(2)), outputs: object(portA, 3), want: object(portA, list(2, 3)),
		},
		{
			name: "all keeps nulls", method: cwlcore.LoopAllIterations, ports: []string{portA},
			aggregate: object(portA, list(2)), outputs: object(portA, nil), want: object(portA, list(2, nil)),
		},
		{
			name: "all with two ports", method: cwlcore.LoopAllIterations, ports: []string{portA, portB},
			aggregate: object(portA, list(1), portB, list("x")), outputs: object(portA, 2, portB, "y"),
			want: object(portA, list(1, 2), portB, list("x", "y")),
		},
		{
			name:      "all after a JSON round trip of the aggregate",
			method:    cwlcore.LoopAllIterations,
			ports:     []string{portA},
			aggregate: roundTripped(object(portA, list("p", "q"))),
			outputs:   object(portA, "r"),
			want:      object(portA, list("p", "q", "r")),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			step := &plannedStep{out: tc.ports, loop: &plannedLoop{method: tc.method}}
			assertDeepEqual(t, "folded", foldLoopOutputs(step, tc.aggregate, tc.outputs), tc.want)
		})
	}
}

func TestFoldLoopOutputsAppendsInPlace(t *testing.T) {
	t.Parallel()

	step := &plannedStep{out: []string{portA}, loop: &plannedLoop{method: cwlcore.LoopAllIterations}}

	history := make([]any, 1, 4)
	history[0] = "earlier"

	folded := foldLoopOutputs(step, object(portA, history), object(portA, "later"))
	assertDeepEqual(t, "folded", folded, object(portA, list("earlier", "later")))

	// Amortised: a history with room is extended where it is, not copied every iteration.
	grown, ok := folded[portA].([]any)
	if !ok || &grown[0] != &history[0] {
		t.Error("the history was copied instead of appended to")
	}
}

func TestLoopResumesFromOneSnapshotIndependently(t *testing.T) {
	t.Parallel()

	runner, suspended := suspendedLoopRun(
		t,
		&callLog{},
		suspendAt(3),
		countLoop(whenBelow4, cwlcore.LoopAllIterations),
		3,
	)

	finals := make([]any, 0, 2)

	for _, value := range []int64{4, 40} {
		result, err := runner.Resume(t.Context(), suspended.State, []ResumedStep{resumeAt(3, value)})
		if err != nil {
			t.Fatalf("Resume with a = %d: %v", value, err)
		}

		finals = append(finals, result.Outputs[portFinal])
	}

	assertDeepEqual(t, "finals", finals, list(
		list(int64(2), int64(3), int64(4)), list(int64(2), int64(3), int64(40)),
	))
}

func TestLoopPublishesAClippedAggregate(t *testing.T) {
	t.Parallel()

	result, err := runLoopFixture(t, loopSpec(countLoop(whenBelow10, cwlcore.LoopAllIterations)),
		logged(&callLog{}, countUp), nil, object(inN, int64(1)))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	published, ok := result.Outputs[portFinal].([]any)
	if !ok || cap(published) != len(published) {
		t.Fatalf("published %T with len %d, cap %d; want an array with no spare capacity",
			result.Outputs[portFinal], len(published), cap(published))
	}
}

func TestEmptyLoopOutputs(t *testing.T) {
	t.Parallel()

	cases := []struct {
		want   map[string]any
		name   string
		method cwlcore.LoopOutputMethod
		ports  []string
	}{
		{
			name:   "last",
			method: cwlcore.LoopLastIteration,
			ports:  []string{portA, portB},
			want:   object(portA, nil, portB, nil),
		},
		{
			name: "all", method: cwlcore.LoopAllIterations, ports: []string{portA, portB},
			want: object(portA, make([]any, 0), portB, make([]any, 0)),
		},
		{name: "no ports", method: cwlcore.LoopAllIterations, ports: nil, want: object()},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			step := &plannedStep{out: tc.ports, loop: &plannedLoop{method: tc.method}}
			got := emptyLoopOutputs(step)

			assertDeepEqual(t, "outputs", got, tc.want)

			for port, value := range got {
				if tc.method == cwlcore.LoopAllIterations && value == nil {
					t.Errorf("port %q is a nil slice, want an empty array", port)
				}
			}
		})
	}
}

func TestConfigLoopLimit(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		set  int
		want int
	}{
		{name: "zero is the default", set: 0, want: DefaultMaxLoopIterations},
		{name: "positive is the cap", set: 7, want: 7},
		{name: "negative is no cap", set: -1, want: 0},
	}

	for _, tc := range cases {
		cfg := &Config{MaxLoopIterations: tc.set}
		if got := cfg.loopLimit(); got != tc.want {
			t.Errorf("%s: loopLimit() = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// withRunDefault gives the run process of the loop fixture's iter step a default of value for n.
func withRunDefault(spec *wfSpec, value any) *wfSpec {
	run := newOperation(wfID(stepIter)+"/run", []string{inN, inK}, spec.steps[0].out, nil)
	run.Inputs[0].Default = mustNode(value)
	spec.steps[0].run = run

	return spec
}

func TestNextLoopInputsKeepsANullOverARunDefault(t *testing.T) {
	t.Parallel()

	spec := withRunDefault(loopSpec(whileLoop(whenAlways, "", sourceRule(inN, portA))), int64(99))
	step := mustRunner(t, spec, NewRegistry(), nil).plan.byID[stepIter]

	got, err := nextLoopInputs(step, object(inN, int64(1)), object(portA, nil))
	if err != nil {
		t.Fatalf("nextLoopInputs: %v", err)
	}

	// loopWhen and the next round of loop valueFrom must see the null; only the invocation gets the default.
	assertDeepEqual(t, "next inputs", got, object(inN, nil))
}

func TestLoopInvocationGetsTheRunDefaultButTheLoopKeepsTheNull(t *testing.T) {
	t.Parallel()

	spec := withRunDefault(loopSpec(whileLoop("$(inputs.k < 3)", "",
		sourceRule(inN, portA), valueFromRule(inK, "$(inputs.k + 1)"))), int64(99))
	log := &callLog{}

	result, err := runLoopFixture(t, spec, logged(log, func(_ *callLog, _ *StepCall) (Result, error) {
		return Success(object(portA, nil))
	}), nil, object(inN, int64(1), inK, int64(1)))
	if err != nil || result.Status != StatusSuccess {
		t.Fatalf("Run = %+v, %v", result, err)
	}

	assertDeepEqual(t, "n per iteration", inputsSeen(log, inN), list(int64(1), int64(99)))
}

func TestLoopUntilNullStopsAtTheNull(t *testing.T) {
	t.Parallel()

	spec := withRunDefault(loopSpec(whileLoop("$(inputs.n !== null)", cwlcore.LoopAllIterations,
		sourceRule(inN, portA))), int64(99))
	log := &callLog{}

	result, err := runLoopFixture(t, spec, logged(log, func(_ *callLog, call *StepCall) (Result, error) {
		if intOf(call.Inputs[inN]) == 1 {
			return Success(object(portA, int64(2)))
		}

		return Success(object(portA, nil))
	}), &Config{MaxLoopIterations: 6}, object(inN, int64(1)))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	assertDeepEqual(t, "outputs", result.Outputs, object(portFinal, list(int64(2), nil)))
}

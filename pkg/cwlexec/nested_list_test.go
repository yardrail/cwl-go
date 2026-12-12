package cwlexec

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// crossed is F1 scattered over x and y, two values each, by method.
func crossed(method ScatterMethod) nestedFixture {
	fixture := oneLevel()
	fixture.name = string(method)
	fixture.spec.inputs = []string{subIn, "y"}
	fixture.spec.steps[0].in = append(fixture.spec.steps[0].in, inSpec{name: "y", sources: []string{"y"}})
	fixture.spec.steps[0].scatter = []string{subIn, "y"}
	fixture.spec.steps[0].method = cwlcore.ScatterMethod(method)
	fixture.inputs = object(subIn, list("p", "q"), "y", list("r", "s"))

	return fixture
}

// listingCases are the fixtures TestNestedSuspensionsAreListedAsLeaves runs, with the paths each must list.
func listingCases() []struct {
	fixture nestedFixture
	want    []string
} {
	return []struct {
		fixture nestedFixture
		want    []string
	}{
		{fixture: oneLevel(), want: []string{pathNestedInner}},
		{fixture: twoLevels(), want: []string{pathTwoLevels}},
		{fixture: scatterReview(3), want: []string{reviewPath(0), reviewPath(1), reviewPath(2)}},
		{fixture: loopBody(cwlcore.LoopLastIteration), want: []string{pathRefine1}},
		{fixture: scatterLoop(), want: []string{shardPath(0, 1), shardPath(1, 1)}},
		{fixture: twoLeaves(), want: []string{pathNestedLeft, pathNestedRight}},
		{fixture: mixed(), want: []string{stepGate, pathNestedInner}},
		{fixture: lateMount(), want: []string{"a/inner", "c/inner"}},
		{fixture: crossed(Dotproduct), want: []string{shardPath(0, 0), shardPath(1, 0)}},
		{
			fixture: crossed(NestedCrossproduct),
			want:    []string{"nested[0,0]/inner", "nested[0,1]/inner", "nested[1,0]/inner", "nested[1,1]/inner"},
		},
	}
}

// TestNestedSuspensionsAreListedAsLeaves pins that a run lists the suspended invocations of its nested
// runs themselves, in document order, each with its full path and its handler's own token and payload,
// and that resuming the state with nothing lists them again.
func TestNestedSuspensionsAreListedAsLeaves(t *testing.T) {
	t.Parallel()

	for _, tc := range listingCases() {
		for _, shape := range defaultAndSerial() {
			t.Run(tc.fixture.name+", "+shape.name, func(t *testing.T) {
				t.Parallel()

				runner, _ := tc.fixture.runner(t, shapeConfig(shape, &Config{}))
				result := mustRun(t, runner, tc.fixture.inputs)

				assertPaths(t, "listed", listedPaths(&result), tc.want)
				assertLeaves(t, &result)

				again := mustResume(t, runner, result.State, nil)
				assertPaths(t, "listed after an empty resume", listedPaths(&again), tc.want)
			})
		}
	}
}

// assertLeaves checks that every listed suspension carries the leaf handler's token, a payload that decodes,
// and a path one segment longer than its Parent.
func assertLeaves(t *testing.T, result *RunResult) {
	t.Helper()

	for index := range result.Suspensions {
		waiting := &result.Suspensions[index]
		path := waiting.Path()

		assertInt(t, "path length of "+path.String(), len(path), strings.Count(path.String(), "/")+1)
		assertInt(t, "parent length of "+path.String(), len(waiting.Parent), len(path)-1)

		if waiting.Token != leafToken || !json.Valid(waiting.Payload) {
			t.Errorf("%s: token %q, payload %q; want the leaf handler's own", path, waiting.Token, waiting.Payload)
		}
	}
}

// misaddressed records the path of every call and suspends it under an address that is not its own.
func misaddressed(seen *sync.Map) func(context.Context, *StepCall) (Result, error) {
	return func(_ context.Context, call *StepCall) (Result, error) {
		path := call.Path().String()
		if _, again := seen.LoadOrStore(path, true); again {
			return Success(object(portA, int64(9)))
		}

		return Result{
			Status: StatusSuspended,
			Suspension: &Suspension{
				StepID: "elsewhere", ScatterIndex: []int{7}, Iteration: 9, Token: leafToken,
				Parent: StepPath{{StepID: "not its own"}},
			},
		}, nil
	}
}

// TestSuspensionAddressIsTheEngines pins that a listed suspension carries the address of the call that
// suspended, whatever the handler put in its Suspension, so that its Resumed answer resumes it.
func TestSuspensionAddressIsTheEngines(t *testing.T) {
	t.Parallel()

	cases := []struct {
		spec   *wfSpec
		inputs map[string]any
		name   string
		want   []string
	}{
		{name: "top-level leaf", spec: linearWorkflow(), inputs: object("x", "seed"), want: []string{"s1"}},
		{
			name: "scattered leaf", spec: scatterOverInput(), inputs: object("xs", list("a", "b")),
			want: []string{
				StepAddress{StepID: stepFan, ScatterIndex: []int{0}, Iteration: 0}.String(),
				StepAddress{StepID: stepFan, ScatterIndex: []int{1}, Iteration: 0}.String(),
			},
		},
		{
			name: "loop iteration", spec: loopSpec(countLoop(whenBelow4, cwlcore.LoopLastIteration)),
			inputs: object(inN, int64(1)), want: []string{"iter#1"},
		},
		{name: "nested leaf", spec: oneLevel().spec, inputs: object(subIn, valueOne), want: []string{pathNestedInner}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			seen := &sync.Map{}
			runner := mustRunner(t, tc.spec, testRegistry(misaddressed(seen)), nil)
			result := mustRun(t, runner, tc.inputs)

			assertPaths(t, "listed", listedPaths(&result), tc.want)
			_ = mustResume(t, runner, result.State, answerCalled(t, &result, seen))
		})
	}
}

// answerCalled checks that every listed suspension has the path of a call seen made, and answers each.
func answerCalled(t *testing.T, result *RunResult, seen *sync.Map) []ResumedStep {
	t.Helper()

	answers := make([]ResumedStep, 0, len(result.Suspensions))

	for index := range result.Suspensions {
		waiting := &result.Suspensions[index]
		if _, called := seen.Load(waiting.Path().String()); !called {
			t.Errorf("listed %s, which no call has as its path", waiting.Path())
		}

		answers = append(answers, waiting.Resumed(StatusSuccess, object(portA, int64(9))))
	}

	return answers
}

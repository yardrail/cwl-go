package cwlexec

import (
	"cmp"
	"fmt"
	"slices"
	"testing"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// pick answers, in the order given, the listed suspensions at paths, failing the test if one is not listed.
func pick(t *testing.T, result *RunResult, paths ...string) []ResumedStep {
	t.Helper()

	answers := make([]ResumedStep, 0, len(paths))

	for _, path := range paths {
		index := slices.Index(listedPaths(result), path)
		if index < 0 {
			t.Fatalf("%s is not listed in %v", path, listedPaths(result))
		}

		answers = append(answers, answer(t, &result.Suspensions[index]))
	}

	return answers
}

// suspendedAt runs fixture, then answers the listed suspensions at each of paths in turn, returning the
// runner, its call recorder and the last result.
func suspendedAt(
	t *testing.T,
	fixture *nestedFixture,
	cfg *Config,
	paths ...string,
) (*Runner, *callRecorder, RunResult) {
	t.Helper()

	runner, recorder := fixture.runner(t, cfg)
	result := mustRun(t, runner, fixture.inputs)

	for _, path := range paths {
		result = mustResume(t, runner, result.State, pick(t, &result, path))
	}

	return runner, recorder, result
}

// TestResumeRoutesByPath pins that an answer reaches the suspended invocation its path names, at any depth,
// and that the nested run continues from there: every leaf runs exactly once, as in a run that never
// suspended, and the outputs are the same.
func TestResumeRoutesByPath(t *testing.T) {
	t.Parallel()

	cases := []struct {
		fixture    nestedFixture
		name       string
		first      []string // answered first, in this order
		wantListed []string // listed after the first answers
	}{
		{name: "answered one level down", fixture: oneLevel(), first: []string{pathNestedInner}},
		{name: "answered two levels down", fixture: twoLevels(), first: []string{pathTwoLevels}},
		{name: "step after the pause", fixture: scatterReview(1), first: []string{reviewPath(0)}},
		{name: "two leaves together", fixture: twoLeaves(), first: []string{pathNestedRight, pathNestedLeft}},
		{
			name: "two leaves, left first", fixture: twoLeaves(), first: []string{pathNestedLeft},
			wantListed: []string{pathNestedRight},
		},
		{
			name: "two leaves, right first", fixture: twoLeaves(), first: []string{pathNestedRight},
			wantListed: []string{pathNestedLeft},
		},
		{name: "top level and nested together", fixture: mixed(), first: []string{pathNestedInner, stepGate}},
		{name: "nested first", fixture: mixed(), first: []string{pathNestedInner}, wantListed: []string{stepGate}},
		{name: "late mount", fixture: lateMount(), first: []string{"c/inner"}, wantListed: []string{"a/inner"}},
	}

	for _, tc := range cases {
		for _, shape := range defaultAndSerial() {
			t.Run(tc.name+", "+shape.name, func(t *testing.T) {
				t.Parallel()

				want := tc.fixture.unsuspended(t)
				runner, recorder, result := suspendedAt(t, &tc.fixture, shapeConfig(shape, &Config{}))
				result = mustResume(t, runner, result.State, pick(t, &result, tc.first...))

				if tc.wantListed != nil {
					assertPaths(t, "listed", listedPaths(&result), tc.wantListed)
				}

				result = driveAll(t, runner, &result).last

				assertDeepEqual(t, "final", integral(result.Outputs[portFinal]), want.final)
				assertDeepEqual(t, "calls", recorder.sorted(), want.calls)
			})
		}
	}
}

func TestResumeSkippedLeaf(t *testing.T) {
	t.Parallel()

	fixture := oneLevel()
	runner, _, result := suspendedAt(t, &fixture, nil)

	done := mustResume(t, runner, result.State, []ResumedStep{result.Suspensions[0].Resumed(StatusSkipped, nil)})

	assertDeepEqual(t, "status", done.Status, StatusSuccess)
	assertDeepEqual(t, "outputs", done.Outputs, object(portFinal, nil))
}

// partialOrders are every way of answering shards suspensions: each order of the shards, cut into groups
// of consecutive ones in each possible way. Four shards give 4! * 2^3 = 192.
func partialOrders(shards int) [][][]int {
	var orders [][][]int

	for _, order := range permutations(shards) {
		for cuts := range 1 << (shards - 1) {
			var groups [][]int

			start := 0

			for index := 1; index <= shards; index++ {
				if index == shards || cuts&(1<<(index-1)) != 0 {
					groups = append(groups, order[start:index])
					start = index
				}
			}

			orders = append(orders, groups)
		}
	}

	return orders
}

// permutations are every order of 0 .. count-1.
func permutations(count int) [][]int {
	if count == 0 {
		return [][]int{{}}
	}

	var all [][]int

	for _, shorter := range permutations(count - 1) {
		for at := range count {
			order := slices.Insert(slices.Clone(shorter), at, count-1)
			all = append(all, order)
		}
	}

	return all
}

// TestPartialResumes pins that the suspensions of a scatter over a suspending workflow can be answered in
// any order and any grouping, all 192 for four shards: after each Resume exactly the unanswered ones are
// listed, in scatter order, and every shard's steps run once.
func TestPartialResumes(t *testing.T) {
	t.Parallel()

	orders := partialOrders(4)
	assertInt(t, "orders", len(orders), 192)

	for _, limit := range []int{0, 1} {
		for _, shape := range defaultAndSerial() {
			t.Run(fmt.Sprintf("MaxParallel %d, %s", limit, shape.name), func(t *testing.T) {
				t.Parallel()

				for _, order := range orders {
					checkPartialResumes(t, order, shapeConfig(shape, &Config{MaxParallel: limit}))
				}
			})
		}
	}
}

// checkPartialResumes answers the shards of F3 over four values in the groups of order.
func checkPartialResumes(t *testing.T, order [][]int, cfg *Config) {
	t.Helper()

	fixture := scatterReview(4)
	runner, recorder, result := suspendedAt(t, &fixture, cfg)
	unanswered := []int{0, 1, 2, 3}

	for _, group := range order {
		paths := make([]string, 0, len(group))
		for _, shard := range group {
			paths = append(paths, reviewPath(shard))
			unanswered = slices.DeleteFunc(unanswered, func(other int) bool { return other == shard })
		}

		result = mustResume(t, runner, result.State, pick(t, &result, paths...))

		want := make([]string, 0, len(unanswered))
		for _, shard := range unanswered {
			want = append(want, reviewPath(shard))
		}

		assertPaths(t, fmt.Sprintf("listed after %v of %v", group, order), listedPaths(&result), want)
	}

	assertDeepEqual(t, "status", result.Status, StatusSuccess)
	assertDeepEqual(t, "final", result.Outputs[portFinal], list("x0", "x1", "x2", "x3"))
	assertInt(t, "handler calls", len(recorder.inOrder()), 8)
}

// typedTwoLevels is F2 whose innermost leaf declares a as an int.
func typedTwoLevels() nestedFixture {
	leaf := newOperation(innerURI+"/"+subStep+"/run", []string{subIn}, []string{portA},
		map[string]cwlcore.TypeRef{portA: primitive(cwlcore.PrimitiveInt)})
	fixture := twoLevels()
	fixture.spec = outerSpec(subWorkflow(midURI, subWorkflow(innerURI, leaf)), nil)

	return fixture
}

// badAnswer is one answer of a TestResumeRejectsBadAddresses row: its path, status and outputs.
type badAnswer struct {
	outputs map[string]any
	path    string
	status  Status
	replace bool // ReplaceNested
}

// resumedStep builds the ResumedStep the answer describes; success with a = "ok" unless it says otherwise.
func (a *badAnswer) resumedStep(t *testing.T) ResumedStep {
	t.Helper()

	path, err := ParseStepPath(a.path)
	if err != nil {
		t.Fatalf("ParseStepPath(%q): %v", a.path, err)
	}

	leaf := path[len(path)-1]
	resumed := ResumedStep{
		Outputs: object(portA, "ok"), StepID: leaf.StepID, Status: StatusSuccess,
		ScatterIndex: leaf.ScatterIndex, Iteration: leaf.Iteration, Parent: path[:len(path)-1],
	}

	if a.status != "" {
		resumed.Status = a.status
	}

	resumed.ReplaceNested = a.replace

	if a.outputs != nil {
		resumed.Outputs = a.outputs
	}

	return resumed
}

// badAddressCase is one row of TestResumeRejectsBadAddresses: the fixture suspended after the answers in
// before, the answers Resume must refuse, and the error it must refuse them with.
type badAddressCase struct {
	wantIs   error
	fixture  func() nestedFixture
	name     string
	wantText string
	before   []string
	answers  []badAnswer
}

// badAddressCases are the rows of TestResumeRejectsBadAddresses; on F2 unless they say otherwise.
func badAddressCases() []badAddressCase {
	leaf := badAnswer{path: pathTwoLevels}

	return []badAddressCase{
		{
			name:     "unknown step in a parent",
			answers:  []badAnswer{{path: "nested/nope/inner"}},
			wantText: "at nested/nope",
		},
		{name: "unknown leaf", answers: []badAnswer{{path: "nested/inner/nope"}}},
		{
			name:     "wrong iteration on a parent",
			answers:  []badAnswer{{path: "nested#1/inner/inner"}},
			wantText: "at nested#1",
		},
		{
			name: "wrong scatter index on a parent", answers: []badAnswer{{path: "nested[0]/inner/inner"}},
			wantText: "no nested run at nested[0]",
		},
		{name: "wrong scatter index on the leaf", answers: []badAnswer{{path: "nested/inner/inner[0]"}}},
		{
			name: "deeper than the nesting", answers: []badAnswer{{path: "nested/inner/inner/inner"}},
			wantText: "no nested run at " + pathTwoLevels,
		},
		{
			name:     "parent is a leaf step",
			fixture:  mixed,
			answers:  []badAnswer{{path: "gate/x"}},
			wantText: "run at gate",
		},
		{
			name: "parent already finished", fixture: func() nestedFixture { return scatterReview(2) },
			before: []string{reviewPath(0)}, answers: []badAnswer{{path: reviewPath(0)}},
			wantText: "no nested run at nested[0]",
		},
		{
			name: "stale loop iteration", fixture: func() nestedFixture { return loopBody(cwlcore.LoopLastIteration) },
			before: []string{pathRefine1}, answers: []badAnswer{{path: pathRefine1}}, wantText: "run at refine#1",
		},
		{name: "leaf answered twice", answers: []badAnswer{leaf, leaf}},
		{
			name:     "good answer then a bad one",
			answers:  []badAnswer{leaf, {path: "nested/nope/inner"}},
			wantText: "at nested/nope",
		},
		{
			name: "replaced then answered", answers: []badAnswer{{path: stepNested, replace: true}, leaf},
			wantText: "no nested run at nested",
		},
		{name: "answered then replaced", answers: []badAnswer{leaf, {path: stepNested, replace: true}}},
		{name: "flat without ReplaceNested", answers: []badAnswer{{path: stepNested}}, wantText: "set ReplaceNested"},
	}
}

// badOutcomeCases are the rows of TestResumeRejectsBadAddresses whose address is right but whose outcome is
// not, on F2 unless they say otherwise.
func badOutcomeCases() []badAddressCase {
	return []badAddressCase{
		{
			name: "undeclared output port", answers: []badAnswer{{path: pathTwoLevels, outputs: object("zzz", 1)}},
			wantIs: ErrUndeclaredResumedOutput,
		},
		{
			name: "output of the wrong type", fixture: typedTwoLevels,
			answers: []badAnswer{{path: pathTwoLevels, outputs: object(portA, "text")}}, wantIs: ErrOutputType,
		},
		{
			name:    "unusable status",
			answers: []badAnswer{{path: pathTwoLevels, status: "bogus"}},
			wantIs:  ErrResumedStatus,
		},
		{
			name: "suspended is not an answer", answers: []badAnswer{{path: pathTwoLevels, status: StatusSuspended}},
			wantIs: ErrResumedStatus,
		},
	}
}

// TestResumeRejectsBadAddresses pins that Resume refuses an answer whose address or outcome is wrong at any
// depth before running anything, naming the full path, and hands back the state it was given unchanged.
func TestResumeRejectsBadAddresses(t *testing.T) {
	t.Parallel()

	for _, tc := range append(badAddressCases(), badOutcomeCases()...) {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fixture := twoLevels()
			if tc.fixture != nil {
				fixture = tc.fixture()
			}

			runner, recorder, suspended := suspendedAt(t, &fixture, nil, tc.before...)
			before, calls := stateJSON(t, suspended.State), len(recorder.inOrder())

			answers := make([]ResumedStep, 0, len(tc.answers))
			for index := range tc.answers {
				answers = append(answers, tc.answers[index].resumedStep(t))
			}

			result, err := runner.Resume(t.Context(), suspended.State, answers)

			assertErrorIs(t, "Resume", err, cmp.Or(tc.wantIs, ErrNoSuspension))
			assertNames(t, err, "resumed step "+answers[len(answers)-1].Path().String(), tc.wantText)
			assertDeepEqual(t, "status", result.Status, StatusPermanentFail)
			assertDeepEqual(t, "returned state", stateJSON(t, result.State), before)
			assertDeepEqual(t, "given state", stateJSON(t, suspended.State), before)
			assertInt(t, "handler calls", len(recorder.inOrder()), calls)
		})
	}
}

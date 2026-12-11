package cwlexec

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// errBlockedCoroutine is what the fake coroutine host fails with when a dispatch loop blocks on a coroutine
// other than the one it runs on, as a deterministic coroutine scheduler does.
var errBlockedCoroutine = errors.New("trying to block on a coroutine that is already blocked")

// coroutineKey is the context key the fake host names the coroutine an invocation runs on with.
type coroutineKey struct{}

// rootCoroutine names the coroutine a top-level run is driven on.
const rootCoroutine = "root"

// coroutineHost is a fake host that runs every invocation on a coroutine of its own, under a fresh context
// naming it, one at a time. A dispatch loop must block on the coroutine it is running on: the one
// DispatchLoop.Context names.
type coroutineHost struct {
	running       []string // the coroutine stack; the last is the one running
	trace         []string
	next          int
	mu            sync.Mutex
	ignoreContext bool // block on the root coroutine whatever Context says
}

// coroutineOf names the coroutine ctx belongs to, or "" when it carries none.
func coroutineOf(ctx context.Context) string {
	name, named := ctx.Value(coroutineKey{}).(string)
	if !named {
		return ""
	}

	return name
}

// executor drives one dispatch loop, spawning a coroutine per invocation and blocking on its own.
func (h *coroutineHost) executor() func(*DispatchLoop) error {
	return func(loop *DispatchLoop) error {
		owner := coroutineOf(loop.Context())
		if h.ignoreContext {
			owner = rootCoroutine
		}

		for {
			pending := loop.Pending()
			if len(pending) == 0 && loop.InFlight() == 0 {
				return nil
			}

			if owner != h.current() {
				return fmt.Errorf("%w: %q from %q", errBlockedCoroutine, owner, h.current())
			}

			h.runAll(loop, owner, pending)
		}
	}
}

// runAll runs a batch, each invocation on a coroutine of its own spawned by owner.
func (h *coroutineHost) runAll(loop *DispatchLoop, owner string, pending []StepInvocation) {
	for _, invocation := range pending {
		result, err := invocation.Run(h.spawn(owner, invocation.Path()))
		h.finish()
		loop.Complete(invocation.ID(), result, err)
	}
}

// current is the coroutine running now.
func (h *coroutineHost) current() string {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.running[len(h.running)-1]
}

// spawn starts a coroutine for the invocation at path and returns the fresh context it runs under.
func (h *coroutineHost) spawn(owner string, path StepPath) context.Context {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.next++
	name := fmt.Sprintf("co%d", h.next)
	h.trace = append(h.trace, fmt.Sprintf("%s spawns %s for %s", owner, name, path))
	h.running = append(h.running, name)

	return context.WithValue(context.Background(), coroutineKey{}, name)
}

// finish ends the running coroutine.
func (h *coroutineHost) finish() {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.running = h.running[:len(h.running)-1]
}

func TestExecuteFuncDrivesNestedRuns(t *testing.T) {
	t.Parallel()

	cases := []struct {
		spec          *wfSpec
		inputs        map[string]any
		wantErr       error
		name          string
		wantTrace     []string
		ignoreContext bool
	}{
		{
			name: "no subworkflow", spec: linearWorkflow(), inputs: object("x", int64(1)),
			wantTrace: []string{"root spawns co1 for s1", "root spawns co2 for s2"},
		},
		{
			name: "two levels", spec: outerSpec(subWorkflow(midURI, subWorkflow(innerURI, nil)), nil),
			inputs: object(subIn, int64(1)),
			wantTrace: []string{
				"root spawns co1 for nested",
				"co1 spawns co2 for nested/inner",
				"co2 spawns co3 for nested/inner/inner",
			},
		},
		{
			name: "scattered subworkflow", spec: outerSpec(subWorkflow(subURI, nil), []string{subIn}),
			inputs: object(subIn, list(int64(1), int64(2))),
			wantTrace: []string{
				"root spawns co1 for nested[0]", "co1 spawns co2 for nested[0]/inner",
				"root spawns co3 for nested[1]", "co3 spawns co4 for nested[1]/inner",
			},
		},
		{
			name:   "loop over a subworkflow",
			spec:   nestedLoopSpec(cwlcore.LoopLastIteration),
			inputs: object(subIn, int64(1)),
			wantTrace: []string{
				"root spawns co1 for nested#1", "co1 spawns co2 for nested#1/inner",
				"root spawns co3 for nested#2", "co3 spawns co4 for nested#2/inner",
				"root spawns co5 for nested#3", "co5 spawns co6 for nested#3/inner",
			},
		},
		{
			name: "host ignores Context", spec: outerSpec(subWorkflow(midURI, subWorkflow(innerURI, nil)), nil),
			inputs: object(subIn, int64(1)), ignoreContext: true, wantErr: errBlockedCoroutine,
			wantTrace: []string{"root spawns co1 for nested"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			host := &coroutineHost{running: []string{rootCoroutine}, ignoreContext: tc.ignoreContext}
			registry := testRegistry(
				func(_ context.Context, call *StepCall) (Result, error) { return countEither(call) },
			)
			runner := mustRunner(t, tc.spec, registry, &Config{ExecuteFunc: host.executor()})

			// The top-level run is driven on the root coroutine: its Context is the one Run was given.
			_, err := runner.Run(context.WithValue(t.Context(), coroutineKey{}, rootCoroutine), tc.inputs)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Run error = %v, want %v", err, tc.wantErr)
			}

			assertDeepEqual(t, "trace", host.trace, tc.wantTrace)
		})
	}
}

func TestDispatchLoopContextIsTheResumeContext(t *testing.T) {
	t.Parallel()

	var seen []string

	serial := serialExecutor()
	executor := func(loop *DispatchLoop) error {
		seen = append(seen, coroutineOf(loop.Context()))

		return serial(loop)
	}

	registry := testRegistry(chainedGates(map[string]bool{"s1": true}))
	runner := mustRunner(t, linearWorkflow(), registry, &Config{ExecuteFunc: executor})

	suspended := mustRun(t, runner, object("x", "seed"))

	resumeCtx := context.WithValue(t.Context(), coroutineKey{}, "resumed")

	_, err := runner.Resume(resumeCtx, roundTrip(t, suspended.State),
		[]ResumedStep{{StepID: "s1", Status: StatusSuccess, Outputs: object(portA, "one")}})
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}

	assertDeepEqual(t, "loop contexts", seen, []string{"", "resumed"})
}

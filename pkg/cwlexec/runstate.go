package cwlexec

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
)

// RunStateVersion is the schema version [RunState] serializes as. [Runner.Resume] reads this version only,
// in the state it is given and in every nested run's state recorded in it, and rejects any other with
// [ErrStateVersion]. Version 2 records a nested run's state on the invocation it runs for; there is no
// upgrade from version 1.
const RunStateVersion = 2

// ErrStateVersion reports a [RunState], or a nested run's state recorded in one, whose version is not
// [RunStateVersion].
var ErrStateVersion = errors.New("run state version mismatch")

// suspensionJSON is the JSON wire shape of a [Suspension].
type suspensionJSON struct {
	StepID       string `json:"stepId"`
	Token        string `json:"token,omitempty"`
	Payload      []byte `json:"payload,omitempty"`
	ScatterIndex []int  `json:"scatterIndex,omitempty"`
	Iteration    int    `json:"iteration,omitempty"`
}

// asSuspension renders the wire shape back as the value a caller is handed.
func (s *suspensionJSON) asSuspension() Suspension {
	return Suspension{
		StepID:       s.StepID,
		ScatterIndex: s.ScatterIndex,
		Token:        s.Token,
		Payload:      s.Payload,
		Iteration:    s.Iteration,
		Parent:       nil,
	}
}

// wireSuspension renders a suspension in the wire shape a snapshot records it as.
func wireSuspension(suspension *Suspension) *suspensionJSON {
	if suspension == nil {
		return nil
	}

	return &suspensionJSON{
		StepID:       suspension.StepID,
		Token:        suspension.Token,
		Payload:      suspension.Payload,
		ScatterIndex: suspension.ScatterIndex,
		Iteration:    suspension.Iteration,
	}
}

// jobState records the outcome of one invocation (scatter sub-job or whole step).
type jobState struct {
	Outputs    map[string]any  `json:"outputs,omitempty"`
	Suspension *suspensionJSON `json:"suspension,omitempty"`
	Status     Status          `json:"status,omitempty"`
	Error      string          `json:"error,omitempty"` // Text since errors don't survive JSON.
	Index      []int           `json:"index,omitempty"` // Scatter coordinates; empty if unscattered.
	// Nested is the state of the nested run of a subworkflow-step invocation, from the moment the run is
	// started until the invocation has a final outcome, and after it when that outcome is a failure under
	// OnErrorStop that cancelled suspensions in it. It is live: the nested run records into it.
	Nested *RunState `json:"nested,omitempty"`
}

// failed reports whether a status is a failure.
func failed(status Status) bool {
	return status == StatusPermanentFail || status == StatusTemporaryFail
}

// terminal reports whether this invocation has a final outcome (not suspended).
func (j *jobState) terminal() bool {
	return j.Status != "" && j.Status != StatusSuspended
}

// stepState is the recorded progress of one step.
type stepState struct {
	Outputs map[string]any `json:"outputs,omitempty"`
	Status  Status         `json:"status,omitempty"`
	Error   string         `json:"error,omitempty"`
	Jobs    []jobState     `json:"jobs,omitempty"`
	Shape   []int          `json:"shape,omitempty"`   // Scatter output nesting shape.
	Started bool           `json:"started,omitempty"` // True once inputs are resolved.
	Loop    *loopState     `json:"loop,omitempty"`    // Set only for a loop step that admitted an iteration.
}

// loopState is a loop step's progress between iterations.
type loopState struct {
	Inputs    map[string]any `json:"inputs,omitempty"`    // Input object of iteration Iteration, after valueFrom.
	Outputs   map[string]any `json:"outputs,omitempty"`   // Running aggregate of finished iterations.
	Iteration int            `json:"iteration,omitempty"` // 1-based iteration in flight.
	Done      bool           `json:"done,omitempty"`      // The condition turned false; the slot holds the aggregate.
}

// iteration is the iteration in flight, or 0 for a step with no loop record.
func (s *loopState) iteration() int {
	if s == nil {
		return 0
	}

	return s.Iteration
}

// clone copies the loop's record and its per-port histories, sharing only the values in them.
func (s *loopState) clone() *loopState {
	if s == nil {
		return nil
	}

	outputs := maps.Clone(s.Outputs)
	for port, value := range outputs {
		if history, ok := value.([]any); ok {
			outputs[port] = slices.Clone(history)
		}
	}

	return &loopState{Inputs: maps.Clone(s.Inputs), Outputs: outputs, Iteration: s.Iteration, Done: s.Done}
}

// runStateJSON is the JSON wire shape of [RunState].
type runStateJSON struct {
	Inputs  map[string]any        `json:"inputs,omitempty"`
	Steps   map[string]*stepState `json:"steps,omitempty"`
	Version int                   `json:"version"`
}

// RunState is a serializable snapshot of a run's progress.
// Opaque: marshal to JSON, persist, hand back to [Runner.Resume]. Do not mutate.
type RunState struct {
	steps   map[string]*stepState
	inputs  map[string]any
	version int
}

// newRunState returns a version-stamped empty snapshot for a new run.
func newRunState(inputs map[string]any) *RunState {
	return &RunState{
		steps:   make(map[string]*stepState),
		inputs:  maps.Clone(inputs),
		version: RunStateVersion,
	}
}

// MarshalJSON renders the snapshot, version field included, as the JSON a caller persists.
func (s *RunState) MarshalJSON() ([]byte, error) {
	return json.Marshal(runStateJSON{Inputs: s.inputs, Steps: s.steps, Version: s.version})
}

// UnmarshalJSON restores a snapshot from JSON. Version is checked at [Runner.Resume], not here.
func (s *RunState) UnmarshalJSON(data []byte) error {
	var wire runStateJSON

	err := json.Unmarshal(data, &wire)
	if err != nil {
		return fmt.Errorf("cwlexec: decoding a RunState: %w", err)
	}

	s.inputs = wire.Inputs
	s.steps = wire.Steps
	s.version = wire.Version

	if s.steps == nil {
		s.steps = make(map[string]*stepState)
	}

	return nil
}

// step returns a step's progress record, creating one on first access.
func (s *RunState) step(id string) *stepState {
	recorded, found := s.steps[id]
	if !found {
		recorded = &stepState{Outputs: nil, Status: "", Error: "", Jobs: nil, Shape: nil, Started: false, Loop: nil}
		s.steps[id] = recorded
	}

	return recorded
}

// clone returns a copy that shares output values but no record a run mutates, at every depth: the nested
// states recorded in it are cloned too.
func (s *RunState) clone() RunState {
	steps := make(map[string]*stepState, len(s.steps))

	for id, recorded := range s.steps {
		copied := *recorded
		copied.Outputs = maps.Clone(recorded.Outputs)
		copied.Jobs = slices.Clone(recorded.Jobs)
		copied.Shape = slices.Clone(recorded.Shape)
		copied.Loop = recorded.Loop.clone()

		for index := range copied.Jobs {
			copied.Jobs[index].detach()
		}

		steps[id] = &copied
	}

	return RunState{steps: steps, inputs: maps.Clone(s.inputs), version: s.version}
}

// detach gives a copied invocation record a suspension and a nested state of its own.
func (j *jobState) detach() {
	if j.Suspension != nil {
		suspension := *j.Suspension
		suspension.ScatterIndex = slices.Clone(suspension.ScatterIndex)
		j.Suspension = &suspension
	}

	if j.Nested != nil {
		nested := j.Nested.clone()
		j.Nested = &nested
	}
}

// rehydrate returns a mutable copy, nested states included, after checking every version in it.
func (s *RunState) rehydrate() (*RunState, error) {
	err := s.checkVersions(nil)
	if err != nil {
		return nil, err
	}

	restored := s.clone()

	return &restored, nil
}

// checkVersions fails with [ErrStateVersion] unless this state and every nested state recorded in it are
// [RunStateVersion], and with [ErrStateMismatch] for a step record decoded from null. at is where this state
// is recorded: nil for the state Resume was given. Steps are walked in sorted ID order, so the error
// reported is the same every time.
func (s *RunState) checkVersions(at StepPath) error {
	if s.version != RunStateVersion {
		return fmt.Errorf("%w: %s is version %d, this engine writes and reads version %d",
			ErrStateVersion, stateAt(at), s.version, RunStateVersion)
	}

	for _, id := range slices.Sorted(maps.Keys(s.steps)) {
		recorded := s.steps[id]
		if recorded == nil {
			return fmt.Errorf("%w: step %q of %s has no record", ErrStateMismatch, id, stateAt(at))
		}

		err := recorded.checkNestedVersions(id, at)
		if err != nil {
			return err
		}
	}

	return nil
}

// checkNestedVersions checks the version of every nested state the invocations of step id record, at is
// where the state the step belongs to is recorded.
func (s *stepState) checkNestedVersions(id string, at StepPath) error {
	for index := range s.Jobs {
		job := &s.Jobs[index]
		if job.Nested == nil {
			continue
		}

		address := StepAddress{StepID: id, ScatterIndex: job.Index, Iteration: s.Loop.iteration()}

		err := job.Nested.checkVersions(append(at.clone(), address))
		if err != nil {
			return err
		}
	}

	return nil
}

// stateAt names the state recorded at at, for an error.
func stateAt(at StepPath) string {
	if len(at) == 0 {
		return "the state"
	}

	return "the nested state at " + at.String()
}

// recordsFailure reports whether the state records a failed step or invocation, at any depth.
func (s *RunState) recordsFailure() bool {
	for _, recorded := range s.steps {
		if failed(recorded.Status) {
			return true
		}

		for index := range recorded.Jobs {
			job := &recorded.Jobs[index]
			if failed(job.Status) || (job.Nested != nil && job.Nested.recordsFailure()) {
				return true
			}
		}
	}

	return false
}

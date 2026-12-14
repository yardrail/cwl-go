package cwlcore

import "github.com/yardrail/cwl-go/pkg/salad"

// Decoding workflow steps and their input/output wiring.

// Keys a WorkflowStep and its sinks add to the shared field set.
const (
	keyIn            = "in"
	keyOut           = "out"
	keyRun           = "run"
	keyWhen          = "when"
	keyScatter       = "scatter"
	keyScatterMethod = "scatterMethod"
	keySource        = "source"
)

// workflowStep decodes one step of a Workflow.
func (d *decoder) workflowStep(node salad.Node) WorkflowStep {
	m := d.mapping(node, "a workflow step")
	requirements, lifted := d.stepRequirements(m)

	step := WorkflowStep{
		Run:           d.stepRun(m),
		ID:            d.text(m, keyID),
		Label:         d.text(m, keyLabel),
		When:          d.expression(m, keyWhen),
		ScatterMethod: ScatterMethod(shortName(d.text(m, keyScatterMethod))),
		Doc:           d.textList(m, keyDoc),
		In:            decodeEach(d.listItems(m, keyIn, keyID, keySource), d.workflowStepInput),
		Out:           decodeEach(d.listItems(m, keyOut, "", ""), d.workflowStepOutput),
		Requirements:  requirements,
		Hints:         d.hints(m, keyHints),
		Scatter:       d.textList(m, keyScatter),
		Loop:          lifted.loop,
	}

	for _, spec := range d.specs() {
		if spec.checkStep != nil {
			spec.checkStep(d, &step, &lifted)
		}
	}

	return step
}

// stepRequirements decodes a step's requirements, letting the loader's extensions lift entries off the
// step (a cwltool:Loop becomes [WorkflowStep.Loop]). It returns the remaining requirements and what was
// lifted.
func (d *decoder) stepRequirements(m *salad.MapNode) ([]ProcessRequirement, stepLift) {
	lifted := stepLift{loop: nil, loopAt: nil}

	items := d.listItems(m, keyRequirements, keyClass, "")
	if items == nil {
		return nil, lifted
	}

	requirements := make([]ProcessRequirement, 0, len(items))

	for _, item := range items {
		if !d.liftStepRequirement(&lifted, item) {
			requirements = append(requirements, d.requirement(item))
		}
	}

	return requirements, lifted
}

// liftStepRequirement offers one step requirement to each extension, reporting whether one took it.
func (d *decoder) liftStepRequirement(lifted *stepLift, item salad.Node) bool {
	for _, spec := range d.specs() {
		if spec.liftStepRequirement != nil && spec.liftStepRequirement(d, lifted, item) {
			return true
		}
	}

	return false
}

// stepRun decodes a step's run field (string reference or inline process).
func (d *decoder) stepRun(m *salad.MapNode) StepRun {
	value := fieldNode(m, keyRun)
	if value == nil {
		d.missingField(m, keyRun, "a workflow step")

		return StepRun{Process: nil, Ref: ""}
	}

	if ref, ok := salad.AsString(value); ok {
		return StepRun{Process: nil, Ref: ref}
	}

	return StepRun{Process: d.process(value), Ref: ""}
}

// workflowStepInput decodes one input wiring of a step.
func (d *decoder) workflowStepInput(node salad.Node) WorkflowStepInput {
	m := d.mapping(node, "a workflow step input")

	return WorkflowStepInput{
		Default:      fieldNode(m, keyDefault),
		ID:           d.text(m, keyID),
		Label:        d.text(m, keyLabel),
		ValueFrom:    d.expression(m, keyValueFrom),
		LinkMerge:    LinkMergeMethod(shortName(d.text(m, keyLinkMerge))),
		PickValue:    PickValueMethod(shortName(d.text(m, keyPickValue))),
		LoadListing:  LoadListingEnum(d.text(m, keyLoadListing)),
		Source:       d.textList(m, keySource),
		LoadContents: d.flag(m, keyLoadContents),
	}
}

// workflowStepOutput decodes one entry of a step's out list.
func (d *decoder) workflowStepOutput(node salad.Node) WorkflowStepOutput {
	if id, ok := salad.AsString(node); ok {
		return WorkflowStepOutput{ID: id}
	}

	m := d.mapping(node, "a workflow step output")

	return WorkflowStepOutput{ID: d.text(m, keyID)}
}

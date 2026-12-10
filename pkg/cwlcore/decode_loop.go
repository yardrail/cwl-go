package cwlcore

import (
	"fmt"

	"github.com/yardrail/cwl-go/pkg/salad"
)

// Decoding the cwltool:Loop extension. The requirement is lifted off the step into [WorkflowStep.Loop],
// as cwltool's own v1.2 to v1.3 updater does, so it never reaches a requirement scope and cannot
// propagate to the steps of a subworkflow.

// Keys the cwltool:Loop requirement and its entries add to the shared field set.
const (
	keyLoop         = "loop"
	keyLoopWhen     = "loopWhen"
	keyLoopSource   = "loopSource"
	keyOutputMethod = "outputMethod"
)

// stepRequirements decodes a step's requirements, lifting a cwltool:Loop out of them. It returns the
// remaining requirements, the loop (nil without one) and the loop's node, for error locations.
func (d *decoder) stepRequirements(m *salad.MapNode) ([]ProcessRequirement, *StepLoop, salad.Node) {
	if !d.loop {
		return d.requirements(m, keyRequirements), nil, nil
	}

	items := d.listItems(m, keyRequirements, keyClass, "")
	if items == nil {
		return nil, nil, nil
	}

	var (
		loop *StepLoop
		at   salad.Node
	)

	requirements := make([]ProcessRequirement, 0, len(items))

	for _, item := range items {
		loopNode, isLoop := asLoopNode(item)

		switch {
		case !isLoop:
			requirements = append(requirements, d.requirement(item))
		case loop != nil:
			d.failLoop(item.Loc(), "a step may declare only one cwltool:Loop")
		default:
			loop, at = d.stepLoop(loopNode), item
		}
	}

	return requirements, loop, at
}

// asLoopNode returns node as a mapping when it declares the cwltool:Loop class.
func asLoopNode(node salad.Node) (*salad.MapNode, bool) {
	m, ok := salad.AsMap(node)
	if !ok || lenientText(m, keyClass) != ClassLoop {
		return nil, false
	}

	return m, true
}

// stepLoop decodes a cwltool:Loop requirement into the typed rule. The outputMethod symbols are
// normalised onto [LoopOutputMethod]; an absent one is [LoopLastIteration].
func (d *decoder) stepLoop(m *salad.MapNode) *StepLoop {
	return &StepLoop{
		When:         d.expression(m, keyLoopWhen),
		OutputMethod: loopOutputMethod(d.text(m, keyOutputMethod)),
		Inputs:       decodeEach(d.listItems(m, keyLoop, keyID, keyLoopSource), d.loopInput),
	}
}

// loopInput decodes one entry of a cwltool:Loop's loop field.
func (d *decoder) loopInput(node salad.Node) LoopInput {
	m := d.mapping(node, "a cwltool:Loop loop entry")

	return LoopInput{
		Default:   presentNode(m, keyDefault),
		ID:        d.text(m, keyID),
		ValueFrom: d.expression(m, keyValueFrom),
		LinkMerge: LinkMergeMethod(shortName(d.text(m, keyLinkMerge))),
		PickValue: PickValueMethod(shortName(d.text(m, keyPickValue))),
		Source:    d.textList(m, keyLoopSource),
	}
}

// checkLiftedLoop records the first rule a decoded loop step breaks, at the requirement's location.
func (d *decoder) checkLiftedLoop(step *WorkflowStep, at salad.Node) {
	err := CheckStepLoop(step)
	if err != nil {
		d.failCause(nodeLoc(at), err)
	}
}

// failLoop records a misplaced or malformed cwltool:Loop, answering [errors.Is] for [ErrInvalidLoop].
func (d *decoder) failLoop(loc salad.SourceLine, reason string) {
	d.failCause(loc, fmt.Errorf("%w: %s", ErrInvalidLoop, reason))
}

// misplacedLoop records a cwltool:Loop anywhere but a workflow step's requirements, when the load enabled
// the extension. Without it the class is an ordinary unknown hint or requirement, as in any other load.
func (d *decoder) misplacedLoop(m *salad.MapNode, class, where string) {
	if d.loop && class == ClassLoop {
		d.failLoop(m.Loc(), "it is valid only under the requirements of a workflow step, not "+where)
	}
}

// presentNode returns the value bound to key, keeping an explicit null; nil only when the key is absent.
func presentNode(m *salad.MapNode, key string) salad.Node {
	if m == nil {
		return nil
	}

	value, ok := m.Get(key)
	if !ok {
		return nil
	}

	return value
}

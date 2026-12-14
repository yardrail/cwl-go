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

// failLoop records a misplaced or malformed cwltool:Loop, answering [errors.Is] for [ErrInvalidLoop].
func (d *decoder) failLoop(loc salad.SourceLine, reason string) {
	d.failCause(loc, fmt.Errorf("%w: %s", ErrInvalidLoop, reason))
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

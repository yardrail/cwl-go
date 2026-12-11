package cwlexec

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// ErrStepPath reports a string that is not a rendered [StepPath].
var ErrStepPath = errors.New("malformed step path")

// StepAddress identifies one invocation within one run: the step, the scatter coordinates of the invocation
// (empty for a step that does not scatter) and the 1-based loop iteration (0 for a step that is not a loop).
type StepAddress struct {
	StepID       string `json:"stepId"`
	ScatterIndex []int  `json:"scatterIndex,omitempty"`
	Iteration    int    `json:"iteration,omitempty"`
}

// StepPath is a chain of invocations, outermost first: every element but the last is the invocation of a
// subworkflow step the next one runs inside. The empty path is the top-level run. The JSON form is
// normative; [StepPath.String] is a derived key for display, logs and lookups.
//
// In JSON a path is an array of addresses, and the empty path, nil or not, is always written as []. Decoding
// reads both [] and null as the nil path, and rejects with [ErrStepPath] an address [StepPath.String] could
// not render back: an empty step ID, or a negative scatter coordinate or iteration.
type StepPath []StepAddress

// MarshalJSON writes the path as an array of addresses, and the empty path as [].
func (p StepPath) MarshalJSON() ([]byte, error) {
	if len(p) == 0 {
		return []byte("[]"), nil
	}

	encoded, err := json.Marshal([]StepAddress(p))
	if err != nil {
		return nil, fmt.Errorf("encoding step path: %w", err)
	}

	return encoded, nil
}

// UnmarshalJSON reads an array of addresses, each checked as [StepAddress.UnmarshalJSON] does. An empty
// array and null both decode as the nil path.
func (p *StepPath) UnmarshalJSON(data []byte) error {
	var addresses []StepAddress

	err := json.Unmarshal(data, &addresses)
	if err != nil {
		return fmt.Errorf("decoding step path: %w", err)
	}

	*p = nil
	if len(addresses) > 0 {
		*p = addresses
	}

	return nil
}

// UnmarshalJSON reads an address and rejects, with [ErrStepPath], one [StepAddress.String] could not render
// back: an empty or missing step ID, or a negative scatter coordinate or iteration.
func (a *StepAddress) UnmarshalJSON(data []byte) error {
	type plain StepAddress

	var decoded plain

	err := json.Unmarshal(data, &decoded)
	if err != nil {
		return fmt.Errorf("decoding step address: %w", err)
	}

	err = validateAddress(StepAddress(decoded))
	if err != nil {
		return fmt.Errorf("%w: %w", ErrStepPath, err)
	}

	*a = StepAddress(decoded)

	return nil
}

// validateAddress reports why an address cannot round-trip through its string form, if it cannot.
func validateAddress(address StepAddress) error {
	switch {
	case address.StepID == "":
		return errStepIDEmpty
	case slices.ContainsFunc(address.ScatterIndex, func(coordinate int) bool { return coordinate < 0 }):
		return errPathScatterIndex
	case address.Iteration < 0:
		return errPathIteration
	default:
		return nil
	}
}

// stepPathReserved are the bytes a step ID is percent-encoded for in the string form.
const stepPathReserved = "%/[]#"

// upperHex are the digits an escape is written with. Only upper case is accepted back.
const upperHex = "0123456789ABCDEF"

// String renders the address as the step ID, then "[i,j]" when it is scattered, then "#k" when it is a loop
// iteration. '%', '/', '[', ']' and '#' in the step ID are written as %25, %2F, %5B, %5D and %23. A step ID
// must be non-empty, and indexes and the iteration non-negative, for the result to parse back.
func (a StepAddress) String() string {
	rendered := make([]byte, 0, len(a.StepID))

	for index := range len(a.StepID) {
		char := a.StepID[index]
		if strings.IndexByte(stepPathReserved, char) < 0 {
			rendered = append(rendered, char)
		} else {
			rendered = append(rendered, escapeByte(char)...)
		}
	}

	if len(a.ScatterIndex) > 0 {
		rendered = append(rendered, '[')

		for position, coordinate := range a.ScatterIndex {
			if position > 0 {
				rendered = append(rendered, ',')
			}

			rendered = append(rendered, strconv.Itoa(coordinate)...)
		}

		rendered = append(rendered, ']')
	}

	if a.Iteration > 0 {
		rendered = append(rendered, '#')
		rendered = append(rendered, strconv.Itoa(a.Iteration)...)
	}

	return string(rendered)
}

// escapeByte is the percent-encoding of a reserved byte, with upper-case hex digits.
func escapeByte(char byte) string {
	return string([]byte{'%', upperHex[char>>4], upperHex[char&0x0f]})
}

// String joins the segments with "/", e.g. "batch[2,0]/refine#3/review". It is meant for keys and display,
// and round-trips through [ParseStepPath]. The empty path renders as "".
func (p StepPath) String() string {
	segments := make([]string, 0, len(p))
	for _, address := range p {
		segments = append(segments, address.String())
	}

	return strings.Join(segments, "/")
}

// Equal reports whether two paths name the same invocation. A nil and an empty scatter index are the same,
// as are a nil and an empty path.
func (p StepPath) Equal(other StepPath) bool {
	return slices.EqualFunc(p, other, func(left, right StepAddress) bool {
		return left.StepID == right.StepID && left.Iteration == right.Iteration &&
			slices.Equal(left.ScatterIndex, right.ScatterIndex)
	})
}

// clone returns a copy of the path that shares no memory with it.
func (p StepPath) clone() StepPath {
	if p == nil {
		return nil
	}

	copied := make(StepPath, 0, len(p))
	for _, address := range p {
		address.ScatterIndex = slices.Clone(address.ScatterIndex)
		copied = append(copied, address)
	}

	return copied
}

// ParseStepPath is the inverse of [StepPath.String]. The empty string is the empty (nil) path. The grammar
// is strict, so every path has exactly one string form:
//
//	path    = segment *( "/" segment )
//	segment = id [ "[" int *( "," int ) "]" ] [ "#" pos ]
//	id      = 1*( safe / escape )
//	safe    = any byte but "%" "/" "[" "]" "#"
//	escape  = "%25" / "%2F" / "%5B" / "%5D" / "%23"
//	int     = "0" / nonzero *digit
//	pos     = nonzero *digit
//
// Anything else, including lower-case hex and an escape of a byte that needs none, fails with [ErrStepPath].
func ParseStepPath(key string) (StepPath, error) {
	if key == "" {
		return nil, nil
	}

	segments := strings.Split(key, "/")
	path := make(StepPath, 0, len(segments))

	for _, segment := range segments {
		address, err := parseStepAddress(segment)
		if err != nil {
			return nil, fmt.Errorf("%w %q: segment %q: %w", ErrStepPath, key, segment, err)
		}

		path = append(path, address)
	}

	return path, nil
}

// Why a segment of a step path does not parse.
var (
	errStepIDEmpty      = errors.New("empty step ID")
	errStepIDByte       = errors.New("unescaped reserved character in step ID")
	errStepIDEscape     = errors.New("bad escape in step ID")
	errPathScatterIndex = errors.New("bad scatter index")
	errPathIteration    = errors.New("bad iteration")
	errSegmentSuffix    = errors.New("unexpected text after the step ID")
)

// parseStepAddress parses one segment: an escaped step ID, an optional scatter index, an optional iteration.
func parseStepAddress(segment string) (StepAddress, error) {
	address := StepAddress{StepID: "", ScatterIndex: nil, Iteration: 0}

	idEnd := strings.IndexAny(segment, "[#")
	if idEnd < 0 {
		idEnd = len(segment)
	}

	id, err := unescapeStepID(segment[:idEnd])
	if err != nil {
		return address, err
	}

	address.StepID = id
	rest := segment[idEnd:]

	rest, err = cutScatterIndex(&address, rest)
	if err != nil {
		return address, err
	}

	if after, found := strings.CutPrefix(rest, "#"); found {
		address.Iteration, err = parseDecimal(after)
		if err != nil || address.Iteration == 0 {
			return address, errPathIteration
		}

		rest = ""
	}

	if rest != "" {
		return address, errSegmentSuffix
	}

	return address, nil
}

// unescapeStepID decodes an escaped step ID, rejecting anything [StepAddress.String] would not have written.
func unescapeStepID(escaped string) (string, error) {
	if escaped == "" {
		return "", errStepIDEmpty
	}

	id := make([]byte, 0, len(escaped))

	for rest := escaped; rest != ""; {
		char := rest[0]

		switch {
		case char == '%':
			decoded, found := unescapeByte(rest)
			if !found {
				return "", errStepIDEscape
			}

			id = append(id, decoded)
			rest = rest[len(escapeByte(decoded)):]
		case strings.IndexByte(stepPathReserved, char) >= 0:
			return "", errStepIDByte
		default:
			id = append(id, char)
			rest = rest[1:]
		}
	}

	return string(id), nil
}

// unescapeByte returns the reserved byte whose escape escaped starts with. Only the exact escapes
// [StepAddress.String] writes are accepted.
func unescapeByte(escaped string) (byte, bool) {
	for index := range len(stepPathReserved) {
		reserved := stepPathReserved[index]
		if strings.HasPrefix(escaped, escapeByte(reserved)) {
			return reserved, true
		}
	}

	return 0, false
}

// cutScatterIndex parses the bracketed scatter index rest starts with, if any, into address, and returns
// what follows it.
func cutScatterIndex(address *StepAddress, rest string) (string, error) {
	listed, found := strings.CutPrefix(rest, "[")
	if !found {
		return rest, nil
	}

	listed, after, found := strings.Cut(listed, "]")
	if !found {
		return "", errPathScatterIndex
	}

	index, err := parseScatterIndex(listed)
	address.ScatterIndex = index

	return after, err
}

// parseScatterIndex parses the comma-separated coordinates between the brackets of a segment.
func parseScatterIndex(listed string) ([]int, error) {
	parts := strings.Split(listed, ",")
	index := make([]int, 0, len(parts))

	for _, part := range parts {
		coordinate, err := parseDecimal(part)
		if err != nil {
			return nil, errPathScatterIndex
		}

		index = append(index, coordinate)
	}

	return index, nil
}

// parseDecimal parses a decimal number written with no sign and no leading zero.
func parseDecimal(digits string) (int, error) {
	if digits == "" || strings.Trim(digits, "0123456789") != "" || (digits[0] == '0' && len(digits) > 1) {
		return 0, strconv.ErrSyntax
	}

	return strconv.Atoi(digits)
}

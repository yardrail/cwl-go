package cwlexec

import (
	"encoding/json"
	"strings"
	"testing"
)

// pathCase is one StepPath and the string it renders as.
type pathCase struct {
	name string
	want string
	path StepPath
}

// pathCases are the renderings TestStepPathString pins and TestParseStepPathRoundTrips reads back.
func pathCases() []pathCase {
	return []pathCase{
		{name: "no segments", path: nil, want: ""},
		{name: "one step", path: StepPath{{StepID: "a"}}, want: "a"},
		{name: "scattered", path: StepPath{{StepID: "a", ScatterIndex: []int{2}}}, want: "a[2]"},
		{name: "nested scatter", path: StepPath{{StepID: "a", ScatterIndex: []int{2, 0}}}, want: "a[2,0]"},
		{name: "iteration", path: StepPath{{StepID: "a", Iteration: 3}}, want: "a#3"},
		{
			name: "index and iteration", path: StepPath{{StepID: "a", ScatterIndex: []int{1}, Iteration: 2}},
			want: "a[1]#2",
		},
		{
			name: "index ten and iteration ten",
			path: StepPath{{StepID: "a", ScatterIndex: []int{10}, Iteration: 10}},
			want: "a[10]#10",
		},
		{
			name: "three levels",
			path: StepPath{
				{StepID: "batch", ScatterIndex: []int{2, 0}},
				{StepID: "refine", Iteration: 3},
				{StepID: "review"},
			},
			want: "batch[2,0]/refine#3/review",
		},
		{name: "slash in id", path: StepPath{{StepID: "a/b"}}, want: "a%2Fb"},
		{name: "brackets in id", path: StepPath{{StepID: "a[1]"}}, want: "a%5B1%5D"},
		{name: "hash in id", path: StepPath{{StepID: "a#2"}}, want: "a%232"},
		{name: "percent in id", path: StepPath{{StepID: "50%"}}, want: "50%25"},
		{name: "looks escaped", path: StepPath{{StepID: "a%2Fb"}}, want: "a%252Fb"},
		{
			name: "reserved characters with an index and an iteration",
			path: StepPath{{StepID: "#[/]%", ScatterIndex: []int{0}, Iteration: 1}, {StepID: "x,y"}},
			want: "%23%5B%2F%5D%25[0]#1/x,y",
		},
		{name: "unicode id", path: StepPath{{StepID: "é/ü"}}, want: "é%2Fü"},
	}
}

func TestStepPathString(t *testing.T) {
	t.Parallel()

	for _, tc := range pathCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := tc.path.String(); got != tc.want {
				t.Fatalf("String() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStepAddressStringIsOneSegment(t *testing.T) {
	t.Parallel()

	address := StepAddress{StepID: "re/view", ScatterIndex: []int{1, 2}, Iteration: 4}
	assertDeepEqual(t, "String()", address.String(), "re%2Fview[1,2]#4")
	assertDeepEqual(t, "path String()", StepPath{address}.String(), address.String())
}

func TestParseStepPathRoundTrips(t *testing.T) {
	t.Parallel()

	for _, tc := range pathCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			parsed, err := ParseStepPath(tc.want)
			if err != nil {
				t.Fatalf("ParseStepPath(%q): %v", tc.want, err)
			}

			if !parsed.Equal(tc.path) {
				t.Fatalf("ParseStepPath(%q) = %#v, want %#v", tc.want, parsed, tc.path)
			}

			if got := parsed.String(); got != tc.want {
				t.Fatalf("String() of the parsed path = %q, want %q", got, tc.want)
			}

			assertJSONRoundTrip(t, tc.path)
		})
	}
}

// assertJSONRoundTrip checks a path survives JSON, the normative form, unchanged.
func assertJSONRoundTrip(t *testing.T, path StepPath) {
	t.Helper()

	encoded, err := json.Marshal(path)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}

	var decoded StepPath

	err = json.Unmarshal(encoded, &decoded)
	if err != nil {
		t.Fatalf("json.Unmarshal(%s): %v", encoded, err)
	}

	if !decoded.Equal(path) {
		t.Fatalf("JSON round trip of %#v gave %#v", path, decoded)
	}
}

func TestParseStepPathRejects(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		key  string
	}{
		{name: "empty segment in the middle", key: "a//b"},
		{name: "leading slash", key: "/a"},
		{name: "trailing slash", key: "a/"},
		{name: "lone slash", key: "/"},
		{name: "open bracket", key: "a["},
		{name: "unclosed index", key: "a[1"},
		{name: "empty index", key: "a[]"},
		{name: "non-numeric index", key: "a[x]"},
		{name: "leading zero index", key: "a[01]"},
		{name: "negative index", key: "a[-1]"},
		{name: "plus-signed index", key: "a[+1]"},
		{name: "space in index", key: "a[1, 2]"},
		{name: "trailing comma", key: "a[1,]"},
		{name: "leading comma", key: "a[,1]"},
		{name: "index overflows int", key: "a[99999999999999999999]"},
		{name: "two indexes", key: "a[0][1]"},
		{name: "iteration zero", key: "a#0"},
		{name: "empty iteration", key: "a#"},
		{name: "leading zero iteration", key: "a#01"},
		{name: "negative iteration", key: "a#-1"},
		{name: "two iterations", key: "a#1#2"},
		{name: "iteration before index", key: "a#1[0]"},
		{name: "stray close bracket", key: "a]b"},
		{name: "text after index", key: "a[0]b"},
		{name: "text after iteration", key: "a#1b"},
		{name: "bad hex", key: "a%zz"},
		{name: "short escape", key: "a%2"},
		{name: "escape at the end", key: "a%"},
		{name: "lower-case hex", key: "a%2f"},
		{name: "escape of an unreserved byte", key: "a%41"},
		{name: "empty id with index", key: "[0]"},
		{name: "empty id with iteration", key: "#1"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			parsed, err := ParseStepPath(tc.key)
			assertErrorIs(t, "ParseStepPath("+tc.key+")", err, ErrStepPath)

			if parsed != nil {
				t.Fatalf("ParseStepPath(%q) = %#v alongside an error, want nil", tc.key, parsed)
			}
		})
	}
}

func TestStepPathJSONShape(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		wantJSON string
		path     StepPath
	}{
		{name: "step ID only", path: StepPath{{StepID: "a"}}, wantJSON: `[{"stepId":"a"}]`},
		{
			name:     "full",
			path:     StepPath{{StepID: "a", ScatterIndex: []int{1}, Iteration: 2}},
			wantJSON: `[{"stepId":"a","scatterIndex":[1],"iteration":2}]`,
		},
		{name: "nil path", path: nil, wantJSON: `[]`},
		{name: "empty path", path: StepPath{}, wantJSON: `[]`},
		{
			name:     "reserved characters stay raw",
			path:     StepPath{{StepID: "a/b#c"}, {StepID: "d"}},
			wantJSON: `[{"stepId":"a/b#c"},{"stepId":"d"}]`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			encoded, err := json.Marshal(tc.path)
			if err != nil {
				t.Fatalf("json.Marshal: %v", err)
			}

			assertDeepEqual(t, "JSON", string(encoded), tc.wantJSON)
		})
	}
}

func TestStepPathEqual(t *testing.T) {
	t.Parallel()

	base := StepPath{{StepID: "a", ScatterIndex: []int{1}}, {StepID: "b", Iteration: 2}}

	cases := []struct {
		name  string
		left  StepPath
		right StepPath
		want  bool
	}{
		{
			name:  "same",
			left:  base,
			right: StepPath{{StepID: "a", ScatterIndex: []int{1}}, {StepID: "b", Iteration: 2}},
			want:  true,
		},
		{name: "nil and empty", left: nil, right: StepPath{}, want: true},
		{
			name:  "nil and empty index",
			left:  StepPath{{StepID: "a"}},
			right: StepPath{{StepID: "a", ScatterIndex: make([]int, 0)}},
			want:  true,
		},
		{name: "prefix", left: base, right: base[:1], want: false},
		{name: "other step", left: StepPath{{StepID: "a"}}, right: StepPath{{StepID: "b"}}, want: false},
		{
			name:  "other index",
			left:  StepPath{{StepID: "a", ScatterIndex: []int{0}}},
			right: StepPath{{StepID: "a", ScatterIndex: []int{1}}},
		},
		{
			name:  "other iteration",
			left:  StepPath{{StepID: "a", Iteration: 1}},
			right: StepPath{{StepID: "a", Iteration: 2}},
		},
		{
			name:  "index against none",
			left:  StepPath{{StepID: "a", ScatterIndex: []int{0}}},
			right: StepPath{{StepID: "a"}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := tc.left.Equal(tc.right); got != tc.want {
				t.Fatalf("Equal = %v, want %v", got, tc.want)
			}

			if got := tc.right.Equal(tc.left); got != tc.want {
				t.Fatalf("Equal is not symmetric: reversed = %v, want %v", got, tc.want)
			}
		})
	}
}

// FuzzParseStepPath checks that any string ParseStepPath accepts renders back to itself, and that any path
// built from a fuzzed step ID, index and iteration survives String and ParseStepPath.
func FuzzParseStepPath(f *testing.F) {
	for _, tc := range pathCases() {
		f.Add(tc.want, "x", 0, 0)
	}

	f.Add("a%2F[1]#2/b", "%/[]#", 3, 4)

	f.Fuzz(func(t *testing.T, key, id string, coordinate, iteration int) {
		parsed, err := ParseStepPath(key)
		if err == nil && parsed.String() != key {
			t.Fatalf("ParseStepPath(%q) accepted a string that renders as %q", key, parsed.String())
		}

		if id == "" || coordinate < 0 || iteration < 0 {
			return
		}

		built := StepPath{{StepID: id, ScatterIndex: []int{coordinate}, Iteration: iteration}, {StepID: id}}

		reparsed, err := ParseStepPath(built.String())
		if err != nil || !reparsed.Equal(built) {
			t.Fatalf("ParseStepPath(%q) = %#v, %v; want %#v", built.String(), reparsed, err, built)
		}
	})
}

// jsonNull is the JSON null literal.
const jsonNull = "null"

func TestStepPathJSONDecodesTheEmptyPathAsNil(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{`[]`, jsonNull} {
		path := StepPath{{StepID: "stale"}}

		err := json.Unmarshal([]byte(raw), &path)
		if err != nil {
			t.Fatalf("json.Unmarshal(%s): %v", raw, err)
		}

		if path != nil {
			t.Fatalf("json.Unmarshal(%s) = %#v, want the nil path", raw, path)
		}
	}
}

func TestStepPathJSONRejectsWhatTheStringFormCannotHold(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		raw  string
	}{
		{name: "empty step ID", raw: `[{"stepId":""}]`},
		{name: "missing step ID", raw: `[{"iteration":1}]`},
		{name: "negative scatter index", raw: `[{"stepId":"a","scatterIndex":[0,-1]}]`},
		{name: "negative iteration", raw: `[{"stepId":"a","iteration":-3}]`},
		{name: "bad segment after a good one", raw: `[{"stepId":"a"},{"stepId":""}]`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var path StepPath

			err := json.Unmarshal([]byte(tc.raw), &path)
			assertErrorIs(t, "json.Unmarshal("+tc.raw+")", err, ErrStepPath)

			var address StepAddress

			if tc.raw[1:len(tc.raw)-1] != "" && !strings.Contains(tc.raw, "},{") {
				err = json.Unmarshal([]byte(tc.raw[1:len(tc.raw)-1]), &address)
				assertErrorIs(t, "json.Unmarshal of the address", err, ErrStepPath)
			}
		})
	}
}

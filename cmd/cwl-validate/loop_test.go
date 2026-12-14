package main

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// The flags the loop tests pass.
const (
	flagEnableExt = "-enable-ext"
	flagStrict    = "-strict"
)

func TestEnableExtAcceptsALoop(t *testing.T) {
	t.Parallel()

	loop := filepath.Join("testdata", "loop.cwl")

	tests := []struct {
		wantErr error
		name    string
		args    []string
		stdout  []string
		stderr  []string
	}{
		{
			name:    "without -enable-ext",
			args:    []string{loop},
			wantErr: errInvalid,
			stderr:  []string{"loop.cwl: INVALID", "http://commonwl.org/cwltool#Loop"},
		},
		{
			name:   "with -enable-ext",
			args:   []string{flagEnableExt, loop},
			stdout: []string{"loop.cwl: valid Workflow"},
		},
		{
			name:   "with -enable-ext and -strict",
			args:   []string{flagEnableExt, flagStrict, loop},
			stdout: []string{"loop.cwl: valid Workflow"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := exercise(t, tc.args...)
			if !errors.Is(got.err, tc.wantErr) || (tc.wantErr == nil) != (got.err == nil) {
				t.Fatalf("run error = %v, want %v\n%s", got.err, tc.wantErr, got.stderr)
			}

			requireContains(t, got.stdout, tc.stdout)
			requireContains(t, got.stderr, tc.stderr)
		})
	}
}

// TestAnOlderDocumentsLoopIsInvalidInEveryMode checks that a loop requirement in a v1.0 document is never
// silently dropped: strict validation refuses the unknown requirement, and without -strict the decoder
// refuses the loop because the document is older than v1.2, with or without the extension.
func TestAnOlderDocumentsLoopIsInvalidInEveryMode(t *testing.T) {
	t.Parallel()

	loop := filepath.Join("testdata", "loop_v1_0.cwl")

	tests := []struct {
		args   []string
		reason string
	}{
		{args: []string{loop}, reason: "applies to CWL v1.2 documents only"},
		{args: []string{flagEnableExt, loop}, reason: "applies to CWL v1.2 documents only"},
		{args: []string{flagStrict, loop}, reason: `the field "loopWhen" is not declared`},
		{args: []string{flagStrict, flagEnableExt, loop}, reason: `the field "loopWhen" is not declared`},
	}

	for _, tc := range tests {
		t.Run(strings.Join(tc.args[:len(tc.args)-1], " "), func(t *testing.T) {
			t.Parallel()

			got := exercise(t, append([]string{"-verbose"}, tc.args...)...)
			if !errors.Is(got.err, errInvalid) {
				t.Fatalf("run error = %v, want errInvalid\n%s", got.err, got.stdout)
			}

			requireContains(t, got.stderr, []string{"loop_v1_0.cwl: INVALID", tc.reason})
		})
	}
}

package main

import (
	"errors"
	"path/filepath"
	"testing"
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
			args:   []string{"-enable-ext", loop},
			stdout: []string{"loop.cwl: valid Workflow"},
		},
		{
			name:   "with -enable-ext and -strict",
			args:   []string{"-enable-ext", "-strict", loop},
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

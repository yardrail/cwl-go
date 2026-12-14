package cwlexec

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
)

var _ Invocation = (*localInvocation)(nil)

// localInvocation is the [Invocation] for tools running directly on this host.
type localInvocation struct {
	outdir  string
	tmpdir  string
	scratch string
	outfs   *LocalDirFS
	stgfs   *LocalDirFS
	tmpfs   *LocalDirFS
}

// newLocalInvocation makes the local output and temporary directories (or temporary ones for empty
// paths) and an [Invocation] running the tool in them on this host.
func newLocalInvocation(outDir, tmpDir string) (localDirs, error) {
	dirs, err := localWorkDirs(outDir, tmpDir)
	if err != nil {
		return localDirs{}, err
	}

	outdir, tmpdir := dirs.outdir, dirs.tmpdir

	var scratch string
	if tmpDir == "" {
		scratch = tmpdir
	}

	local := &localInvocation{
		outdir:  outdir,
		tmpdir:  tmpdir,
		scratch: scratch,
		outfs:   NewLocalDirFS(outdir),
		stgfs:   NewLocalDirFS(tmpdir),
		tmpfs:   NewLocalDirFS(tmpdir),
	}

	return localDirs{inv: local, workDirs: dirs}, nil
}

// localWorkDirs makes a tool's local output and temporary directories, or temporary ones for empty
// paths, and returns them.
func localWorkDirs(outDir, tmpDir string) (workDirs, error) {
	outdir, err := ensureDir(outDir, "cwl-out-")
	if err != nil {
		return workDirs{}, err
	}

	tmpdir, err := ensureDir(tmpDir, "cwl-tmp-")
	if err != nil {
		return workDirs{}, err
	}

	return workDirs{outdir: outdir, tmpdir: tmpdir}, nil
}

// ensureDir creates the given directory (or a temp directory if path is empty).
func ensureDir(path, prefix string) (string, error) {
	if path == "" {
		return os.MkdirTemp("", prefix)
	}

	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%w: %q", ErrInvocationDir, path)
	}

	return path, os.MkdirAll(path, stageDirPerm)
}

// makeLocalDir makes the engine's own local directory at path, and its parents.
func makeLocalDir(path string) error {
	return os.MkdirAll(path, stageDirPerm)
}

// removeLocalDir removes the engine's own local directory at path and everything under it.
func removeLocalDir(path string) error {
	return os.RemoveAll(path)
}

// localOutputDir makes the engine's own local output directory, path or a fresh temporary one, and
// returns it with a [WriteFS] over it.
func localOutputDir(path, prefix string) (string, WriteFS, error) {
	dir, err := ensureDir(path, prefix)
	if err != nil {
		return "", nil, err
	}

	return dir, NewLocalDirFS(dir), nil
}

func (l *localInvocation) StageFS() WriteFS { return l.stgfs }
func (l *localInvocation) OutFS() WriteFS   { return l.outfs }
func (l *localInvocation) TmpFS() WriteFS   { return l.tmpfs }

func (l *localInvocation) Run(ctx context.Context, spec *ProcessSpec) (*ProcessResult, error) {
	code, err := RunProcess(ctx, spec)

	// Streams go to files per spec; no in-memory capture (CaptureLimit 0).
	return &ProcessResult{ExitCode: code}, err //nolint:exhaustruct_v5 // no capture fields for local exec
}

func (l *localInvocation) Close() error {
	if l.scratch == "" {
		return nil
	}

	return os.RemoveAll(l.scratch)
}

// OutDir returns the absolute host path for the output directory.
func (l *localInvocation) OutDir() string { return l.outdir }

// TmpDir returns the absolute host path for the temp directory.
func (l *localInvocation) TmpDir() string { return l.tmpdir }

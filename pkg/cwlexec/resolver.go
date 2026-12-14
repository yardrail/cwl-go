package cwlexec

import (
	"errors"
	"fmt"
	"io/fs"
	"strings"
)

// OutputRewriter is optionally implemented by an [Invocation] that needs to
// transform output paths after collection (e.g. from temp paths to S3 keys).
// cwl-go discovers it via type assertion after output collection.
type OutputRewriter interface {
	RewriteOutputPaths(outputs map[string]any) map[string]any
}

// OutputResolver is how the engine reads File and Directory values: the Files a job order or a document's
// defaults name (for size, checksum and loadContents), Directory listings, secondaryFiles, the sources
// staged into a tool's working directory, and the outputs of earlier steps. The engine does no other
// reading of a value's path. The returned [fs.FS] is rooted at a directory containing the file; rel is
// the path within that FS.
//
// Set via [Config.OutputResolver] (and [WithJobFiles] for job orders). Without one every read fails with
// [ErrFileAccessDenied]; [LocalResolver] reads the local file system.
type OutputResolver interface {
	ResolveOutputFS(path string) (fsys fs.FS, rel string, err error)

	// ResolveOutputDirFS returns a readable [fs.FS] rooted at the directory
	// identified by path. The caller walks this FS directly rather than
	// constructing child paths — this avoids filepath.Join mangling URIs.
	// A path that is not a directory fails wrapping [ErrNotDirectory].
	ResolveOutputDirFS(path string) (fs.FS, error)
}

// SymlinkResolver is optionally implemented by an [OutputResolver] whose paths can be symbolic links,
// such as [LocalResolver]. Output collection uses it to recognize an output that is an input reached
// through a link. A resolver without it has its paths compared as written.
type SymlinkResolver interface {
	ResolveSymlinks(path string) (string, error)
}

// ErrNotDirectory reports a path that is not a directory or whose resolver
// does not support directory resolution.
var ErrNotDirectory = errors.New("path is not a directory")

// ErrFileAccessDenied reports a read of a File or Directory value with no [OutputResolver] configured:
// the engine reads values only through the resolver the host supplies.
var ErrFileAccessDenied = errors.New("reading files is denied: no OutputResolver is configured")

// CopyOptimizer is optionally implemented by an [OutputResolver] that can copy
// files directly between storage locations without streaming bytes through the
// process (e.g. S3 server-side CopyObject).
type CopyOptimizer interface {
	// CopyDirect copies the file at srcPath into dest at destName. Returns true
	// if the optimization was applied. Returns false if source and destination
	// are on different backends — the caller falls back to read-then-write.
	CopyDirect(srcPath string, dest WriteFS, destName string) (bool, error)
}

// DenyResolver returns a resolver that reads nothing: every resolution fails with [ErrFileAccessDenied]
// naming the path. It is what a nil resolver means.
func DenyResolver() OutputResolver {
	return denyResolver{}
}

// denyResolver is the resolver [DenyResolver] returns.
type denyResolver struct{}

func (denyResolver) ResolveOutputFS(path string) (fs.FS, string, error) {
	return nil, "", fmt.Errorf("%w: %s", ErrFileAccessDenied, path)
}

func (denyResolver) ResolveOutputDirFS(path string) (fs.FS, error) {
	return nil, fmt.Errorf("%w: %s", ErrFileAccessDenied, path)
}

// filesOf returns r, or [DenyResolver] when r is nil.
func filesOf(r OutputResolver) OutputResolver {
	if r == nil {
		return DenyResolver()
	}

	return r
}

// statPath stats the value at path through files.
func statPath(files OutputResolver, path string) (fs.FileInfo, error) {
	fsys, rel, err := filesOf(files).ResolveOutputFS(path)
	if err != nil {
		return nil, err
	}

	return fs.Stat(fsys, rel)
}

// parentFS resolves the file at path through files and returns an FS holding it and the directory path
// that FS is rooted at, so that dir joined with the file's name is path.
func parentFS(files OutputResolver, path string) (fs.FS, string, error) {
	fsys, rel, err := filesOf(files).ResolveOutputFS(path)
	if err != nil {
		return nil, "", err
	}

	if path == rel {
		return fsys, ".", nil
	}

	dir, ok := strings.CutSuffix(path, "/"+rel)
	if !ok || dir == "" {
		return nil, "", fmt.Errorf("%w: the resolver placed %s at %q", fs.ErrInvalid, path, rel)
	}

	return fsys, dir, nil
}

// resolveSymlinks resolves path's symbolic links through files, or returns path as written when files
// cannot or the path does not resolve.
func resolveSymlinks(files OutputResolver, path string) string {
	resolver, ok := files.(SymlinkResolver)
	if !ok {
		return path
	}

	resolved, err := resolver.ResolveSymlinks(path)
	if err != nil {
		return path
	}

	return resolved
}

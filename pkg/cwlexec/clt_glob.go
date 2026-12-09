package cwlexec

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// Globbing a finished tool's output directory to collect File/Directory values.

// Errors reported while globbing an output directory. Use [errors.Is] to test.
var (
	// ErrGlobEscape reports a glob pattern resolving outside the output directory.
	ErrGlobEscape = errors.New("glob pattern resolves outside the output directory")
	// ErrGlobSymlink reports a symlink leading outside output and input directories.
	ErrGlobSymlink = errors.New("globbed symlink leads outside the output and input directories")
	// ErrGlobPattern reports invalid glob(3) syntax.
	ErrGlobPattern = errors.New("malformed glob pattern")
	// ErrGlobValue reports a glob expression that is not a string or string array.
	ErrGlobValue = errors.New("glob expression did not produce a string or array of strings")
	// ErrContentsTooLarge reports a loadContents file over 64 KiB.
	ErrContentsTooLarge = errors.New("loadContents: file is over the 64 KiB limit")
	// ErrContentsNotText reports a loadContents file that is not valid UTF-8.
	ErrContentsNotText = errors.New("loadContents: file is not UTF-8 text")
)

// globValues matches patterns against the output directory and builds
// File/Directory values, sorted within each pattern.
func (c *outputCollector) globValues(
	patterns []string, binding *cwlcore.CommandOutputBinding,
) ([]cwlcore.FileOrDirectory, error) {
	collected := make([]cwlcore.FileOrDirectory, 0, len(patterns))

	for _, pattern := range patterns {
		values, err := c.globOne(pattern, binding)
		if err != nil {
			return nil, err
		}

		collected = append(collected, values...)
	}

	return collected, nil
}

// globOne matches one pattern. An empty pattern matches nothing.
func (c *outputCollector) globOne(
	pattern string, binding *cwlcore.CommandOutputBinding,
) ([]cwlcore.FileOrDirectory, error) {
	if pattern == "" {
		return nil, nil
	}

	matches, err := c.globMatches(pattern)
	if err != nil {
		return nil, err
	}

	values := make([]cwlcore.FileOrDirectory, 0, len(matches))

	for _, local := range matches {
		value, err := c.collectMatch(local, binding)
		if err != nil {
			return nil, err
		}

		values = append(values, value)
	}

	return values, nil
}

// collectMatch builds a value for one matched path after checking containment.
func (c *outputCollector) collectMatch(
	local string, binding *cwlcore.CommandOutputBinding,
) (cwlcore.FileOrDirectory, error) {
	err := c.checkRetrievable(local)
	if err != nil {
		return nil, err
	}

	return outCollectPath(local, binding, c.outfs, c.outdir, c.checksums)
}

// checkRetrievable rejects a matched path whose symlink chain leads outside the output and input directories.
func (c *outputCollector) checkRetrievable(local string) error {
	var resolved string

	if se, ok := c.outfs.(SymlinkEvaluator); ok {
		rel := c.relOutPath(local)

		relResolved, err := se.EvalSymlinks(rel)
		if err != nil {
			return err
		}

		resolved = filepath.Join(c.outroot, filepath.FromSlash(relResolved))
	} else {
		resolved = local
	}

	if outWithinDir(c.outroot, resolved) || c.fromInput(local) || c.fromInput(resolved) {
		return nil
	}

	return fmt.Errorf("%w: %q leads to %q, which is neither inside %q nor one of the inputs %s",
		ErrGlobSymlink, local, resolved, c.outroot, outQuoted(c.roots))
}

// fromInput reports whether local is under one of the invocation's input roots.
func (c *outputCollector) fromInput(local string) bool {
	return slices.ContainsFunc(c.roots, func(root string) bool { return outWithinDir(root, local) })
}

// publishable reports whether local is under the output directory or an input root.
func (c *outputCollector) publishable(local string) bool {
	return outWithinDir(c.outdir, local) || c.fromInput(local)
}

// outRootForms is how many forms of each root are recorded: declared and symlink-resolved.
const outRootForms = 2

// outAllowedRoots collects all input and staged paths (both declared and symlink-resolved) for containment checks.
func outAllowedRoots(inputs map[string]any, scope *cwlcore.RequirementScope) []string {
	declared := outInputRoots(inputs, make([]string, 0, len(inputs)))
	declared = outStagedRoots(scope, declared)

	roots := make([]string, 0, len(declared)*outRootForms)
	for _, root := range declared {
		roots = append(roots, root, outResolvePath(root))
	}

	slices.Sort(roots)

	return slices.Compact(roots)
}

// outStagedRoots appends host paths from InitialWorkDirRequirement entries.
func outStagedRoots(scope *cwlcore.RequirementScope, roots []string) []string {
	requirement, found := initialWorkDir(scope)
	if !found {
		return roots
	}

	for _, entry := range requirement.Listing.Entries() {
		roots = outEntryRoots(entry, roots)
	}

	return roots
}

// outEntryRoots appends paths from one listing entry.
func outEntryRoots(entry cwlcore.InitialWorkDirEntry, roots []string) []string {
	switch entry.Kind() {
	case cwlcore.ValueFile:
		return outStagedRoot(entry.File(), roots)
	case cwlcore.ValueDirectory:
		return outStagedRoot(entry.Directory(), roots)
	case cwlcore.ValueList:
		for _, object := range entry.Objects() {
			roots = outStagedRoot(object, roots)
		}

		return roots
	default:
		return roots
	}
}

// outStagedRoot appends the local path of a staged value, if it has one.
func outStagedRoot(value cwlcore.FileOrDirectory, roots []string) []string {
	NormalizeValuePaths(value)

	local := pathOf(value)
	if local == "" {
		return roots
	}

	return append(roots, local)
}

// outResolvePath resolves symlinks, returning the original path on error.
func outResolvePath(local string) string {
	resolved, err := filepath.EvalSymlinks(local)
	if err != nil {
		return local
	}

	return resolved
}

// outInputRoots recursively collects filesystem paths from an input value.
func outInputRoots(value any, roots []string) []string {
	switch typed := value.(type) {
	case map[string]any:
		return outObjectRoots(typed, roots)
	case []any:
		for _, item := range typed {
			roots = outInputRoots(item, roots)
		}

		return roots
	default:
		return roots
	}
}

// outObjectRoots collects the path of an object and its nested fields.
func outObjectRoots(object map[string]any, roots []string) []string {
	root := outInputRoot(object)
	if root != "" {
		roots = append(roots, root)
	}

	for _, field := range object {
		roots = outInputRoots(field, roots)
	}

	return roots
}

// outInputRoot returns the path of a File or Directory object, or "" if not applicable.
func outInputRoot(object map[string]any) string {
	class := outTextField(object, outKeyClass)
	if class != cwlcore.ClassFile && class != cwlcore.ClassDirectory {
		return ""
	}

	return outTextField(object, outKeyPath)
}

// globMatches returns sorted absolute paths matching one pattern via the output FS.
func (c *outputCollector) globMatches(pattern string) ([]string, error) {
	resolved, err := c.resolveGlob(pattern)
	if err != nil {
		return nil, err
	}

	relPattern := c.relOutPath(resolved)

	var relMatches []string

	if gfs, ok := c.outfs.(GlobFS); ok {
		relMatches, err = gfs.Glob(relPattern)
	} else {
		relMatches, err = fs.Glob(c.outfs, relPattern)
	}

	if err != nil {
		return nil, fmt.Errorf("%w %q: %w", ErrGlobPattern, pattern, err)
	}

	matches := make([]string, 0, len(relMatches))
	for _, rel := range relMatches {
		matches = append(matches, filepath.Join(c.outdir, filepath.FromSlash(rel)))
	}

	slices.Sort(matches)

	return matches, nil
}

// resolveGlob makes a pattern absolute within the output directory, or rejects it as an escape.
func (c *outputCollector) resolveGlob(pattern string) (string, error) {
	resolved := filepath.Join(c.outdir, pattern)
	if filepath.IsAbs(pattern) {
		resolved = filepath.Clean(pattern)
	}

	if !outWithinDir(c.outdir, resolved) {
		return "", fmt.Errorf("%w: %q denotes %q, which is not inside %q",
			ErrGlobEscape, pattern, resolved, c.outdir)
	}

	return resolved, nil
}

// outWithinDir reports whether local is dir or a descendant of dir.
func outWithinDir(dir, local string) bool {
	return local == dir || strings.HasPrefix(local, dir+string(filepath.Separator))
}

// globPatterns expands a binding's glob entries into patterns.
func (c *outputCollector) globPatterns(binding *cwlcore.CommandOutputBinding) ([]string, error) {
	patterns := make([]string, 0, len(binding.Glob))

	for _, declared := range binding.Glob {
		expanded, err := c.globPattern(declared)
		if err != nil {
			return nil, err
		}

		patterns = append(patterns, expanded...)
	}

	return patterns, nil
}

// globPattern expands one glob entry (literal or expression).
func (c *outputCollector) globPattern(declared cwlcore.Expression) ([]string, error) {
	text := string(declared)
	if !cwlcore.NeedsParsing(text) {
		return []string{text}, nil
	}

	value, err := c.eval.Eval(text, c.context(nil))
	if err != nil {
		return nil, err
	}

	return outGlobStrings(value)
}

// outGlobStrings normalizes a glob expression result. Null means no patterns.
func outGlobStrings(value any) ([]string, error) {
	switch typed := value.(type) {
	case nil:
		return nil, nil
	case string:
		return []string{typed}, nil
	case []any:
		return outGlobStringList(typed)
	default:
		return nil, fmt.Errorf("%w: got %s", ErrGlobValue, cwlcore.TypeName(value))
	}
}

// outGlobStringList converts a []any of strings to []string.
func outGlobStringList(values []any) ([]string, error) {
	patterns := make([]string, 0, len(values))

	for _, value := range values {
		text, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("%w: array holds %s", ErrGlobValue, cwlcore.TypeName(value))
		}

		patterns = append(patterns, text)
	}

	return patterns, nil
}

// outRelSlash converts an absolute host path to a slash-separated path relative to outdir.
func outRelSlash(outdir, local string) (string, error) {
	rel, err := filepath.Rel(outdir, local)
	if err != nil {
		return "", err
	}

	return filepath.ToSlash(rel), nil
}

// outCollectPath builds a File or Directory value for a matched path via the given FS.
func outCollectPath(
	local string, binding *cwlcore.CommandOutputBinding, fsys fs.FS, outdir string, sums outChecksums,
) (cwlcore.FileOrDirectory, error) {
	rel, err := outRelSlash(outdir, local)
	if err != nil {
		return nil, err
	}

	info, err := fs.Stat(fsys, rel)
	if err != nil {
		return nil, err
	}

	if info.IsDir() {
		return outCollectDirectory(local, binding.LoadListing, fsys, outdir, sums)
	}

	return outCollectFile(local, binding, fsys, outdir, sums, info)
}

// outCollectFile builds a File value with size, checksum unless sums skips it, and optionally contents
// via the given FS. known is metadata the caller already has for local, or nil; see [outMeasureFS].
func outCollectFile(
	local string, binding *cwlcore.CommandOutputBinding, fsys fs.FS, outdir string, sums outChecksums,
	known fs.FileInfo,
) (*cwlcore.File, error) {
	rel, err := outRelSlash(outdir, local)
	if err != nil {
		return nil, err
	}

	stats, err := outMeasureFS(fsys, rel, outNeed{
		checksum: sums == outComputeChecksums,
		contents: binding.LoadContents,
	}, known)
	if err != nil {
		return nil, err
	}

	file := outNewFile(local)
	file.Size = cwlcore.NewOptInt(stats.size)
	file.Checksum = stats.checksum

	if !binding.LoadContents {
		return file, nil
	}

	return outWithContents(file, &stats)
}

// outMeasureFile builds a File value with size and checksum but no contents, reading from the host FS.
func outMeasureFile(local string) (*cwlcore.File, error) {
	return outCollectFile(
		local,
		&cwlcore.CommandOutputBinding{OutputEval: "", LoadListing: "", Glob: nil, LoadContents: false},
		NewLocalDirFS(filepath.Dir(local)), filepath.Dir(local), outComputeChecksums, nil,
	)
}

// outMeasureFileFS builds a File value with size, checksum unless sums skips it, and no contents,
// reading from fsys. known is metadata the caller already has for local, or nil.
func outMeasureFileFS(
	local string, fsys fs.FS, outdir string, sums outChecksums, known fs.FileInfo,
) (*cwlcore.File, error) {
	return outCollectFile(
		local,
		&cwlcore.CommandOutputBinding{OutputEval: "", LoadListing: "", Glob: nil, LoadContents: false},
		fsys, outdir, sums, known,
	)
}

// outWithContents populates File.Contents from the digested bytes, enforcing the 64 KiB and UTF-8 constraints.
func outWithContents(file *cwlcore.File, stats *outFileStats) (*cwlcore.File, error) {
	if stats.size > joMaxContentsBytes {
		return nil, fmt.Errorf("%w: %s is %d bytes, over %d",
			ErrContentsTooLarge, file.Path(), stats.size, joMaxContentsBytes)
	}

	if !utf8.Valid(stats.head) {
		return nil, fmt.Errorf("%w: %s", ErrContentsNotText, file.Path())
	}

	file.Contents = cwlcore.NewOptString(string(stats.head))

	return file, nil
}

// outListingDepth controls directory walk depth.
type outListingDepth uint8

const (
	// outShallowWalk reads one level.
	outShallowWalk outListingDepth = iota

	// outDeepWalk reads the full tree.
	outDeepWalk
)

// outCollectDirectory builds a Directory value with listing depth per loadListing. nil listing means unread.
func outCollectDirectory(
	local string, mode cwlcore.LoadListingEnum, fsys fs.FS, outdir string, sums outChecksums,
) (*cwlcore.Directory, error) {
	switch mode {
	case cwlcore.LoadListingShallow:
		return outListDirectory(local, outShallowWalk, nil, fsys, outdir, sums)
	case cwlcore.LoadListingDeep:
		rel, err := outRelSlash(outdir, local)
		if err != nil {
			return nil, err
		}

		return outListDirectory(
			local, outDeepWalk, []string{outResolveWalkKey(fsys, rel)}, fsys, outdir, sums,
		)
	default:
		return outNewDirectory(local), nil
	}
}

// outListDirectory builds a Directory with its listing read via fsys. walked prevents cycles.
func outListDirectory(
	local string, depth outListingDepth, walked []string, fsys fs.FS, outdir string, sums outChecksums,
) (*cwlcore.Directory, error) {
	rel, err := outRelSlash(outdir, local)
	if err != nil {
		return nil, err
	}

	entries, err := fs.ReadDir(fsys, rel)
	if err != nil {
		return nil, err
	}

	dir := outNewDirectory(local)
	listing := make([]cwlcore.FileOrDirectory, 0, len(entries))

	for _, entry := range entries {
		value, err := outListingEntry(
			cwlcore.PathJoin(local, entry.Name()), entry, depth, walked, fsys, outdir, sums,
		)
		if err != nil {
			return nil, err
		}

		listing = append(listing, value)
	}

	dir.Listing = listing

	return dir, nil
}

// outListingEntry builds one directory listing entry. Deep-walked subdirs get their own listing.
func outListingEntry(
	local string, entry fs.DirEntry, depth outListingDepth, walked []string, fsys fs.FS, outdir string,
	sums outChecksums,
) (cwlcore.FileOrDirectory, error) {
	rel, err := outRelSlash(outdir, local)
	if err != nil {
		return nil, err
	}

	info, err := outEntryInfo(fsys, rel, entry)
	if err != nil {
		return nil, err
	}

	if !info.IsDir() {
		return outMeasureFileFS(local, fsys, outdir, sums, info)
	}

	if depth != outDeepWalk {
		return outNewDirectory(local), nil
	}

	// For cycle detection, resolve symlinks when the FS supports it so that a symlink
	// back to an ancestor is detected by its resolved path rather than the growing
	// chain of link names.
	walkKey := rel
	if se, ok := fsys.(SymlinkEvaluator); ok {
		resolved, evalErr := se.EvalSymlinks(rel)
		if evalErr == nil {
			walkKey = resolved
		}
	}

	if outAlreadyWalked(walkKey, walked) {
		return outNewDirectory(local), nil
	}

	return outListDirectory(local, outDeepWalk, append(walked, walkKey), fsys, outdir, sums)
}

// outEntryInfo returns the metadata of a listing entry at rel: the listing's own for a plain file or
// directory, which a remote listing already holds, and a Stat that follows the link for anything else.
func outEntryInfo(fsys fs.FS, rel string, entry fs.DirEntry) (fs.FileInfo, error) {
	if entry.Type()&^fs.ModeDir == 0 {
		info, err := entry.Info()
		if err == nil {
			return info, nil
		}
	}

	return fs.Stat(fsys, rel)
}

// outResolveWalkKey resolves a relative path through SymlinkEvaluator if available,
// returning the original path if not. Used to seed the walked list with the resolved
// path of the starting directory so that symlink loops are detected.
func outResolveWalkKey(fsys fs.FS, relSlash string) string {
	if se, ok := fsys.(SymlinkEvaluator); ok {
		resolved, err := se.EvalSymlinks(relSlash)
		if err == nil {
			return resolved
		}
	}

	return relSlash
}

// outAlreadyWalked detects directory cycles by comparing relative paths.
func outAlreadyWalked(rel string, walked []string) bool {
	return slices.Contains(walked, rel)
}

// outNewFile builds a File value from a path with derived name fields.
func outNewFile(local string) *cwlcore.File {
	basename := filepath.Base(local)
	parts := outSplitName(basename)

	file := &cwlcore.File{
		Node:           nil,
		Basename:       basename,
		Nameroot:       parts.root,
		Nameext:        parts.ext,
		Checksum:       "",
		Format:         "",
		Size:           cwlcore.OptInt{},
		Contents:       cwlcore.OptString{},
		SecondaryFiles: nil,
	}
	file.SetPath(local)

	return file
}

// Completing directory listings at the engine boundary. Done once on output, not during
// collection, so in-flight values reflect current disk state rather than frozen snapshots.

// outFillListings ensures every Directory in value has a listing. Errors are silently ignored.
func outFillListings(value any, fsys fs.FS, outdir string, sums outChecksums) {
	switch typed := value.(type) {
	case *cwlcore.Directory:
		if typed != nil {
			outFillDirectory(typed, fsys, outdir, sums)
		}
	case *cwlcore.File:
		if typed != nil {
			outFillEntries(typed.SecondaryFiles, fsys, outdir, sums)
		}
	case []any:
		for _, item := range typed {
			outFillListings(item, fsys, outdir, sums)
		}
	case map[string]any:
		for _, field := range typed {
			outFillListings(field, fsys, outdir, sums)
		}
	default:
	}
}

// outFillListingsLocal is the host-filesystem variant of [outFillListings]. Each Directory
// is read through a [LocalDirFS] rooted at its own path — the explicit choice for code
// that knows its values live on the host, such as workflow-level output assembly. Listed Files are
// hashed unless sums skips checksums.
func outFillListingsLocal(value any, sums outChecksums) {
	switch typed := value.(type) {
	case *cwlcore.Directory:
		if typed != nil {
			outFillDirectoryLocal(typed, sums)
		}
	case *cwlcore.File:
		if typed != nil {
			outFillEntriesLocal(typed.SecondaryFiles, sums)
		}
	case []any:
		for _, item := range typed {
			outFillListingsLocal(item, sums)
		}
	case map[string]any:
		for _, field := range typed {
			outFillListingsLocal(field, sums)
		}
	default:
	}
}

// outFillEntriesLocal is the host-filesystem variant of [outFillEntries].
func outFillEntriesLocal(entries []cwlcore.FileOrDirectory, sums outChecksums) {
	for _, entry := range entries {
		outFillListingsLocal(entry, sums)
	}
}

// outFillDirectoryLocal completes one Directory using the host filesystem.
func outFillDirectoryLocal(dir *cwlcore.Directory, sums outChecksums) {
	if dir.Listing != nil {
		outFillEntriesLocal(dir.Listing, sums)

		return
	}

	if dir.Path() == "" {
		return
	}

	dir.Listing = outReadListing(dir.Path(), NewLocalDirFS(dir.Path()), dir.Path(), sums)
}

// outFillEntries completes listings for each entry.
func outFillEntries(entries []cwlcore.FileOrDirectory, fsys fs.FS, outdir string, sums outChecksums) {
	for _, entry := range entries {
		outFillListings(entry, fsys, outdir, sums)
	}
}

// outFillDirectory completes one Directory. Existing listings are kept and descended into.
func outFillDirectory(dir *cwlcore.Directory, fsys fs.FS, outdir string, sums outChecksums) {
	if dir.Listing != nil {
		outFillEntries(dir.Listing, fsys, outdir, sums)

		return
	}

	dir.Listing = outReadListing(dir.Path(), fsys, outdir, sums)
}

// outReadListing reads the full tree under local, returning nil on error.
func outReadListing(local string, fsys fs.FS, outdir string, sums outChecksums) []cwlcore.FileOrDirectory {
	rel, relErr := filepath.Rel(outdir, local)
	if relErr != nil {
		return nil
	}

	relSlash := filepath.ToSlash(rel)

	info, err := fs.Stat(fsys, relSlash)
	if err != nil || !info.IsDir() {
		return nil
	}

	read, err := outListDirectory(
		local, outDeepWalk, []string{outResolveWalkKey(fsys, relSlash)}, fsys, outdir, sums,
	)
	if err != nil {
		return nil
	}

	return read.Listing
}

// outNewDirectory builds a Directory value from a path.
func outNewDirectory(local string) *cwlcore.Directory {
	return cwlcore.NewDirectoryAtPath(local)
}

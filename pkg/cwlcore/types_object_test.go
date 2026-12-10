package cwlcore

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestFileAndDirectoryClass(t *testing.T) {
	t.Parallel()

	tests := []struct {
		object FileOrDirectory
		name   string
		want   string
	}{
		{name: ClassFile, object: &File{}, want: ClassFile},
		{name: ClassDirectory, object: &Directory{}, want: ClassDirectory},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := tc.object.Class(); got != tc.want {
				t.Errorf("Class() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestIsFileOrDirectoryMarkerMethod calls the sealed-interface marker method
// directly on both implementations, matching the allProcesses()-style
// completeness convention: an empty body, never invoked by production code.
func TestIsFileOrDirectoryMarkerMethod(t *testing.T) {
	t.Parallel()

	for _, obj := range []FileOrDirectory{&File{}, &Directory{}} {
		obj.isFileOrDirectory()
	}
}

func TestFileAndDirectoryAreRecursive(t *testing.T) {
	t.Parallel()

	// The two types are mutually recursive through File.SecondaryFiles and
	// Directory.Listing, and a type switch over FileOrDirectory is how a
	// consumer walks the tree.
	index := &File{Basename: "reads.bam.bai"}
	reads := &File{Basename: "reads.bam", SecondaryFiles: []FileOrDirectory{index}}
	dir := &Directory{Basename: "run", Listing: []FileOrDirectory{reads, &Directory{Basename: "logs"}}}

	got := countObjects(dir)
	if got.files != 2 || got.dirs != 2 {
		t.Errorf("walk found %d files and %d directories, want 2 and 2", got.files, got.dirs)
	}
}

// objectCounts is what countObjects tallies.
type objectCounts struct {
	files int
	dirs  int
}

// add returns the sum of two tallies.
func (c objectCounts) add(other objectCounts) objectCounts {
	return objectCounts{files: c.files + other.files, dirs: c.dirs + other.dirs}
}

// countObjects walks a filesystem value and counts what it finds, exercising
// both recursive edges.
func countObjects(object FileOrDirectory) objectCounts {
	switch v := object.(type) {
	case *File:
		counts := objectCounts{files: 1}
		for _, child := range v.SecondaryFiles {
			counts = counts.add(countObjects(child))
		}

		return counts
	case *Directory:
		counts := objectCounts{dirs: 1}
		for _, child := range v.Listing {
			counts = counts.add(countObjects(child))
		}

		return counts
	default:
		return objectCounts{}
	}
}

func TestFileZeroValue(t *testing.T) {
	t.Parallel()

	// A File whose size and contents were never supplied must not look like
	// an empty file literal.
	var file File

	if file.Size.IsSet() || file.Contents.IsSet() {
		t.Error("the zero File claims a size or contents")
	}

	if file.SecondaryFiles != nil || file.Node != nil {
		t.Error("the zero File carries secondary files or a node")
	}

	// A nil Listing means "fetch it from Location", not "empty directory".
	var dir Directory
	if dir.Listing != nil {
		t.Error("the zero Directory carries a listing")
	}
}

// TestFilesystemValueFieldsMatchSchema checks, field by field, that File and
// Directory carry exactly what the vendored schema declares — no more, and
// crucially no less. It uses reflection rather than a hand-written list of Go
// field names so that adding a field to the struct without adding it to the
// schema, or the reverse, fails here rather than silently dropping a CWL
// feature at decode time.
func TestFilesystemValueFieldsMatchSchema(t *testing.T) {
	t.Parallel()

	tests := []struct {
		value  any
		record string
	}{
		{record: ClassFile, value: File{}},
		{record: ClassDirectory, value: Directory{}},
	}

	declared := recordFieldSets(t)

	for _, tc := range tests {
		t.Run(tc.record, func(t *testing.T) {
			t.Parallel()

			want, ok := declared[tc.record]
			if !ok {
				t.Fatalf("the vendored schema declares no %q record", tc.record)
			}

			assertSameNames(t, tc.record+" field", want, documentFieldNames(tc.value))
		})
	}
}

// documentFieldNames returns the document keys a value's exported Go fields
// correspond to, sorted. Node is skipped because it holds the source node
// rather than a document field, and "class" is added because it is a schema
// field answered by the Class method rather than stored.
func documentFieldNames(value any) []string {
	typ := reflect.TypeOf(value)

	names := make([]string, 0, typ.NumField()+1)
	names = append(names, "class")

	for field := range typ.Fields() {
		name := field.Name
		if name == "Node" {
			continue
		}

		names = append(names, strings.ToLower(name[:1])+name[1:])
	}

	slices.Sort(names)

	return names
}

// recordFieldSets maps each vendored record's local name to its declared field
// names, sorted.
func recordFieldSets(t *testing.T) map[string][]string {
	t.Helper()

	sets := make(map[string][]string, 64)

	for _, rec := range schemaRecords(t) {
		name, ok := recordName(rec)
		if !ok {
			continue
		}

		if fields := recordFieldNames(rec); len(fields) > 0 {
			slices.Sort(fields)
			sets[name] = fields
		}
	}

	return sets
}

func TestFilesystemClassSymbolsMatchSchema(t *testing.T) {
	t.Parallel()

	want := map[string]string{ClassFile: ClassFile, ClassDirectory: ClassDirectory}

	for _, rec := range schemaRecords(t) {
		name, ok := recordName(rec)
		if !ok || want[name] == "" {
			continue
		}

		symbol, found := classFieldSymbol(rec)
		if !found {
			t.Errorf("schema record %q pins no class symbol", name)

			continue
		}

		if symbol != want[name] {
			t.Errorf("%s: schema pins class to %q, the model uses %q", name, symbol, want[name])
		}
	}
}

func TestPathDirname(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in   string
		want string
	}{
		{in: "", want: ""},
		{in: "/a/b/notes.md", want: "/a/b"},
		{in: "notes.md", want: "."},
		{in: "s3://bucket/a/b/x.txt", want: "s3://bucket/a/b"},
		{in: "s3://top/report.csv", want: "s3://top/"},
		{in: "s3://bare", want: "s3://bare/"},
		// A trailing slash is ignored, as filepath.Dir does for "/a/b/".
		{in: "gs://bucket/runs/r1/out/", want: "gs://bucket/runs/r1/out"},
		{in: "https://example.com/data/page.html", want: "https://example.com/data"},
		// The path is kept as written, not unescaped and re-encoded.
		{in: "s3://bucket/a%20b/x.txt", want: "s3://bucket/a%20b"},
		{in: "s3://bucket/a b/x.txt", want: "s3://bucket/a b"},
		// A colon in a local name is not a URI scheme.
		{in: "colon:test/job.yaml", want: "colon:test"},
	}

	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			t.Parallel()

			if got := PathDirname(tt.in); got != tt.want {
				t.Errorf("PathDirname(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestPathJoin(t *testing.T) {
	t.Parallel()

	tests := []struct {
		base string
		rel  string
		want string
	}{
		{base: "/a/b", rel: "x.idx", want: "/a/b/x.idx"},
		{base: "s3://refs/genome", rel: "ref.fa.fai", want: "s3://refs/genome/ref.fa.fai"},
		{base: "s3://top/", rel: "x.idx", want: "s3://top/x.idx"},
		{base: "s3://up/a", rel: "../b/x.idx", want: "s3://up/b/x.idx"},
	}

	for _, tt := range tests {
		t.Run(tt.base+"+"+tt.rel, func(t *testing.T) {
			t.Parallel()

			if got := PathJoin(tt.base, tt.rel); got != tt.want {
				t.Errorf("PathJoin(%q, %q) = %q, want %q", tt.base, tt.rel, got, tt.want)
			}
		})
	}
}

// A File whose path is a remote URI keeps "//" after the scheme in its
// dirname, as yardrail's worker sets s3:// paths on output Files.
func TestFileSetPath_remoteDirname(t *testing.T) {
	t.Parallel()

	var f File

	f.SetPath("s3://bucket/runs/r1/out/x.txt")

	if got, want := f.Dirname(), "s3://bucket/runs/r1/out"; got != want {
		t.Errorf("Dirname() = %q, want %q", got, want)
	}

	if got, want := f.Location(), "s3://bucket/runs/r1/out/x.txt"; got != want {
		t.Errorf("Location() = %q, want %q", got, want)
	}

	var g File

	g.SetPathAndLocation("s3://bucket/a/y.txt", "s3://bucket/a/y.txt")

	if got, want := g.Dirname(), "s3://bucket/a"; got != want {
		t.Errorf("SetPathAndLocation Dirname() = %q, want %q", got, want)
	}
}

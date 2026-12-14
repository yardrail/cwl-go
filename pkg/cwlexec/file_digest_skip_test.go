package cwlexec

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// Collecting outputs under [WithNoComputeChecksum]: what is read, and what the File values say.

const (
	// skipOutdir is the notional output directory the counting FS backs.
	skipOutdir = "/virtual/out"

	// skipDataName is the output file most cases glob for.
	skipDataName = "data.bin"

	// skipOutPort is the output port most cases declare.
	skipOutPort = "out"

	// skipMiB is one mebibyte, the size of a file that must not be read whole.
	skipMiB = 1 << 20

	// skipHeadLimit is the most a contents read may take: the 64 KiB limit and one byte to see past it.
	skipHeadLimit = joMaxContentsBytes + 1
)

// countingFS is a read-only [WriteFS] over a [fstest.MapFS] that records, per name, how many times
// a file was opened, how many times its metadata was asked for (a Stat of the FS or of an open file),
// and how many bytes were read from it. It has no ReadFile, so every read goes through Open and is
// counted. sizes overrides the size Stat reports for a name.
type countingFS struct {
	files fstest.MapFS
	sizes map[string]int64

	mu    sync.Mutex
	opens map[string]int
	stats map[string]int
	read  map[string]int64
}

// newCountingFS builds a countingFS holding files.
func newCountingFS(files map[string][]byte) *countingFS {
	mapped := make(fstest.MapFS, len(files))
	for name, data := range files {
		mapped[name] = &fstest.MapFile{Data: data}
	}

	return &countingFS{
		files: mapped,
		sizes: make(map[string]int64),
		opens: make(map[string]int),
		stats: make(map[string]int),
		read:  make(map[string]int64),
	}
}

func (c *countingFS) Open(name string) (fs.File, error) {
	file, err := c.files.Open(name)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	c.opens[name]++
	c.mu.Unlock()

	return &countingFile{File: file, owner: c, name: name}, nil
}

func (c *countingFS) Stat(name string) (fs.FileInfo, error) {
	info, err := c.files.Stat(name)
	if err != nil {
		return nil, err
	}

	return c.stated(name, info), nil
}

func (c *countingFS) ReadDir(name string) ([]fs.DirEntry, error) {
	return c.files.ReadDir(name)
}

func (c *countingFS) Glob(pattern string) ([]string, error) {
	return c.files.Glob(pattern)
}

func (*countingFS) Create(string) (io.WriteCloser, error) { return nil, errReadOnly }
func (*countingFS) MkdirAll(string, fs.FileMode) error    { return errReadOnly }
func (*countingFS) Symlink(_, _ string) error             { return errReadOnly }
func (*countingFS) Remove(string) error                   { return errReadOnly }
func (*countingFS) Rename(_, _ string) error              { return errReadOnly }

// stated counts a metadata call for name and applies a size override to info.
func (c *countingFS) stated(name string, info fs.FileInfo) fs.FileInfo {
	c.mu.Lock()
	c.stats[name]++
	c.mu.Unlock()

	size, overridden := c.sizes[name]
	if !overridden {
		return info
	}

	return sizedInfo{FileInfo: info, size: size}
}

// opened reports how many times name was opened.
func (c *countingFS) opened(name string) int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.opens[name]
}

// statted reports how many metadata calls were made for name.
func (c *countingFS) statted(name string) int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.stats[name]
}

// requireCheapMetadata fails the test if any of names was opened or had its metadata asked for more
// than once.
func (c *countingFS) requireCheapMetadata(t *testing.T, names ...string) {
	t.Helper()

	c.requireUnopened(t, names...)

	for _, name := range names {
		if stats := c.statted(name); stats > 1 {
			t.Errorf("%s statted %d times, want at most one", name, stats)
		}
	}
}

// dataRead reports how many bytes were read from skipDataName.
func (c *countingFS) dataRead() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.read[skipDataName]
}

// requireUnopened fails the test if any of names was opened.
func (c *countingFS) requireUnopened(t *testing.T, names ...string) {
	t.Helper()

	for _, name := range names {
		if opens := c.opened(name); opens != 0 {
			t.Errorf("%s opened %d times, want none", name, opens)
		}
	}
}

// countingFile counts the bytes read through it.
type countingFile struct {
	fs.File

	owner *countingFS
	name  string
}

func (f *countingFile) Read(p []byte) (int, error) {
	n, err := f.File.Read(p)

	f.owner.mu.Lock()
	f.owner.read[f.name] += int64(n)
	f.owner.mu.Unlock()

	return n, err
}

func (f *countingFile) Stat() (fs.FileInfo, error) {
	info, err := f.File.Stat()
	if err != nil {
		return nil, err
	}

	return f.owner.stated(f.name, info), nil
}

// sizedInfo is a FileInfo stating a size other than the file's.
type sizedInfo struct {
	fs.FileInfo

	size int64
}

func (s sizedInfo) Size() int64 { return s.size }

// openOnlyFS exposes only Open, so [fs.Stat] has to open a file to size it.
type openOnlyFS struct {
	inner *countingFS
}

func (o openOnlyFS) Open(name string) (fs.File, error)   { return o.inner.Open(name) }
func (openOnlyFS) Create(string) (io.WriteCloser, error) { return nil, errReadOnly }
func (openOnlyFS) MkdirAll(string, fs.FileMode) error    { return errReadOnly }
func (openOnlyFS) Symlink(_, _ string) error             { return errReadOnly }
func (openOnlyFS) Remove(string) error                   { return errReadOnly }
func (openOnlyFS) Rename(_, _ string) error              { return errReadOnly }

// skipCollect runs CollectOutputs over outfs with a JavaScript-capable evaluator.
func skipCollect(
	tool *cwlcore.CommandLineTool, outfs WriteFS, opts ...CollectOption,
) (map[string]any, error) {
	return CollectOutputs(tool, skipOutdir, outfs, 0, nil, cwlcore.NewEvaluator(cwlcore.WithJS(nil)),
		cwlcore.RuntimeContext{Outdir: skipOutdir}, opts...)
}

// skipFile requires outputs[name] to be a File and returns it.
func skipFile(t *testing.T, outputs map[string]any, name string) *cwlcore.File {
	t.Helper()

	file, ok := outputs[name].(*cwlcore.File)
	if !ok {
		t.Fatalf("output %q = %#v, want a *cwlcore.File", name, outputs[name])
	}

	return file
}

// requireSizedUnhashed fails the test unless file has the given size and no checksum.
func requireSizedUnhashed(t *testing.T, file *cwlcore.File, size int64) {
	t.Helper()

	if file.Checksum != "" {
		t.Errorf("%s checksum = %q, want none", file.Basename, file.Checksum)
	}

	if !file.Size.IsSet() || file.Size.Int() != size {
		t.Errorf("%s size = %v, want %d", file.Basename, file.Size, size)
	}
}

// fileTool declares one File output globbing skipDataName.
func fileTool(binding *cwlcore.CommandOutputBinding) *cwlcore.CommandLineTool {
	return outTestTool(outTestParam(outToolID+"/"+skipOutPort, outTypeFile, binding))
}

// contentsBinding globs skipDataName with loadContents.
func contentsBinding() *cwlcore.CommandOutputBinding {
	binding := outGlobBinding(skipDataName)
	binding.LoadContents = true

	return binding
}

func TestCollectOutputsHashesWholeFilesByDefault(t *testing.T) {
	t.Parallel()

	data := bytes.Repeat([]byte("x"), skipMiB)
	outfs := newCountingFS(map[string][]byte{skipDataName: data})

	outputs, err := skipCollect(fileTool(outGlobBinding(skipDataName)), outfs)
	if err != nil {
		t.Fatal(err)
	}

	file := skipFile(t, outputs, skipOutPort)
	assertDeepEqual(t, "checksum", file.Checksum, outChecksumOf(data))
	assertDeepEqual(t, "size", file.Size.Int(), int64(skipMiB))
	assertDeepEqual(t, "bytes read", outfs.dataRead(), int64(skipMiB))
}

func TestCollectOutputsWithoutChecksumsReadsNothing(t *testing.T) {
	t.Parallel()

	outfs := newCountingFS(map[string][]byte{skipDataName: bytes.Repeat([]byte("x"), skipMiB)})

	outputs, err := skipCollect(fileTool(outGlobBinding(skipDataName)), outfs, WithNoComputeChecksum())
	if err != nil {
		t.Fatal(err)
	}

	requireSizedUnhashed(t, skipFile(t, outputs, skipOutPort), skipMiB)
	outfs.requireCheapMetadata(t, skipDataName)
}

func TestCollectOutputsWithoutChecksumsLoadsSmallContents(t *testing.T) {
	t.Parallel()

	outfs := newCountingFS(map[string][]byte{skipDataName: []byte("ten bytes!")})

	outputs, err := skipCollect(fileTool(contentsBinding()), outfs, WithNoComputeChecksum())
	if err != nil {
		t.Fatal(err)
	}

	file := skipFile(t, outputs, skipOutPort)
	requireSizedUnhashed(t, file, int64(len("ten bytes!")))
	assertDeepEqual(t, "contents", file.Contents.Value(), "ten bytes!")

	if read := outfs.dataRead(); read > skipHeadLimit {
		t.Errorf("read %d bytes, want at most %d", read, skipHeadLimit)
	}
}

func TestCollectOutputsWithoutChecksumsBoundsContentsReads(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		data    []byte
		stated  int64 // size Stat reports; -1 for the true size
		wantErr error
	}{
		"one byte over the limit": {
			data: bytes.Repeat([]byte("x"), skipHeadLimit), stated: -1, wantErr: ErrContentsTooLarge,
		},
		"a mebibyte": {data: bytes.Repeat([]byte("x"), skipMiB), stated: -1, wantErr: ErrContentsTooLarge},
		"not UTF-8":  {data: []byte{0xff, 0xfe, 0xfd}, stated: -1, wantErr: ErrContentsNotText},
		"metadata understating the size": {
			data: bytes.Repeat([]byte("x"), skipMiB), stated: 0, wantErr: ErrContentsTooLarge,
		},
	}

	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			outfs := newCountingFS(map[string][]byte{skipDataName: testCase.data})
			if testCase.stated >= 0 {
				outfs.sizes[skipDataName] = testCase.stated
			}

			_, err := skipCollect(fileTool(contentsBinding()), outfs, WithNoComputeChecksum())
			if !errors.Is(err, testCase.wantErr) {
				t.Fatalf("err = %v, want %v", err, testCase.wantErr)
			}

			if read := outfs.dataRead(); read > skipHeadLimit {
				t.Errorf("read %d bytes, want at most %d", read, skipHeadLimit)
			}
		})
	}
}

func TestCollectOutputsWithoutChecksumsSizesSecondaryFiles(t *testing.T) {
	t.Parallel()

	outfs := newCountingFS(map[string][]byte{
		outPrimaryName: []byte(outContentHello),
		outBaiName:     []byte("index-data\n"),
	})
	tool := outTestTool(outSecondaryParam(cwlcore.SecondaryFileSchema{Pattern: outCaretBai}))

	outputs, err := skipCollect(tool, outfs, WithNoComputeChecksum())
	if err != nil {
		t.Fatal(err)
	}

	primary := skipFile(t, outputs, "primary")
	requireSizedUnhashed(t, primary, int64(len(outContentHello)))

	if len(primary.SecondaryFiles) != 1 {
		t.Fatalf("secondaryFiles = %#v, want one", primary.SecondaryFiles)
	}

	index, ok := primary.SecondaryFiles[0].(*cwlcore.File)
	if !ok {
		t.Fatalf("secondary = %#v, want a File", primary.SecondaryFiles[0])
	}

	requireSizedUnhashed(t, index, int64(len("index-data\n")))
	outfs.requireCheapMetadata(t, outPrimaryName, outBaiName)
}

func TestCollectOutputsWithoutChecksumsSizesADeepListing(t *testing.T) {
	t.Parallel()

	names := []string{
		outNameTree + "/" + outNameA, outNameTree + "/" + outNameSub + "/" + outNameB,
		outNameTree + "/" + outNameSub + "/" + outNameDeeper + "/" + outNameC,
	}
	files := make(map[string][]byte, len(names))

	for _, name := range names {
		files[name] = []byte(name)
	}

	outfs := newCountingFS(files)
	tool := outTestTool(
		outTestParam("#tool/d", outTypeDirectory, outListingBinding(outNameTree, cwlcore.LoadListingDeep)),
	)

	outputs, err := skipCollect(tool, outfs, WithNoComputeChecksum())
	if err != nil {
		t.Fatal(err)
	}

	dir, ok := outputs["d"].(*cwlcore.Directory)
	if !ok {
		t.Fatalf("d = %#v, want a Directory", outputs["d"])
	}

	listed := skipListedFiles(dir)
	if len(listed) != len(names) {
		t.Fatalf("listed %d files, want %d", len(listed), len(names))
	}

	for _, file := range listed {
		requireSizedUnhashed(t, file, int64(len(strings.TrimPrefix(file.Path(), skipOutdir+"/"))))
	}

	outfs.requireCheapMetadata(t, names...)

	for _, name := range names {
		if stats := outfs.statted(name); stats != 0 {
			t.Errorf("%s statted %d times, want none: the listing has its size", name, stats)
		}
	}
}

// skipListedFiles flattens the Files of a deep listing.
func skipListedFiles(dir *cwlcore.Directory) []*cwlcore.File {
	var files []*cwlcore.File

	for _, entry := range dir.Listing {
		switch typed := entry.(type) {
		case *cwlcore.File:
			files = append(files, typed)
		case *cwlcore.Directory:
			files = append(files, skipListedFiles(typed)...)
		default:
		}
	}

	return files
}

func TestCollectOutputsWithoutChecksumsKeepsSizeThroughOutputEval(t *testing.T) {
	t.Parallel()

	outfs := newCountingFS(map[string][]byte{skipDataName: bytes.Repeat([]byte("x"), skipMiB)})
	binding := outGlobBinding(skipDataName)
	binding.OutputEval = "$(self[0])"

	outputs, err := skipCollect(fileTool(binding), outfs, WithNoComputeChecksum())
	if err != nil {
		t.Fatal(err)
	}

	requireSizedUnhashed(t, skipFile(t, outputs, skipOutPort), skipMiB)
	outfs.requireCheapMetadata(t, skipDataName)
}

func TestCollectOutputsWithoutChecksumsLeavesSelfChecksumUndefined(t *testing.T) {
	t.Parallel()

	outfs := newCountingFS(map[string][]byte{skipDataName: []byte(outContentHello)})
	binding := outGlobBinding(skipDataName)
	binding.OutputEval = "${ return self[0].checksum === undefined ? 'undefined' : self[0].checksum; }"
	tool := outTestTool(outTestParam(outToolID+"/"+skipOutPort, outTypeString, binding))

	outputs, err := skipCollect(tool, outfs, WithNoComputeChecksum())
	if err != nil {
		t.Fatal(err)
	}

	assertDeepEqual(t, "self[0].checksum", outputs[skipOutPort], any("undefined"))
}

func TestCollectOutputsWithoutChecksumsStillMeasuresALiteral(t *testing.T) {
	t.Parallel()

	binding := &cwlcore.CommandOutputBinding{
		OutputEval: "${ return {class: 'File', basename: 'lit.txt', contents: 'hello\\n'}; }",
	}

	outputs, err := skipCollect(fileTool(binding), newCountingFS(nil), WithNoComputeChecksum())
	if err != nil {
		t.Fatal(err)
	}

	file := skipFile(t, outputs, skipOutPort)
	assertDeepEqual(t, "checksum", file.Checksum, outSumHello)
	assertDeepEqual(t, "size", file.Size.Int(), int64(len(outContentHello)))
}

func TestCollectOutputsWithoutChecksumsSizesFromOpenWithoutStatFS(t *testing.T) {
	t.Parallel()

	counted := newCountingFS(map[string][]byte{skipDataName: bytes.Repeat([]byte("x"), skipMiB)})

	file, err := outCollectFile(skipOutdir+"/"+skipDataName, outGlobBinding(skipDataName),
		openOnlyFS{inner: counted}, skipOutdir, outSkipChecksums, nil)
	if err != nil {
		t.Fatal(err)
	}

	requireSizedUnhashed(t, file, skipMiB)
	assertDeepEqual(t, "bytes read", counted.dataRead(), int64(0))
}

func TestLoadOutputJSONWithoutChecksumsSizesFromMetadata(t *testing.T) {
	t.Parallel()

	outfs := newCountingFS(map[string][]byte{
		OutputJSONFile: []byte(`{"out": {"class": "File", "path": "` + skipOutdir + "/" + skipDataName + `"}}`),
		skipDataName:   bytes.Repeat([]byte("x"), skipMiB),
	})

	outputs, err := LoadOutputJSON(fileTool(nil), skipOutdir, outfs, nil, WithNoComputeChecksum())
	if err != nil {
		t.Fatal(err)
	}

	requireSizedUnhashed(t, skipFile(t, outputs, skipOutPort), skipMiB)
	outfs.requireCheapMetadata(t, skipDataName)
}

// skipResolver resolves every path to one name in one FS.
type skipResolver struct {
	fsys fs.FS
	name string
}

func (r skipResolver) ResolveOutputFS(string) (fs.FS, string, error) { return r.fsys, r.name, nil }
func (r skipResolver) ResolveOutputDirFS(string) (fs.FS, error)      { return r.fsys, nil }

func TestLoadFileContentsReadsOnlyTheHead(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		data    []byte
		wantErr error
	}{
		"ten bytes":      {data: []byte("ten bytes!"), wantErr: nil},
		"exactly 64 KiB": {data: bytes.Repeat([]byte("x"), joMaxContentsBytes), wantErr: nil},
		"one byte over":  {data: bytes.Repeat([]byte("x"), skipHeadLimit), wantErr: ErrContentsTooLarge},
		"a mebibyte":     {data: bytes.Repeat([]byte("x"), skipMiB), wantErr: ErrContentsTooLarge},
	}

	for name, testCase := range cases {
		t.Run(name+" via a resolver", func(t *testing.T) {
			t.Parallel()

			outfs := newCountingFS(map[string][]byte{skipDataName: testCase.data})
			input := cwlcore.NewFileAtPath(skipOutdir + "/" + skipDataName)

			loaded, err := loadFileContents(input, skipResolver{fsys: outfs, name: skipDataName})
			skipRequireContents(t, loaded, err, testCase.data, testCase.wantErr)

			if read := outfs.dataRead(); read > skipHeadLimit {
				t.Errorf("read %d bytes, want at most %d", read, skipHeadLimit)
			}
		})

		t.Run(name+" on the host", func(t *testing.T) {
			t.Parallel()

			local := filepath.Join(t.TempDir(), skipDataName)

			err := os.WriteFile(local, testCase.data, 0o600)
			if err != nil {
				t.Fatal(err)
			}

			loaded, err := loadFileContents(cwlcore.NewFileAtPath(local), LocalResolver())
			skipRequireContents(t, loaded, err, testCase.data, testCase.wantErr)
		})
	}
}

// skipRequireContents checks a loadFileContents result against the data it read or the error it should fail with.
func skipRequireContents(t *testing.T, loaded any, err error, data []byte, wantErr error) {
	t.Helper()

	if wantErr != nil {
		if !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}

		return
	}

	if err != nil {
		t.Fatal(err)
	}

	file, ok := loaded.(*cwlcore.File)
	if !ok {
		t.Fatalf("loaded = %#v, want a File", loaded)
	}

	assertDeepEqual(t, "contents", file.Contents.Value(), string(data))
}

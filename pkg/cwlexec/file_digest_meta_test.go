package cwlexec

import (
	"testing"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// How far File measuring trusts a file's metadata: loadContents sizes by the bytes it read, and only a
// regular file is sized from a Stat.

func TestLoadFileContentsSizesByBytesReadWhenMetadataOverstates(t *testing.T) {
	t.Parallel()

	data := []byte("four")
	outfs := newCountingFS(map[string][]byte{skipDataName: data})
	outfs.sizes[skipDataName] = skipMiB

	loaded, err := loadFileContents(
		cwlcore.NewFileAtPath(skipOutdir+"/"+skipDataName), skipResolver{fsys: outfs, name: skipDataName},
	)
	skipRequireContents(t, loaded, err, data, nil)
}

func TestCollectOutputsSizesContentsByBytesReadWhenMetadataOverstates(t *testing.T) {
	t.Parallel()

	for _, opts := range [][]CollectOption{nil, {WithNoComputeChecksum()}} {
		data := []byte("four")
		outfs := newCountingFS(map[string][]byte{skipDataName: data})
		outfs.sizes[skipDataName] = skipMiB

		outputs, err := skipCollect(fileTool(contentsBinding()), outfs, opts...)
		if err != nil {
			t.Fatalf("options %v: %v", opts, err)
		}

		file := skipFile(t, outputs, skipOutPort)
		assertDeepEqual(t, "contents", file.Contents.Value(), string(data))
		assertDeepEqual(t, "size", file.Size.Int(), int64(len(data)))
	}
}

// TestLoadOutputJSONMeasuresAFileNamingADirectoryAsWithChecksums covers a cwl.output.json File whose
// path is a directory: without checksums it is not sized from the directory's metadata, so it comes
// out as it does with them.
func TestLoadOutputJSONMeasuresAFileNamingADirectoryAsWithChecksums(t *testing.T) {
	t.Parallel()

	sizes := make([]cwlcore.OptInt, 0, 2)

	for _, opts := range [][]OutputJSONOption{nil, {WithNoComputeChecksum()}} {
		outfs := newCountingFS(map[string][]byte{
			OutputJSONFile:    []byte(`{"out": {"class": "File", "path": "` + skipOutdir + `/sub"}}`),
			"sub/" + outNameA: []byte(outContentHello),
		})

		outputs, err := LoadOutputJSON(fileTool(nil), skipOutdir, outfs, nil, opts...)
		if err != nil {
			t.Fatalf("options %v: %v", opts, err)
		}

		file := skipFile(t, outputs, skipOutPort)
		if file.Checksum != "" {
			t.Errorf("options %v: checksum = %q, want none", opts, file.Checksum)
		}

		sizes = append(sizes, file.Size)
	}

	assertDeepEqual(t, "size without checksums", sizes[1], sizes[0])
}

package cwlexec

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

// File size, checksum (sha1, per CWL spec) and leading-bytes capture.

// outChecksumPrefix is the CWL checksum algorithm tag.
const outChecksumPrefix = "sha1$"

// outFileStats holds size, checksum and leading bytes from a single pass over a file.
type outFileStats struct {
	checksum string // "sha1$<hex>"
	head     []byte // first joMaxContentsBytes bytes
	size     int64
}

// outDigest reads the file and returns its size, checksum and leading bytes.
func outDigest(local string) (outFileStats, error) {
	file, err := os.Open(filepath.Clean(local))
	if err != nil {
		return outFileStats{}, err
	}

	stats, hashErr := outHashAll(file)

	readErr := errors.Join(hashErr, file.Close())
	if readErr != nil {
		return outFileStats{}, readErr
	}

	return stats, nil
}

// outDigestFS reads the file from an [fs.FS] and returns its size, checksum and leading bytes.
func outDigestFS(fsys fs.FS, name string) (outFileStats, error) {
	file, err := fsys.Open(name)
	if err != nil {
		return outFileStats{}, err
	}

	stats, hashErr := outHashAll(file)

	readErr := errors.Join(hashErr, file.Close())
	if readErr != nil {
		return outFileStats{}, readErr
	}

	return stats, nil
}

// outHashAll streams r through the SHA-1 digest, capturing leading bytes.
func outHashAll(r io.Reader) (outFileStats, error) {
	digest := sha1.New()
	head := &outHeadWriter{buf: nil, limit: joMaxContentsBytes}

	size, err := io.Copy(io.MultiWriter(digest, head), r)
	if err != nil {
		return outFileStats{}, err
	}

	return outFileStats{
		checksum: outChecksumPrefix + hex.EncodeToString(digest.Sum(nil)),
		head:     head.buf,
		size:     size,
	}, nil
}

// outChecksums says whether building a File value from a stored file hashes it for File.checksum.
type outChecksums uint8

const (
	// outComputeChecksums reads the whole file to set File.checksum. The zero value.
	outComputeChecksums outChecksums = iota

	// outSkipChecksums leaves File.checksum unset and takes File.size from the file's metadata.
	outSkipChecksums
)

// outNeed is what a caller needs from a stored file beyond its size.
type outNeed struct {
	checksum bool // the whole file, hashed
	contents bool // the leading bytes, for File.contents
}

// outMeasureFS returns what need asks of the file at name, reading no more of it than that takes:
// all of it for a checksum, the leading bytes for contents, and only its metadata for neither. known is
// metadata the caller already has for name, from a Stat or a directory listing; nil makes this Stat it.
// Only a regular file is sized from metadata: anything else is read, as it would be for a checksum, so
// a File naming a directory fails or measures exactly as it does when checksums are computed.
func outMeasureFS(fsys fs.FS, name string, need outNeed, known fs.FileInfo) (outFileStats, error) {
	switch {
	case need.checksum:
		return outDigestFS(fsys, name)
	case need.contents:
		return outHeadFS(fsys, name)
	default:
	}

	info := known
	if info == nil {
		stated, err := fs.Stat(fsys, name)
		if err != nil {
			return outFileStats{}, err
		}

		info = stated
	}

	if !info.Mode().IsRegular() {
		stats, err := outDigestFS(fsys, name)
		if err != nil {
			return outFileStats{}, err
		}

		return outFileStats{checksum: "", head: nil, size: stats.size}, nil
	}

	return outFileStats{checksum: "", head: nil, size: info.Size()}, nil
}

// outHead reads the leading bytes of a host file; see [outReadHead].
func outHead(local string) (outFileStats, error) {
	file, err := os.Open(filepath.Clean(local))
	if err != nil {
		return outFileStats{}, err
	}

	stats, readErr := outReadHead(file)

	err = errors.Join(readErr, file.Close())
	if err != nil {
		return outFileStats{}, err
	}

	return stats, nil
}

// outHeadFS reads the leading bytes of a file in an [fs.FS]; see [outReadHead].
func outHeadFS(fsys fs.FS, name string) (outFileStats, error) {
	file, err := fsys.Open(name)
	if err != nil {
		return outFileStats{}, err
	}

	stats, readErr := outReadHead(file)

	err = errors.Join(readErr, file.Close())
	if err != nil {
		return outFileStats{}, err
	}

	return stats, nil
}

// outReadHead reads at most one byte past joMaxContentsBytes: enough to fill File.contents, or to
// know the file is too large to. A read that ends within the limit reached the end of the file, so its
// length is the size whatever the metadata says. A read that hits the cap sizes the file at the larger
// of its stated size and the bytes read, so the over-limit error reports the true size where the
// metadata knows it and is still raised where the metadata understates it.
func outReadHead(file fs.File) (outFileStats, error) {
	read, err := io.ReadAll(io.LimitReader(file, joMaxContentsBytes+1))
	if err != nil {
		return outFileStats{}, err
	}

	size := int64(len(read))
	if len(read) > joMaxContentsBytes {
		info, statErr := file.Stat()
		if statErr != nil {
			return outFileStats{}, statErr
		}

		size = max(info.Size(), size)
	}

	return outFileStats{
		checksum: "",
		head:     read[:min(len(read), joMaxContentsBytes)],
		size:     size,
	}, nil
}

// outChecksumOf returns the CWL checksum of an in-memory byte slice.
func outChecksumOf(content []byte) string {
	sum := sha1.Sum(content)

	return outChecksumPrefix + hex.EncodeToString(sum[:])
}

// outMeasureLiteral sets size and checksum on a file literal from its contents.
func outMeasureLiteral(file *cwlcore.File) {
	if !file.Contents.IsSet() {
		return
	}

	content := []byte(file.Contents.Value())
	file.Size = cwlcore.NewOptInt(int64(len(content)))
	file.Checksum = outChecksumOf(content)
}

// outHeadWriter keeps the first limit bytes written to it and drops the rest.
type outHeadWriter struct {
	buf   []byte
	limit int
}

// Write keeps up to limit bytes and reports all of p as written.
func (w *outHeadWriter) Write(p []byte) (int, error) {
	if room := w.limit - len(w.buf); room > 0 {
		w.buf = append(w.buf, p[:min(room, len(p))]...)
	}

	return len(p), nil
}

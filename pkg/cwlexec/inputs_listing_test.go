package cwlexec

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/yardrail/cwl-go/pkg/cwlcore"
)

const (
	listingBucket = "s3://bucket"
	listingDir    = listingBucket + "/out/data"
)

// bucketResolver serves an object store the way an s3 resolver does: a File
// path resolves to an FS rooted at its parent plus its base name, and a
// Directory path to an FS rooted at the directory itself.
type bucketResolver struct {
	objects fstest.MapFS
}

func (r bucketResolver) ResolveOutputFS(p string) (fs.FS, string, error) {
	return r.under(path.Dir(r.key(p))), path.Base(r.key(p)), nil
}

func (r bucketResolver) ResolveOutputDirFS(p string) (fs.FS, error) {
	return r.under(r.key(p)), nil
}

func (r bucketResolver) key(p string) string {
	return strings.TrimPrefix(strings.TrimPrefix(p, listingBucket), "/")
}

// under returns the objects below prefix, re-rooted there, as a WriteFS:
// an object-store FS is one, so the listing code uses it, not the disk.
func (r bucketResolver) under(prefix string) mapWriteFS {
	sub := make(fstest.MapFS)

	for name, file := range r.objects {
		if rel, ok := strings.CutPrefix(name, prefix+"/"); ok {
			sub[rel] = file
		}
	}

	return mapWriteFS{MapFS: sub}
}

// listingObjects is out/ holding a sibling file and the data/ directory under
// test, which holds out.bin and a subdirectory.
func listingObjects() fstest.MapFS {
	return fstest.MapFS{
		"out/small.txt":         {Data: []byte("sibling")},
		"out/data/out.bin":      {Data: []byte("payload")},
		"out/data/sub/deep.txt": {Data: []byte("deep")},
	}
}

func listedNames(t *testing.T, listing []cwlcore.FileOrDirectory) map[string]string {
	t.Helper()

	got := make(map[string]string, len(listing))

	for _, entry := range listing {
		switch typed := entry.(type) {
		case *cwlcore.File:
			got[typed.Basename] = typed.Location()
		case *cwlcore.Directory:
			got[typed.Basename] = typed.Location()
		default:
			t.Fatalf("listing entry %T", entry)
		}
	}

	return got
}

func loadRemoteListing(t *testing.T, mode cwlcore.LoadListingEnum) *cwlcore.Directory {
	t.Helper()

	dir := &cwlcore.Directory{}
	dir.SetPath(listingDir)

	loaded, err := loadDirectoryListing(dir, mode, bucketResolver{objects: listingObjects()}, outComputeChecksums)
	if err != nil {
		t.Fatalf("loadDirectoryListing: %v", err)
	}

	out, ok := loaded.(*cwlcore.Directory)
	if !ok {
		t.Fatalf("loaded %T, want *cwlcore.Directory", loaded)
	}

	return out
}

// A Directory input that resolves through an OutputResolver lists its own
// entries, not its parent's, and each entry's location sits under it.
func TestLoadDirectoryListingRemoteShallow(t *testing.T) {
	t.Parallel()

	got := listedNames(t, loadRemoteListing(t, cwlcore.LoadListingShallow).Listing)

	want := map[string]string{
		"out.bin":  listingDir + "/out.bin",
		outNameSub: listingDir + "/" + outNameSub,
	}

	if len(got) != len(want) {
		t.Fatalf("listing = %v, want %v", got, want)
	}

	for name, loc := range want {
		if got[name] != loc {
			t.Errorf("entry %q location = %q, want %q (listing %v)", name, got[name], loc, got)
		}
	}
}

func TestLoadDirectoryListingRemoteDeep(t *testing.T) {
	t.Parallel()

	dir := loadRemoteListing(t, cwlcore.LoadListingDeep)

	idx := slices.IndexFunc(dir.Listing, func(entry cwlcore.FileOrDirectory) bool {
		sub, ok := entry.(*cwlcore.Directory)

		return ok && sub.Basename == outNameSub
	})
	if idx < 0 {
		t.Fatalf("no inner directory in %v", listedNames(t, dir.Listing))
	}

	inner, ok := dir.Listing[idx].(*cwlcore.Directory)
	if !ok {
		t.Fatalf("entry %d is %T", idx, dir.Listing[idx])
	}

	got := listedNames(t, inner.Listing)
	if want := listingDir + "/sub/deep.txt"; len(got) != 1 || got["deep.txt"] != want {
		t.Errorf("inner listing = %v, want deep.txt at %s", got, want)
	}
}

// writeTree creates each slash-separated name under root with its body.
func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()

	for name, body := range files {
		local := filepath.Join(root, filepath.FromSlash(name))

		err := os.MkdirAll(filepath.Dir(local), 0o755)
		if err != nil {
			t.Fatal(err)
		}

		err = os.WriteFile(local, []byte(body), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}
}

// requireOnlyFile fails unless loaded is a Directory listing exactly one
// File, at want.
func requireOnlyFile(t *testing.T, loaded any, want string) {
	t.Helper()

	out, ok := loaded.(*cwlcore.Directory)
	if !ok || len(out.Listing) != 1 {
		t.Fatalf("loaded = %#v, want a Directory listing exactly %s", loaded, want)
	}

	file, ok := out.Listing[0].(*cwlcore.File)
	if !ok || file.Path() != want {
		t.Errorf("entry = %#v, want File at %s", out.Listing[0], want)
	}
}

// A local Directory lists the same with no resolver and with the local
// resolver: its own entries, at paths under it.
func TestLoadDirectoryListingLocal(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	data := filepath.Join(root, "data")
	writeTree(t, root, map[string]string{"small.txt": "sibling", "data/out.bin": "payload"})

	for name, resolver := range map[string]OutputResolver{"no resolver": nil, "local resolver": localOutputResolver{}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := &cwlcore.Directory{}
			dir.SetPath(data)

			loaded, err := loadDirectoryListing(dir, cwlcore.LoadListingShallow, resolver, outComputeChecksums)
			if err != nil {
				t.Fatalf("loadDirectoryListing: %v", err)
			}

			requireOnlyFile(t, loaded, filepath.Join(data, "out.bin"))
		})
	}
}

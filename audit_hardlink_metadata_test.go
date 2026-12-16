package hfsplus

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
	"time"
)

// Record patches shared by the issue #94 tests (offsets within the catalog file
// record, see parseCatalogRecord).
var (
	patchFileHardLink = func(r []byte) {
		binary.BigEndian.PutUint32(r[48:], hardLinkFileType)
		binary.BigEndian.PutUint32(r[52:], hfsPlusCreator)
	}
	patchDirHardLink = func(r []byte) {
		binary.BigEndian.PutUint16(r[2:], binary.BigEndian.Uint16(r[2:])|hasLinkChain)
		binary.BigEndian.PutUint32(r[48:], dirLinkFileType)
		binary.BigEndian.PutUint32(r[52:], dirLinkCreator)
	}
	patchCompressed = func(r []byte) { r[41] |= ufCompressed }
	patchAlias      = func(r []byte) {
		binary.BigEndian.PutUint32(r[48:], dirLinkFileType)
		binary.BigEndian.PutUint32(r[52:], dirLinkCreator)
	}
)

// Issue #94 (1): on a hard-link record the BSD, date and Finder fields belong to
// the link, so the metadata setters and getters refuse it and leave the image untouched;
// a compressed file's record is the file's own metadata and stays editable, and
// so does a Finder alias that merely shares the directory link's type/creator.
func TestMetadataSettersRefuseAHardLinkRecord(t *testing.T) {
	when := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	ops := []struct {
		op string
		do func(v *Volume) error
	}{
		{"Chmod", func(v *Volume) error { return v.Chmod("/zz.txt", 0o600) }},
		{"Chown", func(v *Volume) error { return v.Chown("/zz.txt", 501, 20) }},
		{"Chtimes", func(v *Volume) error { return v.Chtimes("/zz.txt", when, when) }},
		{"SetFinderInfo", func(v *Volume) error {
			var info [finderInfoLen]byte
			copy(info[:], "TEXTttxt")
			return v.SetFinderInfo("/zz.txt", info)
		}},
		// The getters of the same fields refuse it too, rather than return the
		// link's dates or its "hlnkhfs+" marker as the file's.
		{"Times", func(v *Volume) error { _, err := v.Times("/zz.txt"); return err }},
		{"FinderInfo", func(v *Volume) error { _, err := v.FinderInfo("/zz.txt"); return err }},
	}
	cases := []struct {
		name  string
		patch func([]byte)
		want  error
	}{
		{"file hard link", patchFileHardLink, ErrUnsupported},
		{"directory hard link", patchDirHardLink, ErrUnsupported},
		{"compressed", patchCompressed, nil},
		{"folder alias", patchAlias, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for _, o := range ops {
				v := patchedFileImage(t, c.patch)
				before := bytes.Clone(v.Bytes())
				err := o.do(v)
				if c.want == nil {
					if err != nil {
						t.Errorf("%s: %v, want success", o.op, err)
					}
					continue
				}
				if !errors.Is(err, c.want) {
					t.Errorf("%s: %v, want %v", o.op, err, c.want)
				}
				if !bytes.Equal(before, v.Bytes()) {
					t.Errorf("%s: the refused call changed the image", o.op)
				}
			}
		})
	}
}

// Issue #94 (2): Stat does not report the empty data fork's size 0 as the size
// of a compressed file or a hard link; it refuses them like ReadFile does.
func TestStatRefusesASizeItCannotKnow(t *testing.T) {
	cases := []struct {
		name  string
		patch func([]byte)
		want  error
	}{
		{"compressed", patchCompressed, ErrUnsupported},
		{"file hard link", patchFileHardLink, ErrUnsupported},
		{"directory hard link", patchDirHardLink, ErrUnsupported},
		{"folder alias", patchAlias, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := patchedFileImage(t, c.patch)
			st, err := v.Stat("/zz.txt")
			if c.want != nil {
				if !errors.Is(err, c.want) {
					t.Fatalf("Stat: %v, want %v", err, c.want)
				}
				return
			}
			if err != nil {
				t.Fatalf("Stat: %v", err)
			}
			if st.Size() != 5 {
				t.Errorf("Stat size %d, want 5", st.Size())
			}
		})
	}
}

// Issue #94 (2): ListDir reports a directory hard link as a directory, and only
// that record kind: a Finder alias and a file hard link stay regular entries.
func TestListDirTypesADirectoryHardLinkAsADirectory(t *testing.T) {
	cases := []struct {
		name  string
		patch func([]byte)
		want  uint8
	}{
		{"directory hard link", patchDirHardLink, ftDir},
		{"file hard link", patchFileHardLink, ftRegular},
		{"folder alias", patchAlias, ftRegular},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := patchedFileImage(t, c.patch)
			ents, err := v.ListDir("/")
			if err != nil {
				t.Fatal(err)
			}
			seen := false
			for _, e := range ents {
				if e.Name() != "zz.txt" {
					continue
				}
				seen = true
				if e.FileType() != c.want {
					t.Errorf("file type %d, want %d", e.FileType(), c.want)
				}
			}
			if !seen {
				t.Error("zz.txt is not listed")
			}
		})
	}
}

// Issue #94 (2): a path through a directory hard link names a directory this
// package cannot resolve; it is ErrUnsupported, not ErrNotDirectory. Through a
// file (an alias, a file hard link) it stays ErrNotDirectory.
func TestLookupThroughADirectoryHardLinkIsUnsupported(t *testing.T) {
	cases := []struct {
		name  string
		patch func([]byte)
		want  error
	}{
		{"directory hard link", patchDirHardLink, ErrUnsupported},
		{"file hard link", patchFileHardLink, ErrNotDirectory},
		{"folder alias", patchAlias, ErrNotDirectory},
	}
	// The read calls resolve through lookupPath, the write and metadata calls
	// through resolveParent: both must give the same answer.
	const p = "/zz.txt/inner"
	var when time.Time
	calls := []struct {
		name string
		call func(v *Volume) error
	}{
		{"Stat", func(v *Volume) error { _, err := v.Stat(p); return err }},
		{"WriteFile", func(v *Volume) error { return v.WriteFile(p, []byte("x"), 0o644) }},
		{"MkDir", func(v *Volume) error { return v.MkDir(p, 0o755) }},
		{"DeleteFile", func(v *Volume) error { return v.DeleteFile(p) }},
		{"DeleteDir", func(v *Volume) error { return v.DeleteDir(p) }},
		{"Rename", func(v *Volume) error { return v.Rename(p, "/moved") }},
		{"Symlink", func(v *Volume) error { return v.Symlink("t", p) }},
		{"Truncate", func(v *Volume) error { return v.Truncate(p, 0) }},
		{"Chmod", func(v *Volume) error { return v.Chmod(p, 0o600) }},
		{"Chown", func(v *Volume) error { return v.Chown(p, 1, 1) }},
		{"Chtimes", func(v *Volume) error { return v.Chtimes(p, when, when) }},
		{"FinderInfo", func(v *Volume) error { _, err := v.FinderInfo(p); return err }},
		{"SetFinderInfo", func(v *Volume) error { return v.SetFinderInfo(p, [finderInfoLen]byte{}) }},
	}
	for _, c := range cases {
		for _, k := range calls {
			t.Run(c.name+"/"+k.name, func(t *testing.T) {
				v := patchedFileImage(t, c.patch)
				err := k.call(v)
				if !errors.Is(err, c.want) {
					t.Fatalf("%s through it: %v, want %v", k.name, err, c.want)
				}
				if c.want == ErrUnsupported && errors.Is(err, ErrNotDirectory) {
					t.Errorf("%v also claims ErrNotDirectory", err)
				}
			})
		}
	}
}

// ListDir on the directory hard link itself (not through it) is
// ErrUnsupported, not ErrNotDirectory; on a file hard link or an alias it stays
// ErrNotDirectory.
func TestListDirOnADirectoryHardLinkIsUnsupported(t *testing.T) {
	cases := []struct {
		name  string
		patch func([]byte)
		want  error
	}{
		{"directory hard link", patchDirHardLink, ErrUnsupported},
		{"file hard link", patchFileHardLink, ErrNotDirectory},
		{"folder alias", patchAlias, ErrNotDirectory},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := patchedFileImage(t, c.patch)
			_, err := v.ListDir("/zz.txt")
			if !errors.Is(err, c.want) {
				t.Fatalf("ListDir: %v, want %v", err, c.want)
			}
			if c.want == ErrUnsupported && errors.Is(err, ErrNotDirectory) {
				t.Errorf("%v also claims ErrNotDirectory", err)
			}
		})
	}
}

// Issue #94 (3): ReadLink refuses a compressed symlink instead of returning its
// empty data fork as the target.
func TestReadLinkRefusesACompressedSymlink(t *testing.T) {
	v := openMem(t, 4<<20, FormatConfig{Label: "LINK"})
	if err := v.Symlink("target/path", "/ln"); err != nil {
		t.Fatal(err)
	}
	img := bytes.Clone(v.Bytes())
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	rec := fileRecordOffset(t, img, "ln")
	plain, err := OpenWritableAt(&memStore{buf: bytes.Clone(img)}, int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := plain.ReadLink("/ln"); err != nil || got != "target/path" {
		t.Fatalf("ReadLink of the plain symlink: %q, %v", got, err)
	}
	img[rec+41] |= ufCompressed
	rw, err := OpenWritableAt(&memStore{buf: img}, int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := rw.ReadLink("/ln"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("ReadLink of a compressed symlink: %q, %v, want %v", got, err, ErrUnsupported)
	}
}

// Every read Chtimes makes to find its record can fail, and Chtimes then
// returns that read error: an I/O fault in the lookup is not "no such file".
// Zero times stop Chtimes right after the lookup, so the reads counted are
// those of resolveParent and lookupChild; the cache is off so each reaches the
// store.
func TestChtimesReturnsEveryLookupReadError(t *testing.T) {
	v := openMem(t, 4<<20, FormatConfig{Label: "CTRD"})
	if err := v.MkDir("/sub", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := v.WriteFile("/sub/a.txt", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	img := bytes.Clone(v.Bytes())
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	open := func(failAfter int64) (*Volume, *faultRW) {
		rw := &faultRW{img: bytes.Clone(img)}
		v, err := OpenWritableAt(rw, int64(len(img)))
		if err != nil {
			t.Fatal(err)
		}
		v.cacheOn = false
		if failAfter > 0 {
			rw.failRead = rw.reads.Load() + failAfter
		}
		return v, rw
	}
	var zero time.Time
	v, rw := open(0)
	base := rw.reads.Load()
	if err := v.Chtimes("/sub/a.txt", zero, zero); err != nil {
		t.Fatalf("the unfaulted Chtimes: %v", err)
	}
	total := rw.reads.Load() - base
	if total < 2 {
		t.Fatalf("Chtimes made %d reads; the parent and the child lookups must each read", total)
	}
	for n := int64(1); n <= total; n++ {
		v, _ := open(n)
		err := v.Chtimes("/sub/a.txt", zero, zero)
		if !errors.Is(err, errInjectedIO) || errors.Is(err, ErrNotFound) {
			t.Errorf("read %d of %d fails: Chtimes = %v; want the injected error alone", n, total, err)
		}
	}
}

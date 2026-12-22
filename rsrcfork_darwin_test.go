//go:build darwin

package hfsplus

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// Apple's fsck_hfs finds no orphaned blocks and a right free count after an
// overwrite and a Truncate of a file that has a resource fork (review of PR #112,
// finding 1: it reported 3770 free blocks where 3765 were free).
func TestDarwinResourceForkSurvivesOverwriteFsckClean(t *testing.T) {
	requireTools(t)
	p := filepath.Join(t.TempDir(), "rsrc.img")
	v := formatFileVolume(t, p, 16<<20, FormatConfig{Label: "GORSRC"})
	if err := v.WriteFile("/f", []byte("first"), 0o644); err != nil {
		t.Fatal(err)
	}
	want := rsrcPlant(t, v, "/f", 5)
	if err := v.WriteFile("/f", make([]byte, 20000), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := v.Truncate("/f", 3); err != nil {
		t.Fatal(err)
	}
	if _, got := rsrcRead(t, v, "/f"); string(got) != string(want) {
		t.Fatal("the resource fork's bytes changed")
	}
	if err := v.WriteFile("/g", []byte("second"), 0o644); err != nil {
		t.Fatal(err)
	}
	rsrcPlant(t, v, "/g", 2)
	if err := v.DeleteFile("/g"); err != nil {
		t.Fatal(err)
	}
	v.Close()
	fsckImage(t, p)
}

// The same, with FRAGMENTED resource forks: more than eight runs, so the extents
// live in the extents-overflow tree under forkType 0xFF, and fsck_hfs checks those
// records against the allocation bitmap and the volume's free count (review of
// PR #113, finding 5). The volume is fragmented in memory and flushed once.
func TestDarwinFragmentedResourceForkFsckClean(t *testing.T) {
	requireTools(t)
	img, err := Mkfs(8<<20, FormatConfig{Label: "RFRAG"})
	if err != nil {
		t.Fatal(err)
	}
	v, err := OpenWritable(img, nil)
	if err != nil {
		t.Fatal(err)
	}
	if holes := fragmentFreeSpace(t, v, int(v.vh.TotalBlocks)+10); holes < 128 {
		t.Fatalf("fragmentation produced only %d holes", holes)
	}
	const blocks = numInlineExtents + 12
	overflow := func(path string) {
		t.Helper()
		parent, name, err := v.resolveParent(path)
		if err != nil {
			t.Fatal(err)
		}
		rec, _, err := v.lookupChild(parent, name)
		if err != nil || rec.file == nil {
			t.Fatalf("lookupChild(%s): %v", path, err)
		}
		more, err := v.extentsTree.overflowExtents(rec.file.fileID, forkTypeRsrc, 0)
		if err != nil || len(more) == 0 {
			t.Fatalf("%s: resource fork has %d overflow extents, %v: the overflow tree is not exercised", path, len(more), err)
		}
	}
	for _, p := range []string{"/f", "/g"} {
		if err := v.WriteFile(p, []byte("first"), 0o644); err != nil {
			t.Fatal(err)
		}
		rsrcPlant(t, v, p, blocks)
		overflow(p)
	}
	_, want := rsrcRead(t, v, "/f")
	if err := v.WriteFile("/f", make([]byte, 20000), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := v.Truncate("/f", 3); err != nil {
		t.Fatal(err)
	}
	overflow("/f")
	if _, got := rsrcRead(t, v, "/f"); !bytes.Equal(got, want) {
		t.Fatal("the resource fork's bytes changed")
	}
	if err := v.DeleteFile("/g"); err != nil {
		t.Fatal(err)
	}
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "rfrag.img")
	if err := os.WriteFile(p, v.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	fsckImage(t, p)
}

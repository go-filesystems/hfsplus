package hfsplus

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
)

// Deleting a file or folder must delete its attribute records (inline and
// fork-data, with their blocks) in the same transaction.
func TestXattrDeleteRemovesEveryAttributeOfTheCNID(t *testing.T) {
	v := openXattrFixture(t, true)
	ids := map[string]uint32{}
	for _, p := range []string{"/f.txt", "/DIR", "/"} {
		_, _, id, err := v.xattrTarget(p)
		if err != nil {
			t.Fatal(err)
		}
		ids[p] = id
		items, err := v.scanAttrs(id)
		if err != nil || len(items) == 0 {
			t.Fatalf("fixture %s: %d records, %v", p, len(items), err)
		}
	}
	free := v.vh.FreeBlocks
	if err := v.DeleteFile("/f.txt"); err != nil {
		t.Fatal(err)
	}
	if v.vh.FreeBlocks <= free {
		t.Errorf("free blocks %d -> %d after deleting a file with a fork attribute", free, v.vh.FreeBlocks)
	}
	if err := v.DeleteDir("/DIR"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/f.txt", "/DIR"} {
		items, err := v.scanAttrs(ids[p])
		if err != nil || len(items) != 0 {
			t.Errorf("%s: %d attribute records left, %v", p, len(items), err)
		}
	}
	if got, err := v.GetXattr("/", "user.root"); err != nil || string(got) != "on the root" {
		t.Errorf("a neighbour's attribute was damaged: %q, %v", got, err)
	}
}

func TestXattrDeleteFileFaultLeavesTheImageUntouched(t *testing.T) {
	for _, at := range []string{"attrWriterDelete", "attrDeleteWalk"} {
		t.Run(at, func(t *testing.T) {
			v, f := xaOpen(t, xaBase(t, true))
			before := bytes.Clone(f.img)
			xattrHook = func(step string) error {
				if step == at {
					return errSeam
				}
				return nil
			}
			t.Cleanup(func() { xattrHook = nil })
			err := mutateNoPanic(func() error { return v.DeleteFile("/a") })
			xattrHook = nil
			if !errors.Is(err, errSeam) {
				t.Fatalf("DeleteFile = %v, want the injected error", err)
			}
			if !bytes.Equal(before, f.img) {
				t.Error("a failed delete changed the image")
			}
		})
	}
}

// A volume with no attributes tree deletes files without creating one.
func TestXattrDeleteWithoutATreeCreatesNone(t *testing.T) {
	v, _ := xaOpen(t, xaBase(t, false))
	walked := false
	xattrHook = func(step string) error {
		if step == "attrDeleteWalk" {
			walked = true
		}
		return nil
	}
	t.Cleanup(func() { xattrHook = nil })
	err := mutateNoPanic(func() error { return v.DeleteFile("/a") })
	xattrHook = nil
	if walked {
		t.Error("walked an attributes tree that does not exist")
	}
	if err != nil {
		t.Fatal(err)
	}
	if v.attrsTree != nil {
		t.Error("deleting created an attributes tree")
	}
}

// The new attributes tree is adopted only once the commit has succeeded.
func TestXattrNewTreeIsPublishedAfterTheCommit(t *testing.T) {
	v, _ := xaOpen(t, xaBase(t, false))
	var seen, called bool
	xattrHook = func(step string) error {
		if step == "attrRoom" {
			called = true
			seen = v.attrsTree != nil
		}
		return nil
	}
	t.Cleanup(func() { xattrHook = nil })
	if err := v.SetXattr("/a", "user.a", []byte("1")); err != nil {
		t.Fatal(err)
	}
	xattrHook = nil
	if !called {
		t.Fatal("the seam was not reached")
	}
	if seen {
		t.Error("the tree was visible to readers before the commit")
	}
	if v.attrsTree == nil {
		t.Error("the tree was not adopted after the commit")
	}
}

// A fork attribute whose extent overlaps a system file must not free it.
func TestXattrRemoveRefusesExtentsOverlappingSystemFiles(t *testing.T) {
	for _, c := range []string{"catalog", "attributes", "extents", "allocation"} {
		t.Run(c, func(t *testing.T) {
			img := xaFixtureImage(t)
			v0, _ := xaOpen(t, bytes.Clone(img))
			fd := map[string]forkData{
				"catalog": v0.vh.CatalogFile, "attributes": v0.vh.AttributesFile,
				"extents": v0.vh.ExtentsFile, "allocation": v0.vh.AllocationFile,
			}[c]
			start := fd.Extents[0].StartBlock
			g := xaGeometry(t, img)
			var fork *xaRecord
			recs := g.leafRecords(t)
			for i := range recs {
				if binary.BigEndian.Uint32(recs[i].data[0:4]) == attrForkData {
					fork = &recs[i]
				}
			}
			if fork == nil {
				t.Fatal("no fork record in the fixture")
			}
			binary.BigEndian.PutUint32(fork.data[24:28], start)
			v, f := xaOpen(t, img)
			before := bytes.Clone(f.img)
			err := mutateNoPanic(func() error { return v.RemoveXattr("/f.txt", "user.big") })
			if !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), "overlaps a system file") {
				t.Fatalf("RemoveXattr = %v, want ErrCorrupt (overlaps a system file)", err)
			}
			if !bytes.Equal(before, f.img) {
				t.Error("a refused removal changed the image")
			}
		})
	}
}

// WriteFile over an existing file keeps its CNID, so the attributes stay with it
// (TestXattrSurvivesOverwriteAndTruncate); only deleting the file removes them,
// leaving no orphans for its CNID.
func TestXattrOverwriteThenDeleteLeavesNoOrphans(t *testing.T) {
	v := openXattrFixture(t, true)
	_, _, id, err := v.xattrTarget("/f.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err := v.WriteFile("/f.txt", []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if items, err := v.scanAttrs(id); err != nil || len(items) == 0 {
		t.Fatalf("%d attribute records after an overwrite, %v", len(items), err)
	}
	if err := v.DeleteFile("/f.txt"); err != nil {
		t.Fatal(err)
	}
	if items, err := v.scanAttrs(id); err != nil || len(items) != 0 {
		t.Errorf("%d attribute records left for the deleted CNID, %v", len(items), err)
	}
}

func TestXattrDeleteDirFaultLeavesTheImageUntouched(t *testing.T) {
	v, f := xaOpen(t, xaBase(t, true))
	if err := v.MkDir("/d", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := v.SetXattr("/d", "user.d", []byte("1")); err != nil {
		t.Fatal(err)
	}
	before := bytes.Clone(f.img)
	xattrHook = func(step string) error {
		if step == "attrWriterDelete" {
			return errSeam
		}
		return nil
	}
	t.Cleanup(func() { xattrHook = nil })
	err := mutateNoPanic(func() error { return v.DeleteDir("/d") })
	xattrHook = nil
	if !errors.Is(err, errSeam) {
		t.Fatalf("DeleteDir = %v, want the injected error", err)
	}
	if !bytes.Equal(before, f.img) {
		t.Error("a failed delete changed the image")
	}
}

func TestXattrDeleteDirWithoutATreeSucceeds(t *testing.T) {
	v, _ := xaOpen(t, xaBase(t, false))
	if err := v.MkDir("/d", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := mutateNoPanic(func() error { return v.DeleteDir("/d") }); err != nil {
		t.Fatal(err)
	}
	if v.attrsTree != nil {
		t.Error("deleting created an attributes tree")
	}
}

// overlapsSpecial is an interval test: touching extents do not overlap, one
// shared block on either side does.
func TestXattrOverlapsSpecialEdges(t *testing.T) {
	v, _ := xaOpen(t, xaBase(t, false))
	for _, f := range []*forkData{&v.vh.AllocationFile, &v.vh.ExtentsFile, &v.vh.CatalogFile, &v.vh.AttributesFile, &v.vh.StartupFile} {
		for i := range f.Extents {
			f.Extents[i] = extentDescriptor{}
		}
	}
	v.vh.CatalogFile.Extents[0] = extentDescriptor{StartBlock: 100, BlockCount: 10} // blocks 100..109
	for _, c := range []struct {
		name string
		e    extentDescriptor
		want bool
	}{
		{"starts where it ends", extentDescriptor{StartBlock: 110, BlockCount: 5}, false},
		{"starts one block inside its end", extentDescriptor{StartBlock: 109, BlockCount: 5}, true},
		{"ends where it starts", extentDescriptor{StartBlock: 95, BlockCount: 5}, false},
		{"ends one block inside its start", extentDescriptor{StartBlock: 95, BlockCount: 6}, true},
		{"inside", extentDescriptor{StartBlock: 102, BlockCount: 2}, true},
		{"around", extentDescriptor{StartBlock: 90, BlockCount: 40}, true},
		{"far below", extentDescriptor{StartBlock: 1, BlockCount: 5}, false},
		{"far above", extentDescriptor{StartBlock: 500, BlockCount: 5}, false},
	} {
		if got := v.overlapsSpecial(c.e); got != c.want {
			t.Errorf("%s: overlapsSpecial(%v) = %v, want %v", c.name, c.e, got, c.want)
		}
	}
	// An unused (zero-count) extent slot never overlaps anything.
	v.vh.CatalogFile.Extents[1] = extentDescriptor{StartBlock: 300}
	if v.overlapsSpecial(extentDescriptor{StartBlock: 300, BlockCount: 1}) {
		t.Error("an empty extent slot overlapped")
	}
}

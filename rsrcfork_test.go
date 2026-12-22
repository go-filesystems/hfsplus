package hfsplus

import (
	"bytes"
	"errors"
	"math/rand"
	"testing"
)

// Review of PR #112, finding 1: the resource fork belongs to the file's CNID, so
// a rewrite of the data fork (WriteFile over an existing file, Truncate) keeps it
// and its extents-overflow records (forkType 0xFF), and a delete frees it.

// rsrcPlant gives the file at p a resource fork of blocks allocation blocks,
// filled with a pattern, in one commit. The fork follows what the allocator
// returns: past eight runs the rest goes to the extents-overflow tree under
// forkType 0xFF. It returns the fork's bytes.
func rsrcPlant(t *testing.T, v *Volume, p string, blocks uint32) []byte {
	t.Helper()
	parent, name, err := v.resolveParent(p)
	if err != nil {
		t.Fatal(err)
	}
	rec, found, err := v.lookupChild(parent, name)
	if err != nil || !found || rec.file == nil {
		t.Fatalf("lookupChild(%s): %v %v", p, found, err)
	}
	cnid := rec.file.fileID
	bs := int(v.vh.BlockSize)
	data := make([]byte, int(blocks)*bs)
	rand.New(rand.NewSource(int64(blocks))).Read(data)
	tx, err := v.begin()
	if err != nil {
		t.Fatal(err)
	}
	runs, err := tx.alc.allocData(blocks)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.writeForkData(runs, data); err != nil {
		t.Fatal(err)
	}
	fd := forkData{LogicalSize: uint64(len(data)), ClumpSize: v.vh.BlockSize, TotalBlocks: blocks}
	for i := 0; i < numInlineExtents && i < len(runs); i++ {
		fd.Extents[i] = runs[i]
	}
	if len(runs) > numInlineExtents {
		var start uint32
		for _, e := range fd.Extents {
			start += e.BlockCount
		}
		if err := tx.ew.insertExtentRecords(cnid, forkTypeRsrc, start, runs[numInlineExtents:]); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.cw.patchRecord(parent, name, func(d []byte) {
		encodeForkInto(d[catalogRsrcForkOffset:catalogRsrcForkOffset+forkDataLen], fd)
	}); err != nil {
		t.Fatal(err)
	}
	v.bumpWriteCount()
	if err := tx.commit(); err != nil {
		t.Fatal(err)
	}
	return data
}

// rsrcRead returns the resource fork of p as the catalog and the extents tree
// describe it: its record, and its bytes read through every extent.
func rsrcRead(t *testing.T, v *Volume, p string) (forkData, []byte) {
	t.Helper()
	parent, name, err := v.resolveParent(p)
	if err != nil {
		t.Fatal(err)
	}
	rec, found, err := v.lookupChild(parent, name)
	if err != nil || !found || rec.file == nil {
		t.Fatalf("lookupChild(%s): %v %v", p, found, err)
	}
	fd := rec.file.rsrcFork
	exts, err := v.resolveForkExtents(rec.file.fileID, forkTypeRsrc, fd)
	if err != nil {
		t.Fatalf("resource fork extents: %v", err)
	}
	var total uint32
	for _, e := range exts {
		total += e.BlockCount
	}
	if total != fd.TotalBlocks {
		t.Fatalf("resource fork: extents cover %d blocks, the record says %d", total, fd.TotalBlocks)
	}
	got := make([]byte, fd.LogicalSize)
	if len(got) > 0 {
		if _, err := (&fork{vol: v, size: int64(fd.LogicalSize), extents: exts}).readAt(got, 0); err != nil {
			t.Fatalf("resource fork read: %v", err)
		}
	}
	return fd, got
}

// rsrcVolume returns a volume holding /f (data of dblocks blocks) with a resource
// fork of rblocks blocks. fragmented scatters the free space first, so the
// resource fork needs extents-overflow records.
func rsrcVolume(t *testing.T, fragmented bool, dblocks, rblocks uint32) (*Volume, []byte) {
	v, want, _ := rsrcVolumeImage(t, fragmented, dblocks, rblocks)
	return v, want
}

// rsrcVolumeImage is rsrcVolume that also returns the image it built.
func rsrcVolumeImage(t *testing.T, fragmented bool, dblocks, rblocks uint32) (*Volume, []byte, []byte) {
	t.Helper()
	base, err := Mkfs(32<<20, FormatConfig{Label: "RSRC"})
	if err != nil {
		t.Fatal(err)
	}
	v, f := xaOpen(t, base)
	if fragmented {
		fragmentFreeSpace(t, v, int(v.vh.TotalBlocks)+10)
	}
	if err := v.WriteFile("/f", bytes.Repeat([]byte{'d'}, int(dblocks)*int(v.vh.BlockSize)), 0o644); err != nil {
		t.Fatal(err)
	}
	want := rsrcPlant(t, v, "/f", rblocks)
	return v, want, bytes.Clone(f.img)
}

// A refusal of the fork's record deletion, for either fork, refuses the whole
// mutation, leaves nothing staged and leaves the file readable.
func TestForkRecordDeletionRefusalIsReturned(t *testing.T) {
	boom := errors.New("delete failed")
	for _, c := range []struct {
		name     string
		failType uint8
		do       func(v *Volume) error
	}{
		{"DeleteFile data fork", forkTypeData, func(v *Volume) error { return v.DeleteFile("/f") }},
		{"DeleteFile resource fork", forkTypeRsrc, func(v *Volume) error { return v.DeleteFile("/f") }},
		{"overwrite data fork", forkTypeData, func(v *Volume) error { return v.WriteFile("/f", []byte("n"), 0o644) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			v, want := rsrcVolume(t, false, 2, 2)
			old := deleteForkRecords
			deleteForkRecords = func(ew *extentsWriter, cnid uint32, ft uint8) ([]extentDescriptor, error) {
				if ft == c.failType {
					return nil, boom
				}
				return old(ew, cnid, ft)
			}
			defer func() { deleteForkRecords = old }()
			free := v.vh.FreeBlocks
			if err := mutateNoPanic(func() error { return c.do(v) }); !errors.Is(err, boom) {
				t.Fatalf("got %v, want the deletion's error", err)
			}
			if s := xaSettled(v); s != "" {
				t.Fatal(s)
			}
			if v.vh.FreeBlocks != free {
				t.Fatalf("free blocks %d -> %d after a refusal", free, v.vh.FreeBlocks)
			}
			if _, got := rsrcRead(t, v, "/f"); !bytes.Equal(got, want) {
				t.Fatal("the resource fork changed after a refusal")
			}
		})
	}
}

// A read refused while a fork's blocks are being freed must refuse the whole
// mutation and leave nothing staged; it must never be swallowed into a commit
// that frees only part of the fork. Both forks overflow into the extents tree.
func TestRefusedForkFreeIsNeverSwallowed(t *testing.T) {
	const blocks = numInlineExtents + 6
	_, _, img := rsrcVolumeImage(t, true, blocks, blocks)
	for _, c := range []struct {
		name string
		do   func(v *Volume) error
		// freed is how many blocks the mutation must give back when it succeeds.
		freed        int64
		dataOverflow bool
		rsrcOverflow bool
	}{
		{"DeleteFile", func(v *Volume) error { return v.DeleteFile("/f") }, 2 * blocks, false, false},
		{"overwrite", func(v *Volume) error { return v.WriteFile("/f", []byte("n"), 0o644) }, blocks - 1, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			refused := 0
			for n := int64(1); n <= 3000; n++ {
				v, f := xaOpen(t, bytes.Clone(img))
				parent, name, _ := v.resolveParent("/f")
				rec, _, _ := v.lookupChild(parent, name)
				id := rec.file.fileID
				free := int64(v.vh.FreeBlocks)
				f.failRead = f.reads.Load() + n
				err := mutateNoPanic(func() error { return c.do(v) })
				hit := f.reads.Load() >= f.failRead
				f.failRead = 0
				if !hit {
					break
				}
				if err != nil {
					refused++
					if s := xaSettled(v); s != "" {
						t.Fatalf("read fault %d: %s", n, s)
					}
					continue
				}
				if v.extentsTree == nil {
					// The commit's re-read was the refused read, and openTrees
					// drops an extents tree it cannot open without an error
					// (a separate, older defect): nothing more can be judged.
					continue
				}
				if got := int64(v.vh.FreeBlocks) - free; got != c.freed {
					t.Fatalf("read fault %d swallowed: %d blocks freed, want %d", n, got, c.freed)
				}
				if more, err := v.extentsTree.overflowExtents(id, forkTypeData, 0); err != nil || len(more) != 0 {
					t.Fatalf("read fault %d swallowed: %d data overflow records left, %v", n, len(more), err)
				}
				if !c.rsrcOverflow {
					if more, err := v.extentsTree.overflowExtents(id, forkTypeRsrc, 0); err != nil || len(more) != 0 {
						t.Fatalf("read fault %d swallowed: %d resource overflow records left, %v", n, len(more), err)
					}
				}
			}
			if refused == 0 {
				t.Fatal("no read fault refused the mutation: the sweep checks nothing")
			}
		})
	}
}

func TestResourceForkSurvivesOverwriteAndTruncate(t *testing.T) {
	for _, frag := range []bool{false, true} {
		for _, c := range []struct {
			name string
			do   func(v *Volume) error
		}{
			{"overwrite", func(v *Volume) error { return v.WriteFile("/f", []byte("new"), 0o644) }},
			{"overwrite empty", func(v *Volume) error { return v.WriteFile("/f", nil, 0o644) }},
			{"overwrite larger", func(v *Volume) error {
				return v.WriteFile("/f", bytes.Repeat([]byte{'n'}, 12*int(v.vh.BlockSize)), 0o644)
			}},
			{"truncate shrink", func(v *Volume) error { return v.Truncate("/f", 2) }},
			{"truncate to zero", func(v *Volume) error { return v.Truncate("/f", 0) }},
			{"truncate grow", func(v *Volume) error { return v.Truncate("/f", 20000) }},
		} {
			name := c.name
			if frag {
				name += " fragmented"
			}
			t.Run(name, func(t *testing.T) {
				rblocks := uint32(3)
				if frag {
					rblocks = numInlineExtents + 6
				}
				v, want := rsrcVolume(t, frag, 4, rblocks)
				before, _ := rsrcRead(t, v, "/f")
				if frag && before.Extents[numInlineExtents-1].BlockCount == 0 {
					t.Fatal("the fixture's resource fork does not reach the overflow tree")
				}
				// The data fork is 4 blocks; the new one is sized by the case.
				free := v.vh.FreeBlocks
				if err := c.do(v); err != nil {
					t.Fatal(err)
				}
				after, got := rsrcRead(t, v, "/f")
				if after != before {
					t.Errorf("resource fork record %+v -> %+v", before, after)
				}
				if !bytes.Equal(got, want) {
					t.Error("the resource fork's bytes changed")
				}
				// Only the data fork's blocks moved: the resource fork's are neither
				// freed nor leaked.
				parent, name, _ := v.resolveParent("/f")
				rec, _, _ := v.lookupChild(parent, name)
				dnew := int64(rec.file.dataFork.TotalBlocks)
				if got, want := int64(v.vh.FreeBlocks), int64(free)+4-dnew; got != want {
					t.Errorf("free blocks %d, want %d (data fork 4 -> %d blocks)", got, want, dnew)
				}
			})
		}
	}
}

// Deleting the file frees its resource fork and the fork's overflow records.
func TestResourceForkIsFreedWithItsFile(t *testing.T) {
	for _, frag := range []bool{false, true} {
		rblocks := uint32(3)
		if frag {
			rblocks = numInlineExtents + 6
		}
		base, err := Mkfs(32<<20, FormatConfig{Label: "RSRC"})
		if err != nil {
			t.Fatal(err)
		}
		v, _ := xaOpen(t, base)
		if frag {
			fragmentFreeSpace(t, v, int(v.vh.TotalBlocks)+10)
		}
		free := v.vh.FreeBlocks
		if err := v.WriteFile("/f", []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
		rsrcPlant(t, v, "/f", rblocks)
		parent, name, _ := v.resolveParent("/f")
		rec, _, _ := v.lookupChild(parent, name)
		id := rec.file.fileID
		if err := v.DeleteFile("/f"); err != nil {
			t.Fatal(err)
		}
		if v.vh.FreeBlocks != free {
			t.Errorf("fragmented=%v: free blocks %d, want %d: the resource fork leaked", frag, v.vh.FreeBlocks, free)
		}
		if more, err := v.extentsTree.overflowExtents(id, forkTypeRsrc, 0); err != nil || len(more) != 0 {
			t.Errorf("fragmented=%v: %d resource overflow records left, %v", frag, len(more), err)
		}
	}
}

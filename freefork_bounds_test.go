package hfsplus

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"runtime/debug"
	"testing"
	"time"
)

// Review of PR #113, finding 1: freeFork trusted the extents on the disk. A
// crafted image could make a delete free the volume header, the catalog or the
// allocation file, or loop over four billion blocks. Every extent is now checked
// before a single block is freed, and a refusal leaves the volume as it was.

// catalogDataForkOffset is where the data fork's HFSPlusForkData starts in a
// catalog file record (TN1150: 88; the resource fork follows 80 bytes later).
const catalogDataForkOffset = catalogRsrcForkOffset - forkDataLen

// ffForge replaces the data fork record of the file at p by what mutate makes of
// the fork it had, in one commit, and returns the resulting image.
func ffForge(t *testing.T, base []byte, mutate func(v *Volume, fd *forkData)) (*Volume, *faultRW) {
	t.Helper()
	v, f := xaOpen(t, bytes.Clone(base))
	if err := v.WriteFile("/f", bytes.Repeat([]byte{'d'}, 3*int(v.vh.BlockSize)), 0o644); err != nil {
		t.Fatal(err)
	}
	parent, name, err := v.resolveParent("/f")
	if err != nil {
		t.Fatal(err)
	}
	rec, _, err := v.lookupChild(parent, name)
	if err != nil {
		t.Fatal(err)
	}
	fd := rec.file.dataFork
	mutate(v, &fd)
	tx, err := v.begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.cw.patchRecord(parent, name, func(d []byte) {
		encodeForkInto(d[catalogDataForkOffset:catalogDataForkOffset+forkDataLen], fd)
	}); err != nil {
		t.Fatal(err)
	}
	v.bumpWriteCount()
	if err := tx.commit(); err != nil {
		t.Fatal(err)
	}
	return v, f
}

// ffBase is a fresh 8 MiB volume image.
func ffBase(t testing.TB) []byte {
	t.Helper()
	base, err := Mkfs(8<<20, FormatConfig{Label: "FFORGE"})
	if err != nil {
		t.Fatal(err)
	}
	return base
}

// ffDeadline fails the test if f does not return in time: the unbounded loop this
// guards against would otherwise run for minutes.
func ffDeadline(t *testing.T, f func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- mutateNoPanic(f) }()
	select {
	case err := <-done:
		return err
	case <-time.After(20 * time.Second):
		t.Fatal("the mutation did not return: freeFork walked an unbounded extent")
		return nil
	}
}

func TestFreeForkRefusesCraftedExtents(t *testing.T) {
	// A bomb must be refused, not survived: cap the heap for the whole test.
	old := debug.SetMemoryLimit(512 << 20)
	defer debug.SetMemoryLimit(old)

	base := ffBase(t)
	cases := []struct {
		name   string
		forged func(v *Volume, fd *forkData)
	}{
		{"volume header", func(v *Volume, fd *forkData) {
			fd.Extents[0] = extentDescriptor{StartBlock: 0, BlockCount: 1}
			fd.TotalBlocks = 1
		}},
		{"alternate header", func(v *Volume, fd *forkData) {
			fd.Extents[0] = extentDescriptor{StartBlock: v.vh.TotalBlocks - 1, BlockCount: 1}
			fd.TotalBlocks = 1
		}},
		{"catalog", func(v *Volume, fd *forkData) {
			fd.Extents[0] = extentDescriptor{StartBlock: v.vh.CatalogFile.Extents[0].StartBlock, BlockCount: 1}
			fd.TotalBlocks = 1
		}},
		{"extents file", func(v *Volume, fd *forkData) {
			fd.Extents[0] = extentDescriptor{StartBlock: v.vh.ExtentsFile.Extents[0].StartBlock, BlockCount: 1}
			fd.TotalBlocks = 1
		}},
		{"allocation file", func(v *Volume, fd *forkData) {
			fd.Extents[0] = extentDescriptor{StartBlock: v.vh.AllocationFile.Extents[0].StartBlock, BlockCount: 1}
			fd.TotalBlocks = 1
		}},
		{"past the volume", func(v *Volume, fd *forkData) {
			fd.Extents[0] = extentDescriptor{StartBlock: v.vh.TotalBlocks, BlockCount: 1}
			fd.TotalBlocks = 1
		}},
		{"run crosses the end of the volume", func(v *Volume, fd *forkData) {
			fd.Extents[0] = extentDescriptor{StartBlock: v.vh.TotalBlocks - 1, BlockCount: 2}
			fd.TotalBlocks = 2
		}},
		{"start plus count wraps 32 bits", func(v *Volume, fd *forkData) {
			fd.Extents[0] = extentDescriptor{StartBlock: math.MaxUint32 - 1, BlockCount: 4}
			fd.TotalBlocks = 4
		}},
		{"four billion blocks", func(v *Volume, fd *forkData) {
			fd.Extents[0] = extentDescriptor{StartBlock: 0, BlockCount: math.MaxUint32}
			fd.TotalBlocks = math.MaxUint32
		}},
		{"sum differs from the fork's total", func(v *Volume, fd *forkData) {
			fd.TotalBlocks += 2
		}},
		{"sum differs, total smaller", func(v *Volume, fd *forkData) {
			fd.TotalBlocks--
		}},
	}
	ops := []struct {
		name string
		do   func(v *Volume) error
	}{
		{"DeleteFile", func(v *Volume) error { return v.DeleteFile("/f") }},
		{"overwrite", func(v *Volume) error { return v.WriteFile("/f", []byte("new"), 0o644) }},
		{"Truncate", func(v *Volume) error { return v.Truncate("/f", 1) }},
	}
	for _, c := range cases {
		for _, op := range ops {
			t.Run(c.name+"/"+op.name, func(t *testing.T) {
				v, f := ffForge(t, base, c.forged)
				before := bytes.Clone(f.img)
				free := v.vh.FreeBlocks
				err := ffDeadline(t, func() error { return op.do(v) })
				if err == nil {
					t.Fatal("the mutation was accepted on a forged fork")
				}
				if op.name == "DeleteFile" && !errors.Is(err, ErrCorrupt) {
					// Nothing reads the fork before freeFork does: a refusal that is
					// not ErrCorrupt is a panic or a failure further down.
					t.Fatalf("DeleteFile was refused with %v, want ErrCorrupt from freeFork", err)
				}
				if !errors.Is(err, ErrCorrupt) {
					// Truncate and an overwrite may be refused earlier, by the read of
					// the fork or the allocator; any refusal must leave the image alone.
					t.Logf("refused with %v", err)
				}
				// An overwrite or a truncate writes the new data into free blocks before
				// it frees the old fork; those bytes are unreferenced, so only a delete
				// promises a byte-identical image.
				if op.name == "DeleteFile" && !bytes.Equal(f.img, before) {
					t.Fatal("a refused mutation changed the image")
				}
				if s := xaSettled(v); s != "" {
					t.Fatal(s)
				}
				if v.vh.FreeBlocks != free {
					t.Fatalf("free blocks %d -> %d after a refusal", free, v.vh.FreeBlocks)
				}
			})
		}
	}
}

// DeleteFile and the overwrite must be refused by freeFork itself, with
// ErrCorrupt, not by something that happens to fail first.
func TestFreeForkRefusalIsErrCorrupt(t *testing.T) {
	for _, c := range []struct {
		name string
		do   func(v *Volume) error
	}{
		{"DeleteFile", func(v *Volume) error { return v.DeleteFile("/f") }},
		{"overwrite", func(v *Volume) error { return v.WriteFile("/f", []byte("new"), 0o644) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			v, _ := ffForge(t, ffBase(t), func(v *Volume, fd *forkData) {
				fd.Extents[0] = extentDescriptor{StartBlock: v.vh.CatalogFile.Extents[0].StartBlock, BlockCount: 1}
				fd.TotalBlocks = 1
			})
			if err := c.do(v); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("got %v, want ErrCorrupt", err)
			}
		})
	}
}

// The valid case still frees: the file's blocks go back and the volume reads on.
func TestFreeForkStillFreesAValidFork(t *testing.T) {
	v, _ := ffForge(t, ffBase(t), func(*Volume, *forkData) {})
	free := v.vh.FreeBlocks
	if err := v.DeleteFile("/f"); err != nil {
		t.Fatal(err)
	}
	if got := v.vh.FreeBlocks - free; got != 3 {
		t.Fatalf("freed %d blocks, want 3", got)
	}
}

// FuzzFreeForkExtents forges a data fork from the fuzzer's numbers and deletes,
// overwrites or truncates the file. The mutation either succeeds on a fork that
// is sound (so the header block is still allocated) or is refused with the image
// untouched; it never panics and never runs away.
func FuzzFreeForkExtents(f *testing.F) {
	f.Add(uint8(0), uint32(1), uint32(0), uint32(1), uint32(0), uint32(0))
	f.Add(uint8(1), uint32(3), uint32(40), uint32(3), uint32(0), uint32(0))
	f.Add(uint8(2), uint32(4), uint32(math.MaxUint32-1), uint32(4), uint32(0), uint32(0))
	f.Add(uint8(0), uint32(math.MaxUint32), uint32(0), uint32(math.MaxUint32), uint32(0), uint32(0))
	f.Add(uint8(0), uint32(2), uint32(40), uint32(1), uint32(60), uint32(1))
	base := ffBase(f)
	f.Fuzz(func(t *testing.T, op uint8, total, s0, c0, s1, c1 uint32) {
		v, fl := ffForge(t, base, func(_ *Volume, fd *forkData) {
			fd.Extents[0] = extentDescriptor{StartBlock: s0, BlockCount: c0}
			fd.Extents[1] = extentDescriptor{StartBlock: s1, BlockCount: c1}
			fd.TotalBlocks = total
		})
		before := bytes.Clone(fl.img)
		var err error
		switch op % 3 {
		case 0:
			err = ffDeadline(t, func() error { return v.DeleteFile("/f") })
		case 1:
			err = ffDeadline(t, func() error { return v.WriteFile("/f", []byte("n"), 0o644) })
		default:
			err = ffDeadline(t, func() error { return v.Truncate("/f", 1) })
		}
		if err != nil {
			// Only a delete promises a byte-identical image: the others write the
			// new data into free blocks before they free the old fork.
			if op%3 == 0 && !bytes.Equal(fl.img, before) {
				t.Fatal("a refused mutation changed the image")
			}
			if s := xaSettled(v); s != "" {
				t.Fatal(s)
			}
			return
		}
		tx, berr := v.begin()
		if berr != nil {
			t.Fatal(berr)
		}
		defer v.abort()
		if !tx.alc.test(0) {
			t.Fatal("the mutation freed the volume header's block")
		}
		if !tx.alc.test(v.vh.CatalogFile.Extents[0].StartBlock) {
			t.Fatal("the mutation freed the catalog's first block")
		}
	})
}

// overlapsReserved errors only on a damaged extents tree, which deleteForkRecords
// has read already: the seam makes the check fail so the refusal is held.
func TestFreeForkRefusesWhenTheOverlapCheckFails(t *testing.T) {
	boom := errors.New("overlap check failed")
	old := forkSystemRuns
	forkSystemRuns = func(*Volume) ([]extentDescriptor, error) { return nil, boom }
	defer func() { forkSystemRuns = old }()
	v, f := ffForge(t, ffBase(t), func(*Volume, *forkData) {})
	before := bytes.Clone(f.img)
	free := v.vh.FreeBlocks
	if err := ffDeadline(t, func() error { return v.DeleteFile("/f") }); !errors.Is(err, boom) {
		t.Fatalf("got %v, want the check's error", err)
	}
	if s := xaSettled(v); s != "" {
		t.Fatal(s)
	}
	if v.vh.FreeBlocks != free || !bytes.Equal(f.img, before) {
		t.Fatal("a refused delete changed the volume")
	}
}

// The bound is the first line of defence and must hold on its own: with the overlap
// check reporting "no overlap", a run outside the volume is still refused and the
// image is untouched.
func TestFreeForkBoundHoldsWithoutTheOverlapCheck(t *testing.T) {
	old := forkOverlapsReserved
	forkOverlapsReserved = func(*Volume, []extentDescriptor, extentDescriptor) bool { return false }
	defer func() { forkOverlapsReserved = old }()
	for _, c := range []struct {
		name  string
		start func(v *Volume) uint32
		count uint32
	}{
		{"past the volume", func(v *Volume) uint32 { return v.vh.TotalBlocks + 10 }, 1},
		{"crosses the end", func(v *Volume) uint32 { return v.vh.TotalBlocks - 1 }, 2},
		{"wraps 32 bits", func(*Volume) uint32 { return math.MaxUint32 - 1 }, 4},
	} {
		t.Run(c.name, func(t *testing.T) {
			v, f := ffForge(t, ffBase(t), func(v *Volume, fd *forkData) {
				fd.Extents[0] = extentDescriptor{StartBlock: c.start(v), BlockCount: c.count}
				fd.TotalBlocks = c.count
			})
			before := bytes.Clone(f.img)
			err := ffDeadline(t, func() error { return v.DeleteFile("/f") })
			if !errors.Is(err, ErrCorrupt) {
				t.Fatalf("got %v, want ErrCorrupt from the bound", err)
			}
			if !bytes.Equal(f.img, before) {
				t.Fatal("a refused delete changed the image")
			}
		})
	}
}

// A system file's continuation extents live in the extents-overflow tree (TN1150,
// "Extents Overflow File"), not in the volume header. A fork extent over one of
// them must be refused with ErrCorrupt and free nothing; this is the half of the
// reserved check that overlapsSpecial does not see.
func TestFreeForkRefusesAnExtentOverASystemFileOverflowExtent(t *testing.T) {
	base := ffBase(t)
	forge := func(t *testing.T) (*Volume, *faultRW, extentDescriptor) {
		var run extentDescriptor
		v, f := ffForge(t, base, func(v *Volume, fd *forkData) {
			run = extentDescriptor{StartBlock: v.vh.TotalBlocks / 2, BlockCount: 1}
			fd.Extents[0] = run
			for i := 1; i < len(fd.Extents); i++ {
				fd.Extents[i] = extentDescriptor{}
			}
			fd.TotalBlocks = 1
		})
		if v.overlapsSpecial(run) {
			t.Fatalf("precondition: %v must not be seen by overlapsSpecial", run)
		}
		return v, f, run
	}
	// Control: with no overflow record over it, the same fork is freed.
	ctl, _, _ := forge(t)
	if err := ffDeadline(t, func() error { return ctl.DeleteFile("/f") }); err != nil {
		t.Fatalf("control: a fork on free blocks must be deletable: %v", err)
	}
	for _, id := range systemFileIDs {
		t.Run(string(rune('0'+id)), func(t *testing.T) {
			v, f, run := forge(t)
			tx, err := v.begin()
			if err != nil {
				t.Fatal(err)
			}
			over := extentDescriptor{StartBlock: run.StartBlock - 1, BlockCount: 3}
			if err := tx.ew.insertExtentRecords(id, forkTypeData, 8, []extentDescriptor{over}); err != nil {
				t.Fatal(err)
			}
			if err := tx.commit(); err != nil {
				t.Fatal(err)
			}
			before := bytes.Clone(f.img)
			free := v.vh.FreeBlocks
			err = ffDeadline(t, func() error { return v.DeleteFile("/f") })
			if !errors.Is(err, ErrCorrupt) {
				t.Fatalf("DeleteFile = %v, want ErrCorrupt", err)
			}
			if v.vh.FreeBlocks != free || !bytes.Equal(f.img, before) {
				t.Fatal("a refused delete freed blocks or changed the image")
			}
		})
	}
}

// The bound is exact: a run that ends on the last block of the volume is inside it,
// so with the overlap check off nothing refuses it. This pins the comparison from
// the permissive side.
func TestFreeForkBoundAcceptsARunEndingAtTheLastBlock(t *testing.T) {
	old := forkOverlapsReserved
	forkOverlapsReserved = func(*Volume, []extentDescriptor, extentDescriptor) bool { return false }
	defer func() { forkOverlapsReserved = old }()
	v, _ := ffForge(t, ffBase(t), func(v *Volume, fd *forkData) {
		fd.Extents[0] = extentDescriptor{StartBlock: v.vh.TotalBlocks - 1, BlockCount: 1}
		fd.TotalBlocks = 1
	})
	if err := ffDeadline(t, func() error { return v.DeleteFile("/f") }); err != nil {
		t.Fatalf("a run ending on the last block is inside the bound: %v", err)
	}
}

// An extents file that has spilled past its inline extents (TN1150: the extents
// file's own continuation extents are recorded in the extents-overflow file under
// its CNID 3) is re-resolved through the tree it opened first, and reopened over
// the full extent list. A writable open still succeeds; the reopened tree must
// cover the continuation, or a later overlap check would read a truncated tree.
func TestOpenReopensASpilledExtentsFileOverItsContinuation(t *testing.T) {
	v, f := xaOpen(t, bytes.Clone(ffBase(t)))
	var covered uint32
	for _, e := range v.vh.ExtentsFile.Extents {
		covered += e.BlockCount
	}
	run := extentDescriptor{StartBlock: v.vh.TotalBlocks / 2, BlockCount: 1}
	tx, err := v.begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.ew.insertExtentRecords(kHFSExtentsFileID, forkTypeData, covered, []extentDescriptor{run}); err != nil {
		t.Fatal(err)
	}
	v.bumpWriteCount()
	if err := tx.commit(); err != nil {
		t.Fatal(err)
	}
	img := bytes.Clone(f.img)
	// The extents file's totalBlocks (forkData offset 12) in the primary header.
	binary.BigEndian.PutUint32(img[volumeHeaderOffset+0x70+forkDataLen+12:], covered+1)
	check := func(name string, v *Volume, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if v.extentsErr != nil {
			t.Fatalf("%s: extentsErr = %v", name, v.extentsErr)
		}
		if got := v.extentsTree.f.extents; len(got) == 0 || got[len(got)-1] != run {
			t.Fatalf("%s: the reopened extents tree covers %v, want it to end with the continuation %v", name, got, run)
		}
	}
	ro, err := Open(bytesReaderAt(img), int64(len(img)))
	check("read-only", ro, err)
	rw, err := OpenWritable(bytes.Clone(img), nil)
	check("writable", rw, err)
}

// The same spilled extents file whose overflow tree cannot be read: the
// re-resolution fails, a read-only open serves what it has and says why, and a
// writable open refuses.
func TestOpenRefusesWritableWhenASpilledExtentsFileCannotBeResolved(t *testing.T) {
	// A fresh volume's extents tree is empty (no root node): give it one record.
	w, f := xaOpen(t, bytes.Clone(ffBase(t)))
	tx, err := w.begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.ew.insertExtentRecords(99, forkTypeData, 8, []extentDescriptor{{StartBlock: w.vh.TotalBlocks / 2, BlockCount: 1}}); err != nil {
		t.Fatal(err)
	}
	w.bumpWriteCount()
	if err := tx.commit(); err != nil {
		t.Fatal(err)
	}
	img := bytes.Clone(f.img)
	v, err := Open(bytesReaderAt(img), int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	var covered uint32
	for _, e := range v.vh.ExtentsFile.Extents {
		covered += e.BlockCount
	}
	binary.BigEndian.PutUint32(img[volumeHeaderOffset+0x70+forkDataLen+12:], covered+1)
	root := int(v.extentsTree.header.RootNode)
	ns := int(v.extentsTree.header.NodeSize)
	if root == 0 {
		t.Fatal("precondition: the extents tree has no root node to damage")
	}
	off := int(v.vh.ExtentsFile.Extents[0].StartBlock)*int(v.vh.BlockSize) + root*ns
	for i := off; i < off+ns; i++ {
		img[i] = 0xFF
	}
	ro, err := Open(bytesReaderAt(img), int64(len(img)))
	if err != nil {
		t.Fatalf("a read-only open must tolerate it: %v", err)
	}
	if ro.extentsErr == nil {
		t.Fatal("the failed re-resolution was not recorded in extentsErr")
	}
	if _, err := OpenWritable(bytes.Clone(img), nil); err == nil {
		t.Fatal("a writable open accepted an extents file it could not resolve")
	}
}

// A writable open must fail loudly on an extents tree it cannot open; a read-only
// one still serves the volume.
func TestWritableOpenRefusesAnUnopenableExtentsTree(t *testing.T) {
	img := bytes.Clone(ffBase(t))
	v, err := Open(bytesReaderAt(img), int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	if v.vh.ExtentsFile.LogicalSize == 0 {
		t.Fatal("precondition: Mkfs must create an extents file (ExtentsFile.LogicalSize != 0), or this test damages nothing")
	}
	bs := int(v.vh.BlockSize)
	start := int(v.vh.ExtentsFile.Extents[0].StartBlock) * bs
	for i := start; i < start+bs; i++ {
		img[i] = 0xFF
	}
	ro, err := Open(bytesReaderAt(img), int64(len(img)))
	if err != nil {
		t.Fatalf("a read-only open must tolerate it: %v", err)
	}
	if ro.extentsErr == nil {
		t.Fatal("the damage was not noticed: the test damages nothing")
	}
	if _, err := OpenWritable(bytes.Clone(img), nil); err == nil {
		t.Fatal("a writable open accepted an unopenable extents tree")
	}
}

package hfsplus

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// Review of PR #111: attributes survive Truncate and an overwrite (A), a refused
// mutation leaves nothing staged (B), the attribute-extent check knows the
// system files' overflow extents and the volume-header blocks (D).

// xaSettled reports why v still holds the edits of a refused mutation, or "".
func xaSettled(v *Volume) string {
	switch {
	case len(v.regions) > 0:
		return "staged regions are still laid over the image"
	case v.extentsWriter != nil:
		return "the extents writer of the refused transaction is still bound"
	case v.werr != nil:
		return "a write error is latched"
	}
	return ""
}

// The attributes are keyed by CNID, and macOS keeps them across a truncate or an
// overwrite: so does this driver, inline and fork-data ones alike.
func TestXattrSurvivesOverwriteAndTruncate(t *testing.T) {
	for _, c := range []struct {
		name string
		do   func(v *Volume) error
		want string // "" = check only the attributes
	}{
		{"overwrite", func(v *Volume) error { return v.WriteFile("/f.txt", []byte("new"), 0o644) }, "new"},
		{"overwrite empty", func(v *Volume) error { return v.WriteFile("/f.txt", nil, 0o644) }, ""},
		{"truncate shrink", func(v *Volume) error { return v.Truncate("/f.txt", 2) }, "<2>"},
		{"truncate to zero", func(v *Volume) error { return v.Truncate("/f.txt", 0) }, ""},
		{"truncate grow", func(v *Volume) error { return v.Truncate("/f.txt", 20000) }, "<20000>"},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := openXattrFixture(t, true)
			parent, cname, id, err := v.xattrTarget("/f.txt")
			if err != nil {
				t.Fatal(err)
			}
			before, err := v.scanAttrs(id)
			if err != nil || len(before) < 3 {
				t.Fatalf("fixture: %d records, %v", len(before), err)
			}
			free := v.vh.FreeBlocks
			if err := c.do(v); err != nil {
				t.Fatal(err)
			}
			_, _, id2, err := v.xattrTarget("/f.txt")
			if err != nil || id2 != id {
				t.Fatalf("CNID %d -> %d (%v): the attributes are keyed by it", id, id2, err)
			}
			after, err := v.scanAttrs(id)
			if err != nil || len(after) != len(before) {
				t.Fatalf("%d attribute records -> %d, %v", len(before), len(after), err)
			}
			for n, want := range xattrFixtureValues()["/f.txt"] {
				if got, err := v.GetXattr("/f.txt", n); err != nil || string(got) != want {
					t.Errorf("GetXattr(%s) = %d bytes, %v; want %d bytes", n, len(got), err, len(want))
				}
			}
			rec, found, err := v.lookupChild(parent, cname)
			if err != nil || !found || rec.file == nil {
				t.Fatalf("lookupChild: %v %v", found, err)
			}
			if rec.file.flags&kHFSHasAttributesMask == 0 {
				t.Error("the has-attributes flag was lost")
			}
			if rec.file.fileID != id {
				t.Errorf("catalog record CNID %d, want %d", rec.file.fileID, id)
			}
			switch {
			case strings.HasPrefix(c.want, "<"):
				got, err := v.ReadFile("/f.txt")
				if err != nil {
					t.Fatal(err)
				}
				if int64(len(got)) != atoi64(t, strings.Trim(c.want, "<>")) {
					t.Errorf("size %d, want %s", len(got), c.want)
				}
			case c.want != "":
				if got, err := v.ReadFile("/f.txt"); err != nil || string(got) != c.want {
					t.Errorf("ReadFile = %q, %v", got, err)
				}
			}
			// The fork attribute's blocks are still its own: no leak, no double free.
			if c.name == "overwrite" && v.vh.FreeBlocks < free-1 {
				t.Errorf("free blocks %d -> %d", free, v.vh.FreeBlocks)
			}
		})
	}
}

func atoi64(t *testing.T, s string) int64 {
	t.Helper()
	var n int64
	for _, r := range s {
		n = n*10 + int64(r-'0')
	}
	return n
}

// A file whose fork continues in the extents-overflow tree keeps its attributes
// when it is replaced under the same CNID, and the new overflow records are the
// new fork's, not the old one's.
func TestXattrSurvivesOverwriteOfAFragmentedFile(t *testing.T) {
	v, _, _ := xaFragmented(t)
	bs := int(v.vh.BlockSize)
	_, _, id, err := v.xattrTarget("/big")
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(2))
	for _, nblk := range []int{numInlineExtents + 30, numInlineExtents + 10, 3} {
		want := make([]byte, nblk*bs)
		rng.Read(want)
		if err := v.WriteFile("/big", want, 0o644); err != nil {
			t.Fatalf("%d blocks: %v", nblk, err)
		}
		got, err := v.ReadFile("/big")
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%d blocks: read back %d bytes, %v", nblk, len(got), err)
		}
		if g, err := v.GetXattr("/big", "user.keep"); err != nil || string(g) != "kept" {
			t.Fatalf("%d blocks: GetXattr = %q, %v", nblk, g, err)
		}
		r, err := v.lookupPath("/big")
		if err != nil || r.rec.file == nil || r.rec.file.fileID != id {
			t.Fatalf("%d blocks: lookupPath = %+v, %v", nblk, r, err)
		}
		exts, err := v.resolveForkExtents(id, forkTypeData, r.rec.file.dataFork)
		if err != nil {
			t.Fatal(err)
		}
		var total uint32
		for _, e := range exts {
			total += e.BlockCount
		}
		if total != uint32(nblk) {
			t.Fatalf("%d blocks: the fork resolves to %d", nblk, total)
		}
		if (nblk > numInlineExtents+5) && len(exts) <= numInlineExtents {
			t.Fatalf("%d blocks: %d extents, the overflow tree was not exercised", nblk, len(exts))
		}
	}
	if err := v.Truncate("/big", int64(20*bs)); err != nil {
		t.Fatal(err)
	}
	if g, err := v.GetXattr("/big", "user.keep"); err != nil || string(g) != "kept" {
		t.Fatalf("after Truncate: GetXattr = %q, %v", g, err)
	}
}

// A read that fails anywhere in an overwrite of a fragmented file (its old
// records removed, the new overflow records inserted) leaves the old file or the
// new one on the image, never a mixture, and the attribute either way.
func TestXattrOverwriteOfAFragmentedFileSurfacesReadFaults(t *testing.T) {
	v, f, old := xaFragmented(t)
	bs := int(v.vh.BlockSize)
	repl := make([]byte, (numInlineExtents+12)*bs)
	rand.New(rand.NewSource(3)).Read(repl)
	fired := 0
	for n := int64(1); n <= 400; n++ {
		f.failRead = f.reads.Load() + n
		err := mutateNoPanic(func() error { return v.WriteFile("/big", repl, 0o644) })
		hit := f.reads.Load() >= f.failRead
		f.failRead = 0
		if !hit {
			if err != nil {
				t.Fatalf("read %d: no fault fired and WriteFile = %v", n, err)
			}
			break
		}
		fired++
		// A fault after the commit (its reopen reads the trees again) leaves the
		// overwrite done on the image, and openTrees tolerates an unreadable
		// extents tree by design: the parsed view is rebuilt here, then the image
		// is judged. It holds the old file or the new one, never a mixture, and
		// the new one when WriteFile said nil.
		if rerr := v.reopen(); rerr != nil {
			t.Fatalf("read %d: reopen: %v", n, rerr)
		}
		got, rerr := v.ReadFile("/big")
		isNew := rerr == nil && bytes.Equal(got, repl)
		if rerr != nil || (!isNew && !bytes.Equal(got, old)) || (err == nil && !isNew) {
			t.Fatalf("read %d failed (WriteFile = %v): the file reads back %d bytes, %v", n, err, len(got), rerr)
		}
		if g, gerr := v.GetXattr("/big", "user.keep"); gerr != nil || string(g) != "kept" {
			t.Fatalf("read %d failed (WriteFile = %v): GetXattr = %q, %v", n, err, g, gerr)
		}
		if isNew {
			old = repl
			repl = bytes.Clone(repl)
			repl[0] ^= 0xff
		}
	}
	if fired < 5 {
		t.Fatalf("only %d faults fired", fired)
	}
}

// xaFragmented returns a 32 MiB volume whose only free blocks are scattered
// singles, holding /big (more than eight extents) with the attribute user.keep.
func xaFragmented(t *testing.T) (*Volume, *faultRW, []byte) {
	t.Helper()
	base, err := Mkfs(32<<20, FormatConfig{Label: "XKEEP"})
	if err != nil {
		t.Fatal(err)
	}
	v, f := xaOpen(t, base)
	holes := fragmentFreeSpace(t, v, int(v.vh.TotalBlocks)+10)
	nblk := numInlineExtents + 24
	if holes < nblk*4 {
		t.Fatalf("only %d holes", holes)
	}
	want := make([]byte, nblk*int(v.vh.BlockSize))
	rand.New(rand.NewSource(1)).Read(want)
	if err := v.WriteFile("/big", want, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := v.SetXattr("/big", "user.keep", []byte("kept")); err != nil {
		t.Fatal(err)
	}
	return v, f, want
}

// The insert of the new fork's overflow records is an error path of an overwrite:
// a fragmented replacement of a one-block file, with the insert forced to fail
// through the insertSpill seam. The overwrite is refused, nothing is staged and
// the file and its attribute read as before.
func TestOverwriteSpillInsertFailureIsRefusedAndAborted(t *testing.T) {
	v, f, _ := xaFragmented(t)
	bs := int(v.vh.BlockSize)
	small := bytes.Repeat([]byte{7}, bs)
	if err := v.WriteFile("/small", small, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := v.SetXattr("/small", "user.keep", []byte("kept")); err != nil {
		t.Fatal(err)
	}
	repl := make([]byte, (numInlineExtents+6)*bs)
	boom := errors.New("insert failed")
	calls := 0
	old := insertSpill
	insertSpill = func(*extentsWriter, uint32, uint32, []extentDescriptor) error { calls++; return boom }
	defer func() { insertSpill = old }()
	before := bytes.Clone(f.img)
	err := mutateNoPanic(func() error { return v.WriteFile("/small", repl, 0o644) })
	if !errors.Is(err, boom) || calls != 1 {
		t.Fatalf("WriteFile = %v after %d inserts, want the insert's error", err, calls)
	}
	if !bytes.Equal(before, f.img) {
		t.Error("the refused overwrite changed the image")
	}
	if got, rerr := v.ReadFile("/small"); rerr != nil || !bytes.Equal(got, small) {
		t.Fatalf("/small reads back %d bytes, %v", len(got), rerr)
	}
	if g, gerr := v.GetXattr("/small", "user.keep"); gerr != nil || string(g) != "kept" {
		t.Fatalf("GetXattr = %q, %v", g, gerr)
	}
}

// A damaged attributes tree no longer refuses an overwrite or a Truncate: the
// records are not touched, so they are not read either, and they stay as they were.
func TestXattrOverwriteWithADamagedTreeKeepsItsRecords(t *testing.T) {
	for _, c := range []struct {
		name string
		do   func(v *Volume) error
	}{
		{"overwrite", func(v *Volume) error { return v.WriteFile("/a", []byte("replaced"), 0o644) }},
		{"truncate", func(v *Volume) error { return v.Truncate("/a", 3) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			img := xaBase(t, true)
			g := xaGeometry(t, img)
			recs := g.leafRecords(t)
			keep := make([]byte, 0, 64)
			for _, r := range recs {
				keep = append(keep, r.data...)
			}
			sizeOff := g.base + 14 + 18
			binary.BigEndian.PutUint16(g.img[sizeOff:], 0) // node size 0: the tree cannot be opened
			v, f := xaOpen(t, img)
			if v.attrsErr == nil {
				t.Fatal("the damaged tree was accepted")
			}
			if err := c.do(v); err != nil {
				t.Fatalf("refused because of the damaged attributes tree: %v", err)
			}
			if v.attrsErr == nil {
				t.Error("the tree was repaired by the overwrite")
			}
			// Put the header back and read the records the file system still holds.
			binary.BigEndian.PutUint16(f.img[sizeOff:], uint16(g.ns))
			g2 := xaGeometry(t, f.img)
			var got []byte
			for _, r := range g2.leafRecords(t) {
				got = append(got, r.data...)
			}
			if !bytes.Equal(got, keep) {
				t.Error("an attribute record changed")
			}
		})
	}
}

// B. A refusal after the mutation staged edits must leave the handle reading the
// disk, not the staged state.
func TestXattrRefusedDeleteFileLeavesTheFileReadable(t *testing.T) {
	v, f, want := xaFragmented(t)
	img := bytes.Clone(f.img)
	g := xaGeometry(t, img)
	binary.BigEndian.PutUint16(g.img[g.base+14+18:], 0) // damage the tree
	v, _ = xaOpen(t, img)
	if v.attrsErr == nil {
		t.Fatal("the damaged tree was accepted")
	}
	err := mutateNoPanic(func() error { return v.DeleteFile("/big") })
	if err == nil || !strings.Contains(err.Error(), "btree node size 0") {
		t.Fatalf("DeleteFile = %v, want the tree's error", err)
	}
	if s := xaSettled(v); s != "" {
		t.Error(s)
	}
	got, err := v.ReadFile("/big")
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("ReadFile after a refused DeleteFile: %d bytes, %v", len(got), err)
	}
}

func TestXattrRefusedDeleteDirLeavesNothingStaged(t *testing.T) {
	v, _ := xaOpen(t, xaBase(t, true))
	if err := v.MkDir("/d", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := v.SetXattr("/d", "user.d", []byte("1")); err != nil {
		t.Fatal(err)
	}
	v.attrsErr = errSeam // as a damaged tree reports itself to attrWriter
	v.attrsTree = nil
	err := mutateNoPanic(func() error { return v.DeleteDir("/d") })
	if !errors.Is(err, errSeam) {
		t.Fatalf("DeleteDir = %v", err)
	}
	if s := xaSettled(v); s != "" {
		t.Error(s)
	}
}

func TestXattrRefusedXattrWritesLeaveNothingStaged(t *testing.T) {
	for _, c := range []struct {
		name string
		step string
		do   func(v *Volume) error
	}{
		{"SetXattr", "insert", func(v *Volume) error { return v.SetXattr("/a", "user.a", []byte("NEW")) }},
		{"RemoveXattr", "hasAttrs", func(v *Volume) error { return v.RemoveXattr("/a", "user.a") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			v, _ := xaOpen(t, xaBase(t, true))
			xattrHook = func(step string) error {
				if step == c.step {
					return errSeam
				}
				return nil
			}
			t.Cleanup(func() { xattrHook = nil })
			err := mutateNoPanic(func() error { return c.do(v) })
			xattrHook = nil
			if !errors.Is(err, errSeam) {
				t.Fatalf("%s = %v, want the injected error", c.name, err)
			}
			if s := xaSettled(v); s != "" {
				t.Error(s)
			}
			if got, err := v.GetXattr("/a", "user.a"); err != nil || string(got) != "1" {
				t.Errorf("GetXattr after the refusal = %q, %v: the handle reads staged state", got, err)
			}
		})
	}
}

// abortOnErr drops what a refused transaction staged and only then.
func TestAbortOnErr(t *testing.T) {
	v, _ := xaOpen(t, xaBase(t, false))
	if _, err := v.begin(); err != nil {
		t.Fatal(err)
	}
	var ok error
	v.abortOnErr(&ok)
	if v.extentsWriter == nil {
		t.Fatal("a successful call aborted the transaction")
	}
	refused := errSeam
	v.abortOnErr(&refused)
	if s := xaSettled(v); s != "" {
		t.Errorf("after a refusal: %s", s)
	}
	// Nothing staged, nothing bound: a repeated call is a no-op.
	v.abortOnErr(&refused)
	if v.failed != nil {
		t.Errorf("the volume failed: %v", v.failed)
	}
}

// Every other mutator also settles when it is refused between begin and commit:
// MkDir, Rename, Symlink and SetLabel are refused by a read fault at each point of
// their transaction, and none may leave its staged edits behind. A write fault
// would not do: a commit that fails discards its edits itself, so only a refusal
// before the commit is held by the deferred abortOnErr.
func TestRefusedMutatorsLeaveNothingStaged(t *testing.T) {
	base := xaBase(t, false)
	for _, c := range []struct {
		name string
		do   func(v *Volume) error
	}{
		{"MkDir", func(v *Volume) error { return v.MkDir("/newdir", 0o755) }},
		{"Rename", func(v *Volume) error { return v.Rename("/a", "/renamed") }},
		{"RenameAcross", func(v *Volume) error {
			if err := v.MkDir("/d", 0o755); err != nil {
				return err
			}
			return v.Rename("/a", "/d/a")
		}},
		{"Symlink", func(v *Volume) error { return v.Symlink("/a", "/link") }},
		{"SetLabel", func(v *Volume) error { return v.SetLabel("OTHER") }},
		{"Chmod", func(v *Volume) error { return v.Chmod("/a", 0o600) }},
		{"Chown", func(v *Volume) error { return v.Chown("/a", 1, 2) }},
		{"SetFinderInfo", func(v *Volume) error { return v.SetFinderInfo("/a", [finderInfoLen]byte{1}) }},
		{"Chtimes", func(v *Volume) error { return v.Chtimes("/a", timeNow(), timeNow()) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			refused := 0
			for n := int64(1); n <= 300; n++ {
				v, f := xaOpen(t, bytes.Clone(base))
				f.failRead = f.reads.Load() + n
				err := mutateNoPanic(func() error { return c.do(v) })
				hit := f.reads.Load() >= f.failRead
				f.failRead = 0
				if !hit {
					break
				}
				if err == nil {
					continue
				}
				refused++
				if s := xaSettled(v); s != "" {
					t.Fatalf("read fault %d: %s", n, s)
				}
			}
			if refused == 0 {
				t.Fatal("no read fault refused the mutation: the sweep checks nothing")
			}
		})
	}
}

// A rename on a catalog of several leaves touches nodes the first edit did not
// stage, so a read can be refused AFTER an edit is staged: the one place the
// rename's own abortOnErr is the only thing that settles the volume.
func TestRefusedRenameOnABigCatalogLeavesNothingStaged(t *testing.T) {
	base, err := Mkfs(8<<20, FormatConfig{Label: "XFORGE"})
	if err != nil {
		t.Fatal(err)
	}
	v0, f0 := xaOpen(t, base)
	for i := 0; i < 400; i++ {
		if err := v0.WriteFile(fmt.Sprintf("/file-with-a-long-enough-name-%04d", i), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	img := bytes.Clone(f0.img)
	for _, c := range []struct {
		name string
		do   func(v *Volume) error
	}{
		{"Rename", func(v *Volume) error { return v.Rename("/file-with-a-long-enough-name-0003", "/zz-renamed") }},
		{"SetLabel", func(v *Volume) error { return v.SetLabel("OTHER") }},
		{"SetFinderInfo", func(v *Volume) error {
			return v.SetFinderInfo("/file-with-a-long-enough-name-0003", [finderInfoLen]byte{1})
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			refused := 0
			for n := int64(1); n <= 2000; n++ {
				v, f := xaOpen(t, bytes.Clone(img))
				f.failRead = f.reads.Load() + n
				err := mutateNoPanic(func() error { return c.do(v) })
				hit := f.reads.Load() >= f.failRead
				f.failRead = 0
				if !hit {
					break
				}
				if err == nil {
					continue
				}
				refused++
				if s := xaSettled(v); s != "" {
					t.Fatalf("read fault %d: %s", n, s)
				}
			}
			if refused == 0 {
				t.Fatal("no read fault refused the mutation: the sweep checks nothing")
			}
		})
	}
}

// The same four, refused by a failing write: the commit settles itself.
func TestRefusedMutatorsLeaveNothingStagedOnAWriteFault(t *testing.T) {
	for _, c := range []struct {
		name string
		do   func(v *Volume) error
	}{
		{"MkDir", func(v *Volume) error { return v.MkDir("/newdir", 0o755) }},
		{"Rename", func(v *Volume) error { return v.Rename("/a", "/renamed") }},
		{"Symlink", func(v *Volume) error { return v.Symlink("/a", "/link") }},
		{"SetLabel", func(v *Volume) error { return v.SetLabel("OTHER") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			v, f := xaOpen(t, xaBase(t, false))
			// Fail the first write of the commit: the edits were staged by then.
			f.failWrite = f.writes.Load() + 1
			err := mutateNoPanic(func() error { return c.do(v) })
			f.failWrite = 0
			if err == nil {
				t.Fatal("this mutator did not reach a write")
			}
			if s := xaSettled(v); s != "" {
				t.Error(s)
			}
		})
	}
}

// D. Extents that no attribute may own: system files' overflow extents and the
// volume-header blocks.
func TestXattrOverlapsSpecialVolumeHeaderBlocks(t *testing.T) {
	v, _ := xaOpen(t, xaBase(t, false))
	for _, f := range []*forkData{&v.vh.AllocationFile, &v.vh.ExtentsFile, &v.vh.CatalogFile, &v.vh.AttributesFile, &v.vh.StartupFile} {
		for i := range f.Extents {
			f.Extents[i] = extentDescriptor{}
		}
	}
	bs := uint64(v.vh.BlockSize)
	head := uint32((1536 + bs - 1) / bs)
	tail := uint32((1024 + bs - 1) / bs)
	total := v.vh.TotalBlocks
	for _, c := range []struct {
		name string
		e    extentDescriptor
		want bool
	}{
		{"block 0", extentDescriptor{StartBlock: 0, BlockCount: 1}, true},
		{"last header block", extentDescriptor{StartBlock: head - 1, BlockCount: 1}, true},
		{"first block past the header", extentDescriptor{StartBlock: head, BlockCount: 1}, false},
		{"runs into the header", extentDescriptor{StartBlock: 0, BlockCount: head + 1}, true},
		{"last block", extentDescriptor{StartBlock: total - 1, BlockCount: 1}, true},
		{"first alternate header block", extentDescriptor{StartBlock: total - tail, BlockCount: 1}, true},
		{"just below the alternate header", extentDescriptor{StartBlock: total - tail - 1, BlockCount: 1}, false},
		{"runs into the alternate header", extentDescriptor{StartBlock: total - tail - 1, BlockCount: 2}, true},
	} {
		if got := v.overlapsSpecial(c.e); got != c.want {
			t.Errorf("%s: overlapsSpecial(%v) = %v, want %v", c.name, c.e, got, c.want)
		}
	}
}

// forkAttrWithExtent forges the fixture's fork attribute onto the extent
// (start, its own count) and returns the image and that extent.
func xaForkOn(t *testing.T, start func(count uint32, total uint32) uint32) ([]byte, extentDescriptor) {
	t.Helper()
	img := xaFixtureImage(t)
	g := xaGeometry(t, img)
	recs := g.leafRecords(t)
	for i := range recs {
		if binary.BigEndian.Uint32(recs[i].data[0:4]) != attrForkData {
			continue
		}
		count := binary.BigEndian.Uint32(recs[i].data[28:32])
		total := binary.BigEndian.Uint32(img[1024+0x2C:])
		s := start(count, total)
		binary.BigEndian.PutUint32(recs[i].data[24:28], s)
		return img, extentDescriptor{StartBlock: s, BlockCount: count}
	}
	t.Fatal("no fork record in the fixture")
	return nil, extentDescriptor{}
}

func TestXattrRemoveRefusesExtentsOverVolumeHeaderBlocks(t *testing.T) {
	for _, c := range []struct {
		name  string
		start func(count, total uint32) uint32
	}{
		{"start of the volume", func(_, _ uint32) uint32 { return 0 }},
		{"end of the volume", func(count, total uint32) uint32 { return total - count }},
	} {
		t.Run(c.name, func(t *testing.T) {
			img, _ := xaForkOn(t, c.start)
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

// A volume with no extents-overflow tree has no continuation extents to hit.
func TestXattrOverlapsReservedWithoutAnExtentsTree(t *testing.T) {
	img, e := xaForkOn(t, func(count, total uint32) uint32 { return total / 2 })
	v, _ := xaOpen(t, img)
	v.extentsTree = nil
	hit, err := mutateNoPanicBool(func() (bool, error) { return v.overlapsReserved(e) })
	if err != nil || hit {
		t.Fatalf("overlapsReserved without an extents tree = %v, %v, want false, nil", hit, err)
	}
}

func mutateNoPanicBool(f func() (bool, error)) (hit bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return f()
}

// A read that fails while the overflow records are consulted is the removal's
// error: it is not "no overlap", and the image stays as it was.
func TestXattrRemoveSurfacesAnOverflowReadFault(t *testing.T) {
	img, e := xaForkOn(t, func(count, total uint32) uint32 { return total / 2 })
	// The overflow tree's root points past the end of its fork: every lookup
	// fails to read a node.
	v, f := xaOpen(t, bytes.Clone(img))
	v.extentsTree.header.RootNode = 0x7fffffff
	if hit, err := v.overlapsReserved(e); err == nil || hit {
		t.Fatalf("overlapsReserved with an unreadable tree = %v, %v, want an error", hit, err)
	}
	before := bytes.Clone(f.img)
	if err := mutateNoPanic(func() error { return v.RemoveXattr("/f.txt", "user.big") }); err == nil {
		t.Fatal("RemoveXattr with an unreadable overflow tree returned nil")
	}
	if !bytes.Equal(before, f.img) {
		t.Error("a refused RemoveXattr changed the image")
	}
}

// A system file's continuation extents live in the extents-overflow tree: an
// attribute extent over one of them must not be freed.
func TestXattrRemoveRefusesExtentsOverSystemOverflowExtents(t *testing.T) {
	for _, id := range systemFileIDs {
		t.Run(string(rune('0'+id)), func(t *testing.T) {
			// A free spot for the fork attribute: right after everything allocated.
			img, e := xaForkOn(t, func(count, total uint32) uint32 { return total / 2 })
			v, f := xaOpen(t, img)
			// Control: with no overflow record the removal goes through.
			ctl, _ := xaOpen(t, bytes.Clone(img))
			if err := mutateNoPanic(func() error { return ctl.RemoveXattr("/f.txt", "user.big") }); err != nil {
				t.Fatalf("control removal: %v", err)
			}
			tx, err := v.begin()
			if err != nil {
				t.Fatal(err)
			}
			// The system file's overflow run overlaps the attribute's by one block.
			run := extentDescriptor{StartBlock: e.StartBlock + e.BlockCount - 1, BlockCount: 3}
			if err := tx.ew.insertExtentRecords(id, forkTypeData, 8, []extentDescriptor{run}); err != nil {
				t.Fatal(err)
			}
			if err := tx.commit(); err != nil {
				t.Fatal(err)
			}
			before := bytes.Clone(f.img)
			err = mutateNoPanic(func() error { return v.RemoveXattr("/f.txt", "user.big") })
			if !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), "overlaps a system file") {
				t.Fatalf("RemoveXattr = %v, want ErrCorrupt (overlaps a system file)", err)
			}
			if !bytes.Equal(before, f.img) {
				t.Error("a refused removal changed the image")
			}
			// A run that only touches the attribute's extent does not refuse.
			if hit, err := v.overlapsReserved(extentDescriptor{StartBlock: run.StartBlock + run.BlockCount, BlockCount: 2}); err != nil || hit {
				t.Errorf("the block after the run: %v, %v", hit, err)
			}
			if hit, err := v.overlapsReserved(extentDescriptor{StartBlock: run.StartBlock - 2, BlockCount: 2}); err != nil || hit {
				t.Errorf("the blocks before the run: %v, %v", hit, err)
			}
		})
	}
}

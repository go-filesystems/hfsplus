// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

package hfsplus

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
)

// labelImage formats a one-leaf volume and returns it with the image offset of
// that leaf and the catalog node size.
func labelImage(t *testing.T) (img []byte, leafOff int64, nodeSize int) {
	t.Helper()
	img, err := Mkfs(4<<20, FormatConfig{Label: "ROOT"})
	if err != nil {
		t.Fatal(err)
	}
	v, err := Open(bytes.NewReader(img), int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	ct := v.catalogTree
	leaf := ct.header.FirstLeaf
	if leaf == 0 || ct.header.LastLeaf != leaf {
		t.Fatalf("the catalog has leaves %d..%d, want a single one", leaf, ct.header.LastLeaf)
	}
	nodeSize = int(ct.header.NodeSize)
	leafOff = int64(ct.f.extents[0].StartBlock)*int64(v.vh.BlockSize) + int64(leaf)*int64(nodeSize)
	return img, leafOff, nodeSize
}

// catalogStart is the image offset of the catalog file's first extent.
func catalogStart(t *testing.T, img []byte) int64 {
	t.Helper()
	v, err := Open(bytes.NewReader(img), int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	return int64(v.catalogTree.f.extents[0].StartBlock) * int64(v.vh.BlockSize)
}

// recordOffsets reads the offset table at the end of the node at off.
func recordOffsets(img []byte, off int64, nodeSize int) []int64 {
	n := int(binary.BigEndian.Uint16(img[off+10:]))
	out := make([]int64, n)
	for i := range n {
		out[i] = off + int64(binary.BigEndian.Uint16(img[off+int64(nodeSize)-2*int64(i+1):]))
	}
	return out
}

// Issue #92: Label dropped the leaf walk's error, so a catalog whose leaf chain
// cycles read as "no label". Every key of the only leaf is made unparseable
// (so the walk reaches FLink) and FLink points back at the leaf.
func TestLabelErrReportsACyclicLeafChain(t *testing.T) {
	img, off, ns := labelImage(t)
	for _, r := range recordOffsets(img, off, ns) {
		binary.BigEndian.PutUint16(img[r:], 0xFFFF) // keyLength past the node
	}
	leaf := uint32((off - catalogStart(t, img)) / int64(ns))
	binary.BigEndian.PutUint32(img[off:], leaf) // FLink -> itself
	v, err := Open(bytes.NewReader(img), int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	label, err := v.LabelErr()
	if !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), "cycles") {
		t.Errorf("LabelErr over a self-linked leaf = %q, %v; want ErrCorrupt naming the cycle", label, err)
	}
	if got := v.Label(); got != "" {
		t.Errorf("Label() = %q, want \"\"", got)
	}
}

// A catalog with no root folder record (parent=1) is an error, not an empty
// label, and SetLabel refuses it instead of renaming nothing.
func TestLabelErrReportsAMissingRootRecord(t *testing.T) {
	img, off, ns := labelImage(t)
	// The root folder record sorts first: keyLength(2) then parentID(4).
	r := recordOffsets(img, off, ns)[0]
	if got := binary.BigEndian.Uint32(img[r+2:]); got != cnidRootParent {
		t.Fatalf("first record has parent %d, want the root folder record (%d)", got, cnidRootParent)
	}
	binary.BigEndian.PutUint32(img[r+2:], 0)
	v, err := Open(bytes.NewReader(img), int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	if label, err := v.LabelErr(); !errors.Is(err, errRootMissing) {
		t.Errorf("LabelErr = %q, %v; want errRootMissing", label, err)
	}
	w, err := OpenWritableAt(&faultRW{img: bytes.Clone(img)}, int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.SetLabel("NEW"); !errors.Is(err, errRootMissing) {
		t.Errorf("SetLabel on a catalog without a root record = %v, want errRootMissing", err)
	}
}

// FinderInfo of the root is keyed by the label, so a catalog without a root
// record is refused with that reason, not answered "not found".
func TestFinderInfoOfTheRootReportsAMissingRootRecord(t *testing.T) {
	img, off, ns := labelImage(t)
	binary.BigEndian.PutUint32(img[recordOffsets(img, off, ns)[0]+2:], 0)
	v, err := Open(bytes.NewReader(img), int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.FinderInfo("/"); !errors.Is(err, errRootMissing) {
		t.Errorf("FinderInfo(\"/\") without a root record = %v, want errRootMissing", err)
	}
}

// Keys are sorted, so the walk stops at the first parent above the root's: a
// parent=1 record misplaced after it is not the label.
func TestLabelErrStopsPastTheRootParent(t *testing.T) {
	img, err := Mkfs(4<<20, FormatConfig{Label: "ROOT"})
	if err != nil {
		t.Fatal(err)
	}
	w, err := OpenWritableAt(&faultRW{img: img}, int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.WriteFile("/f", []byte("abc"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	v, err := Open(bytes.NewReader(img), int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	ct := v.catalogTree
	if ct.header.FirstLeaf != ct.header.LastLeaf {
		t.Fatalf("the catalog has leaves %d..%d, want a single one", ct.header.FirstLeaf, ct.header.LastLeaf)
	}
	ns := int(ct.header.NodeSize)
	off := int64(ct.f.extents[0].StartBlock)*int64(v.vh.BlockSize) + int64(ct.header.FirstLeaf)*int64(ns)
	rs := recordOffsets(img, off, ns)
	parents := make([]uint32, len(rs))
	for i, r := range rs {
		parents[i] = binary.BigEndian.Uint32(img[r+2:])
	}
	// Want: the root record, then a parent above it, then a later record to move.
	if len(rs) < 3 || parents[0] != cnidRootParent || parents[1] <= cnidRootParent {
		t.Fatalf("record parents %v, want [1, >1, ...]", parents)
	}
	binary.BigEndian.PutUint32(img[rs[0]+2:], 0)
	binary.BigEndian.PutUint32(img[rs[len(rs)-1]+2:], cnidRootParent)
	v, err = Open(bytes.NewReader(img), int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	if label, err := v.LabelErr(); !errors.Is(err, errRootMissing) {
		t.Errorf("LabelErr = %q, %v; want errRootMissing at the first parent above the root's", label, err)
	}
}

// An allocation bitmap whose size exceeds its extents is refused by the count,
// which never runs over an allocator it could not build.
func TestReconcileFreeBlocksRefusesAnOversizedBitmap(t *testing.T) {
	img, err := Mkfs(4<<20, FormatConfig{Label: "BM"})
	if err != nil {
		t.Fatal(err)
	}
	w, err := OpenWritableAt(&faultRW{img: img}, int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	ext := w.vh.AllocationFile.TotalBlocks
	w.vh.AllocationFile.LogicalSize = uint64(ext)*uint64(w.vh.BlockSize) + 1
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("reconcileFreeBlocks over an oversized bitmap panicked: %v", r)
		}
	}()
	if err := w.reconcileFreeBlocks(); !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), "allocation bitmap claims") {
		t.Errorf("reconcileFreeBlocks = %v, want ErrCorrupt from the allocator", err)
	}
}

// The valid case is untouched.
func TestLabelErrReadsAValidVolume(t *testing.T) {
	img, _, _ := labelImage(t)
	v, err := Open(bytes.NewReader(img), int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	if label, err := v.LabelErr(); label != "ROOT" || err != nil {
		t.Errorf("LabelErr = %q, %v; want \"ROOT\", nil", label, err)
	}
}

// Issue #92: when the allocation bitmap could not be counted, the header's
// FreeBlocks was trusted, and a crafted header raised the Truncate space bound.
// Here the bitmap is shorter than TotalBlocks bits and the header claims every
// block free: the bound must come from neither.
func TestTruncateRefusesABitmapThatCannotBeCounted(t *testing.T) {
	img, err := Mkfs(4<<20, FormatConfig{Label: "BM"})
	if err != nil {
		t.Fatal(err)
	}
	w, err := OpenWritableAt(&faultRW{img: img}, int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.WriteFile("/f", []byte("abc"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	const vhOff = 1024
	total := binary.BigEndian.Uint32(img[vhOff+0x2C:])
	binary.BigEndian.PutUint32(img[vhOff+0x30:], total) // FreeBlocks = TotalBlocks
	binary.BigEndian.PutUint64(img[vhOff+0x70:], 1)     // allocation file: 1 byte
	rw := &faultRW{img: bytes.Clone(img)}
	v, err := OpenWritableAt(rw, int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	bs := int64(v.vh.BlockSize)
	size := int64(total-1) * bs
	err = v.Truncate("/f", size)
	if !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), "allocation bitmap holds") {
		t.Errorf("Truncate to %d bytes over an uncountable bitmap = %v; want ErrCorrupt from the bitmap count", size, err)
	}
	if err := v.WriteFile("/g", []byte("x"), 0o644); !errors.Is(err, ErrCorrupt) {
		t.Errorf("WriteFile over an uncountable bitmap = %v, want ErrCorrupt", err)
	}
	if !bytes.Equal(rw.img, img) {
		t.Error("a refused mutation wrote to the image")
	}
}

// Every read LabelErr makes can fail — the descent to the first leaf and the
// leaf read of the walk — and LabelErr then returns that read error, never
// errRootMissing: an I/O fault is not a corrupt catalog. The cache is off so
// each read reaches the store.
func TestLabelErrReturnsEveryReadError(t *testing.T) {
	img, err := Mkfs(4<<20, FormatConfig{Label: "RDLBL"})
	if err != nil {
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
	v, rw := open(0)
	base := rw.reads.Load()
	if label, err := v.LabelErr(); err != nil || label != "RDLBL" {
		t.Fatalf("the unfaulted LabelErr = %q, %v", label, err)
	}
	total := rw.reads.Load() - base
	if total < 2 {
		t.Fatalf("LabelErr made %d reads; the descent and the walk must each read", total)
	}
	for n := int64(1); n <= total; n++ {
		v, _ := open(n)
		label, panicked, err := labelErrRecovering(v)
		if panicked != nil {
			t.Errorf("read %d of %d fails: LabelErr panicked (%v); want the injected error", n, total, panicked)
			continue
		}
		if !errors.Is(err, errInjectedIO) || errors.Is(err, ErrCorrupt) {
			t.Errorf("read %d of %d fails: LabelErr = %q, %v; want the injected error alone", n, total, label, err)
		}
	}
}

// labelErrRecovering calls LabelErr and turns a panic into a value, so that a
// guard whose removal crashes is held by an assertion rather than by the crash.
func labelErrRecovering(v *Volume) (label string, panicked any, err error) {
	defer func() { panicked = recover() }()
	label, err = v.LabelErr()
	return label, nil, err
}

// A read error while counting is returned, the header's count is not, and the
// failure is not latched: the next call reads the bitmap again.
func TestFreeBlocksReturnsAReadErrorAndRetries(t *testing.T) {
	img, err := Mkfs(4<<20, FormatConfig{Label: "RD"})
	if err != nil {
		t.Fatal(err)
	}
	rw := &faultRW{img: img}
	v, err := OpenWritableAt(rw, int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	want := v.vh.FreeBlocks
	v.vh.FreeBlocks = v.vh.TotalBlocks // a header claiming every block free
	v.reconciled = false
	rw.failRead = rw.reads.Load() + 1 // the first read is the bitmap's
	if n, err := v.freeBlocks(); !errors.Is(err, errInjectedIO) || n != 0 {
		t.Errorf("freeBlocks with a failing bitmap read = %d, %v; want 0 and the read error", n, err)
	}
	if n, err := v.freeBlocks(); err != nil || n != want {
		t.Errorf("freeBlocks after the fault = %d, %v; want %d from the bitmap", n, err, want)
	}
}

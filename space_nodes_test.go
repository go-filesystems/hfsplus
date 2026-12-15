// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

package hfsplus

import (
	"bytes"
	"errors"
	"fmt"
	"testing"
)

// edgeOfCatalogGrowth returns a volume, a file name and the volume's free-block
// count such that creating that file splits a catalog leaf of a tree with no free
// node, so the insert grows the catalog by a clump of blocks. The state is found
// by creating empty files until one of them grows the catalog, then reopening
// the image as it was just before that file.
func edgeOfCatalogGrowth(t *testing.T) (*Volume, string, uint32) {
	t.Helper()
	img, err := Mkfs(2<<20, FormatConfig{Label: "N"})
	if err != nil {
		t.Fatal(err)
	}
	v, err := OpenWritable(img, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.WriteFile("/t", []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4000; i++ {
		name := fmt.Sprintf("/file-with-a-fairly-long-name-%04d", i)
		snap := bytes.Clone(v.Bytes())
		freeBefore, err := v.freeBlocks()
		if err != nil {
			t.Fatal(err)
		}
		if err := v.WriteFile(name, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if freeAfter, _ := v.freeBlocks(); freeAfter < freeBefore {
			_ = v.Close()
			v2, err := OpenWritable(snap, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = v2.Close() })
			return v2, name, freeBefore
		}
	}
	t.Fatal("the catalog never grew")
	return nil, "", 0
}

// Issue #88: free blocks that fit the data exactly but not the catalog growth
// the insert needs are refused up front, with the image untouched.
func TestWriteFileRefusesWhenNodeGrowthDoesNotFit(t *testing.T) {
	v, name, free := edgeOfCatalogGrowth(t)
	bs := int(v.vh.BlockSize)
	before := bytes.Clone(v.Bytes())
	err := v.WriteFile(name, ones(int(free)*bs), 0o644)
	if !errors.Is(err, ErrNoSpace) {
		t.Fatalf("WriteFile(data = all %d free blocks, catalog split pending): err = %v, want ErrNoSpace", free, err)
	}
	if !bytes.Equal(before, v.Bytes()) {
		t.Fatal("the refused write changed the image")
	}
	if _, err := v.ReadFile(name); err == nil {
		t.Fatalf("%s exists after the refusal", name)
	}
	// The bound is a boundary, not a flat refusal: a file one block over the
	// largest size it admits is refused, the largest one succeeds. The catalog
	// (depth 3, no free node) may take two clumps of 8 blocks and the extents
	// tree one more for the fork spill: 24 blocks.
	fit := largestAdmitted(t, v, free, 2)
	if fit >= free || free-fit > 32 {
		t.Fatalf("largest admitted file is %d of %d free blocks; want a margin of a few clumps", fit, free)
	}
	if err := v.WriteFile(name, ones(int(fit+1)*bs), 0o644); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("one block over the bound: err = %v, want ErrNoSpace", err)
	}
	if !bytes.Equal(before, v.Bytes()) {
		t.Fatal("the write one block over the bound changed the image")
	}
	if err := v.WriteFile(name, ones(int(fit)*bs), 0o644); err != nil {
		t.Fatalf("WriteFile of the largest admitted size (%d blocks): %v", fit, err)
	}
	if got, err := v.ReadFile(name); err != nil || len(got) != int(fit)*bs {
		t.Fatalf("ReadFile = %d bytes, %v", len(got), err)
	}
}

// A volume with free catalog nodes is not charged a clump: the common case is
// not refused for growth it does not need.
func TestWriteFileWithFreeNodesNeedsNoClump(t *testing.T) {
	v := openMem(t, 2<<20, FormatConfig{Label: "N"})
	defer v.Close()
	free, err := v.freeBlocks()
	if err != nil {
		t.Fatal(err)
	}
	if err := v.WriteFile("/all", make([]byte, int(free)*int(v.vh.BlockSize)), 0o644); err != nil {
		t.Fatalf("data = all free blocks with free catalog nodes: %v", err)
	}
}

// An overwrite or Truncate replaces its two catalog records, so it is not charged
// catalog growth: at the edge where a new file is refused, replacing /t with all
// the free blocks is not.
func TestOverwriteIsNotChargedCatalogGrowth(t *testing.T) {
	v, _, free := edgeOfCatalogGrowth(t)
	if err := v.Truncate("/t", int64(free)*int64(v.vh.BlockSize)); err != nil {
		t.Fatalf("Truncate of /t to all %d free blocks: %v", free, err)
	}
	if got, err := v.ReadFile("/t"); err != nil || len(got) != int(free)*int(v.vh.BlockSize) {
		t.Fatalf("ReadFile(/t) = %d bytes, %v", len(got), err)
	}
}

// freeRuns counts maximal free runs: a file kept between two deletions splits
// the free space in one more, and the limit caps the count.
func TestFreeRunsCountsFragments(t *testing.T) {
	v := openMem(t, 2<<20, FormatConfig{Label: "N"})
	defer v.Close()
	count := func(limit uint32) uint32 {
		tx, err := v.begin()
		if err != nil {
			t.Fatal(err)
		}
		defer v.abort()
		return tx.alc.freeRuns(limit)
	}
	before := count(100)
	if before != 1 {
		t.Fatalf("fresh volume: %d free runs, want 1", before)
	}
	for _, n := range []string{"/a", "/b", "/c"} {
		if err := v.WriteFile(n, make([]byte, 3*4096), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := v.DeleteFile("/a"); err != nil {
		t.Fatal(err)
	}
	if got := count(100); got != 2 {
		t.Errorf("after removing the first of three files: %d free runs, want 2", got)
	}
	if got := count(1); got != 1 {
		t.Errorf("limit 1: got %d runs", got)
	}
}

// A whole used byte right after a free run, on a byte boundary, still ends that
// run: the free blocks after it are a second one.
func TestFreeRunsEndsAtAWholeUsedByte(t *testing.T) {
	v := openMem(t, 2<<20, FormatConfig{Label: "N"})
	defer v.Close()
	tx, err := v.begin()
	if err != nil {
		t.Fatal(err)
	}
	defer v.abort()
	first := uint32(0)
	for tx.alc.test(first) {
		first++
	}
	base := (first+7)/8*8 + 8 // at least eight free blocks precede it
	for n := base; n < base+8; n++ {
		tx.alc.set(n)
	}
	if got := tx.alc.freeRuns(100); got != 2 {
		t.Errorf("free runs around a used byte at block %d = %d, want 2", base, got)
	}
}

// largestAdmitted returns the most data blocks roomFor admits for one file with
// the given number of catalog inserts.
func largestAdmitted(t *testing.T, v *Volume, free, inserts uint32) uint32 {
	t.Helper()
	tx, err := v.begin()
	if err != nil {
		t.Fatal(err)
	}
	defer v.abort()
	for n := free; ; n-- {
		if tx.roomFor(n, inserts) == nil {
			return n
		}
		if n == 0 {
			t.Fatal("roomFor admits nothing")
		}
	}
}

// The bound's arithmetic, pinned so a changed constant is noticed.
func TestSpaceBoundArithmetic(t *testing.T) {
	if got := btreeInsertNodes(0); got != 1 {
		t.Errorf("btreeInsertNodes(0) = %d, want 1", got)
	}
	if got := btreeInsertNodes(3); got != 4 {
		t.Errorf("btreeInsertNodes(3) = %d, want 4", got)
	}
	bw := &btreeWriter{nodeSize: 4096, bs: 4096}
	if b, u := growForkClump(bw); b != 8 || u != 7 {
		t.Errorf("growForkClump(4096/4096) = %d, %d, want 8, 7", b, u)
	}
	bw = &btreeWriter{nodeSize: 8192, bs: 512}
	if b, u := growForkClump(bw); b != 128 || u != 7 {
		t.Errorf("growForkClump(8192/512) = %d, %d, want 128, 7", b, u)
	}
	bw = &btreeWriter{nodeSize: 512, bs: 65536}
	if b, u := growForkClump(bw); b != 1 || u != 127 {
		t.Errorf("growForkClump(512/65536) = %d, %d, want 1, 127", b, u)
	}
	for _, c := range []struct{ need, free, per, want uint32 }{
		{4, 4, 7, 0}, {4, 5, 7, 0}, {5, 4, 7, 1}, {11, 4, 7, 1}, {12, 4, 7, 2}, {3, 0, 1, 3},
	} {
		if got := growsFor(c.need, c.free, c.per); got != c.want {
			t.Errorf("growsFor(%d,%d,%d) = %d, want %d", c.need, c.free, c.per, got, c.want)
		}
	}
}

// ones returns n bytes of 0xAB: zeros would not show in an image whose free
// blocks are already zero when a refused write had stored them.
func ones(n int) []byte { return bytes.Repeat([]byte{0xAB}, n) }

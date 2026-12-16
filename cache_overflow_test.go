// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

package hfsplus

import (
	"bytes"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
)

// cache_overflow_test.go covers the read-cache path (OpenFileWritable ->
// OpenWritableAt, cacheOn, hfsplus.go) together with extents-overflow B-tree
// growth. Every other overflow test runs over an in-memory image, where there is
// no read cache; since #108 the darwin fsck test builds in memory too (Refs #108).
//
// Apple TN1150, "Extents Overflow File": the fifth and later extents of a fork
// live in a B-tree keyed by (forkType, fileID, startBlock), "each record holds
// eight extents"; and "B-Trees": a full leaf splits and the tree gains an index
// node. A fork of hundreds of single-block extents therefore needs dozens of
// records, enough to split the first leaf of the tree.

// overflowLeaves walks the extents-overflow leaf chain and returns every record
// key in leaf order, with the number of leaves and the depth of the root.
func overflowLeaves(t *testing.T, v *Volume) (keys []extentsKey, recs [][]byte, leaves int) {
	t.Helper()
	bt := v.extentsTree
	for n := bt.header.FirstLeaf; n != 0; {
		nd, err := bt.readNode(n)
		if err != nil {
			t.Fatalf("overflow leaf %d: %v", n, err)
		}
		leaves++
		for _, r := range nd.records {
			k, ok := extentsKeyOfRecord(r)
			if !ok {
				t.Fatalf("overflow leaf %d: undecodable record", n)
			}
			keys = append(keys, k)
			recs = append(recs, r)
		}
		n = nd.desc.FLink
	}
	return keys, recs, leaves
}

// checkOverflowChain checks the overflow records of (fileID, data fork): in
// leaf order the keys ascend, the startBlock of each record is the sum of the
// blocks before it, and the extents of all records plus the inline ones cover
// exactly want blocks.
func checkOverflowChain(t *testing.T, v *Volume, fileID uint32, inline forkData, want uint32) int {
	t.Helper()
	keys, recs, _ := overflowLeaves(t, v)
	for i := 1; i < len(keys); i++ {
		if compareExtentsKey(keys[i-1], keys[i]) >= 0 {
			t.Fatalf("overflow keys out of order at %d: %+v then %+v", i, keys[i-1], keys[i])
		}
	}
	next := uint32(0)
	for _, e := range inline.Extents {
		next += e.BlockCount
	}
	n := 0
	for i, k := range keys {
		if k.fileID != fileID || k.forkType != forkTypeData {
			continue
		}
		if k.startBlock != next {
			t.Fatalf("overflow record %d of file %d keyed at block %d, want %d", n, fileID, k.startBlock, next)
		}
		data, ok := recordData(recs[i])
		if !ok {
			t.Fatalf("overflow record %d: no data", n)
		}
		for j := 0; j+8 <= len(data); j += 8 {
			c := uint32(data[j+4])<<24 | uint32(data[j+5])<<16 | uint32(data[j+6])<<8 | uint32(data[j+7])
			next += c
		}
		n++
	}
	if next != want {
		t.Fatalf("file %d: inline+overflow extents cover %d blocks, want %d", fileID, next, want)
	}
	return n
}

func TestCachedOverflowTreeGrowth(t *testing.T) {
	// Fragmented free space is built in memory (a durable commit per spacer
	// write is what made the file-backed build take minutes, #108); the image
	// is then written to a file and everything after runs through the cache.
	mem := openMem(t, 16<<20, FormatConfig{Label: "CACHEOVF"})
	holes := fragmentFreeSpace(t, mem, int(mem.vh.TotalBlocks)+10)
	bs := int(mem.vh.BlockSize)
	if holes < 800 { // A and B need 720 single-block holes, plus tree nodes
		t.Fatalf("fragmentation produced only %d holes", holes)
	}
	if err := mem.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "cacheovf.img")
	if err := os.WriteFile(p, mem.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	v, err := OpenFileWritable(p)
	if err != nil {
		t.Fatalf("OpenFileWritable: %v", err)
	}
	if !v.cacheOn {
		t.Fatal("file-backed volume has no read cache: the test would not cover that path")
	}

	// A: 300 single-block extents (~37 overflow records: one leaf).
	// B: 420 more, so the tree holds ~90 records and its first leaf must split.
	rng := rand.New(rand.NewSource(7))
	mk := func(blocks int) []byte {
		b := make([]byte, blocks*bs)
		rng.Read(b)
		return b
	}
	dataA, dataB := mk(300), mk(420)
	if err := v.WriteFile("/a.bin", dataA, 0o644); err != nil {
		t.Fatalf("write a: %v", err)
	}
	// Read A back through the cache: its pages are now cached.
	if got, err := v.ReadFile("/a.bin"); err != nil || !bytes.Equal(got, dataA) {
		t.Fatalf("read a (cached): err=%v equal=%v", err, bytes.Equal(got, dataA))
	}
	if err := v.WriteFile("/b.bin", dataB, 0o644); err != nil {
		t.Fatalf("write b: %v", err)
	}
	_, _, leaves := overflowLeaves(t, v)
	if leaves < 2 || v.extentsTree.header.RootNode == v.extentsTree.header.FirstLeaf {
		t.Fatalf("overflow tree did not split: %d leaves, root %d, first leaf %d",
			leaves, v.extentsTree.header.RootNode, v.extentsTree.header.FirstLeaf)
	}
	// Delete A and write C into the blocks A held: a cache that kept A's pages
	// would hand them back for C.
	if err := v.DeleteFile("/a.bin"); err != nil {
		t.Fatalf("delete a: %v", err)
	}
	dataC := mk(300)
	if err := v.WriteFile("/c.bin", dataC, 0o644); err != nil {
		t.Fatalf("write c: %v", err)
	}
	want := map[string][]byte{"/b.bin": dataB, "/c.bin": dataC}
	for name, data := range want {
		if got, err := v.ReadFile(name); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("read %s through the cache: err=%v equal=%v", name, err, bytes.Equal(got, data))
		}
	}
	if err := v.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen from the file: what Close left behind is all there is.
	r, err := OpenFile(p)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer r.Close()
	if _, err := r.ReadFile("/a.bin"); err == nil {
		t.Fatal("deleted /a.bin is still there after reopen")
	}
	total := 0
	for name, data := range want {
		got, err := r.ReadFile(name)
		if err != nil {
			t.Fatalf("reopen read %s: %v", name, err)
		}
		if !bytes.Equal(got, data) {
			t.Fatalf("reopen: %s differs (%d vs %d bytes)", name, len(got), len(data))
		}
		rec, err := r.lookupPath(name)
		if err != nil {
			t.Fatal(err)
		}
		f := rec.rec.file
		exts, err := r.resolveForkExtents(f.fileID, forkTypeData, f.dataFork)
		if err != nil {
			t.Fatal(err)
		}
		if len(exts) <= numInlineExtents {
			t.Fatalf("%s: %d extents, overflow tree not used", name, len(exts))
		}
		total += checkOverflowChain(t, r, f.fileID, f.dataFork, uint32(len(data)/bs))
	}
	// Nothing of A may remain in the tree: apart from the records of the volume's
	// own files (the catalog fork spills too; TN1150 reserves CNIDs below 16 for
	// them), B and C hold every record.
	keys, _, leaves := overflowLeaves(t, r)
	user := 0
	for _, k := range keys {
		if k.fileID >= 16 {
			user++
		}
	}
	if user != total {
		t.Fatalf("overflow tree holds %d user records, B and C account for %d (stale records of the deleted file?)", user, total)
	}
	t.Logf("overflow tree: %d records in %d leaves", len(keys), leaves)
	fsckImage(t, p)
}

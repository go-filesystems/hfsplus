// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

package hfsplus

import (
	"bytes"
	"encoding/binary"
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
// Apple TN1150, "Extents Overflow File": "If there are more than eight extents
// in a fork, the remaining extents are stored in the extents overflow file."
// "Extents Overflow File Key": "Two HFSPlusExtentKey structures are compared by
// comparing their fields in the following order: fileID, forkType, startBlock."
// "Extents Overflow File Data": "So the number of extent records for a fork is
// ((number of extents - 8 + 7) / 8)." Journal, "Background": "A leaf node may
// not have enough room for a new record, so it may have to be split." A fork of
// hundreds of single-block extents therefore needs dozens of records, enough to
// split the first leaf of the tree.
//
// The test runs three ways: no journal, and a journaled volume at Strict and at
// Lazy durability (the journal is added to the fragmented image by addJournal).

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

// checkLeafChain checks the sibling links of a B-tree against its index: the
// leaves reached from the root in key order are the leaves reached from
// FirstLeaf by fLink, every bLink names the previous leaf (0 for the first),
// and LastLeaf is the last one. It returns the number of leaves.
func checkLeafChain(t *testing.T, bt *btree) int {
	t.Helper()
	var order []uint32
	var walk func(n uint32, depth int)
	walk = func(n uint32, depth int) {
		if depth > 16 {
			t.Fatalf("index loop at node %d", n)
		}
		nd, err := bt.readNode(n)
		if err != nil {
			t.Fatalf("node %d: %v", n, err)
		}
		if nd.desc.Kind == kindLeafNode {
			order = append(order, n)
			return
		}
		for _, r := range nd.records {
			d, ok := recordData(r)
			if !ok || len(d) < 4 {
				t.Fatalf("index node %d: bad record", n)
			}
			walk(uint32(d[0])<<24|uint32(d[1])<<16|uint32(d[2])<<8|uint32(d[3]), depth+1)
		}
	}
	walk(bt.header.RootNode, 0)
	prev := uint32(0)
	for i, n := range order {
		nd, err := bt.readNode(n)
		if err != nil {
			t.Fatalf("leaf %d: %v", n, err)
		}
		if nd.desc.BLink != prev {
			t.Fatalf("leaf %d (#%d in index order): bLink %d, want %d", n, i, nd.desc.BLink, prev)
		}
		next := uint32(0)
		if i+1 < len(order) {
			next = order[i+1]
		}
		if nd.desc.FLink != next {
			t.Fatalf("leaf %d (#%d in index order): fLink %d, want %d", n, i, nd.desc.FLink, next)
		}
		prev = n
	}
	if len(order) == 0 || bt.header.FirstLeaf != order[0] || bt.header.LastLeaf != prev {
		t.Fatalf("header first/last leaf %d/%d, index order %v", bt.header.FirstLeaf, bt.header.LastLeaf, order)
	}
	return len(order)
}

// probeCacheCoherence caches the first block of name (a read), overwrites it
// through putAt, the single write funnel of the volume, and reads it again: with
// no commit in between, only putAt's own drop of the read cache can make the
// new bytes visible. The block is then put back. putAt is what a journaled
// volume uses for in-place data, ring and header writes, so a journaled volume
// needs the probe too: its commits end in commitDone, which hides a missing drop
// from every read that follows a whole operation.
func probeCacheCoherence(t *testing.T, v *Volume, name string, orig []byte) {
	t.Helper()
	rec, err := v.lookupPath(name)
	if err != nil {
		t.Fatal(err)
	}
	f := rec.rec.file
	exts, err := v.resolveForkExtents(f.fileID, forkTypeData, f.dataFork)
	if err != nil || len(exts) == 0 {
		t.Fatalf("extents of %s: %v", name, err)
	}
	off := int64(exts[0].StartBlock) * int64(v.vh.BlockSize)
	read := func() []byte {
		b := make([]byte, 64)
		if n, err := v.readUnder(b, off); n != len(b) {
			t.Fatalf("readUnder: %d bytes, %v", n, err)
		}
		return b
	}
	if !bytes.Equal(read(), orig[:64]) { // fills the cache page
		t.Fatal("probe: block does not hold the file's first bytes")
	}
	flipped := bytes.Clone(orig[:64])
	for i := range flipped {
		flipped[i] ^= 0xFF
	}
	if err := v.putAt(flipped, off); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(read(), flipped) {
		t.Fatal("a read after putAt returned the cached bytes: putAt must drop the read cache")
	}
	if err := v.putAt(orig[:64], off); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(read(), orig[:64]) {
		t.Fatal("a read after the restoring putAt returned stale bytes")
	}
}

type cacheMode int

const (
	modeDirect cacheMode = iota // no journal
	modeStrict                  // journaled volume, DurabilityStrict
	modeLazy                    // journaled volume, DurabilityLazy
)

func TestCachedOverflowTreeGrowth(t *testing.T) {
	for _, m := range []struct {
		name string
		mode cacheMode
	}{{"direct", modeDirect}, {"journal-strict", modeStrict}, {"journal-lazy", modeLazy}} {
		t.Run(m.name, func(t *testing.T) { cachedOverflowTreeGrowth(t, m.mode) })
	}
}

func cachedOverflowTreeGrowth(t *testing.T, mode cacheMode) {
	// Fragmented free space is built in memory (a durable commit per spacer
	// write is what made the file-backed build take minutes, #108); the image
	// is then written to a file and everything after runs through the cache.
	// A journaled variant leaves the last 600 blocks free for the journal.
	mem := openMem(t, 16<<20, FormatConfig{Label: "CACHEOVF"})
	spacers := int(mem.vh.TotalBlocks) + 10
	if mode != modeDirect {
		spacers = int(mem.vh.TotalBlocks) - 600
	}
	holes := fragmentFreeSpace(t, mem, spacers)
	bs := int(mem.vh.BlockSize)
	if holes < 800 { // A and B need 720 single-block holes, plus tree nodes
		t.Fatalf("fragmentation produced only %d holes", holes)
	}
	if err := mem.Close(); err != nil {
		t.Fatal(err)
	}
	img := mem.Bytes()
	if mode != modeDirect {
		const jsize = 0x80000
		h := buildJournalHeader(binary.LittleEndian, 0x4400, 0x4400, jsize, false)
		binary.LittleEndian.PutUint32(h[32:], 0x2000)
		binary.LittleEndian.PutUint32(h[44:], 1000)
		resignJournalHeader(h)
		addJournal(t, img, kJIJournalInFSMask, h, jsize)
	}
	p := filepath.Join(t.TempDir(), "cacheovf.img")
	if err := os.WriteFile(p, img, 0o644); err != nil {
		t.Fatal(err)
	}

	v, err := OpenFileWritable(p)
	if err != nil {
		t.Fatalf("OpenFileWritable: %v", err)
	}
	if !v.cacheOn {
		t.Fatal("file-backed volume has no read cache: the test would not cover that path")
	}
	if mode == modeLazy {
		if err := v.SetDurability(DurabilityLazy); err != nil {
			t.Fatal(err)
		}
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
	if mode != modeDirect && v.JournalWritesReason() != nil {
		t.Fatalf("volume is not written through its journal: %v", v.JournalWritesReason())
	}
	// Read A back through the cache: its pages are now cached.
	if got, err := v.ReadFile("/a.bin"); err != nil || !bytes.Equal(got, dataA) {
		t.Fatalf("read a (cached): err=%v equal=%v", err, bytes.Equal(got, dataA))
	}
	probeCacheCoherence(t, v, "/a.bin", dataA[:bs])
	if err := v.WriteFile("/b.bin", dataB, 0o644); err != nil {
		t.Fatalf("write b: %v", err)
	}
	_, _, leaves := overflowLeaves(t, v)
	checkLeafChain(t, v.extentsTree)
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
	checkLeafChain(t, r.extentsTree)
	// The catalog tree grew by ~1800 spacer files and splits in the middle of its
	// chain (the overflow tree's keys only ever append at its end).
	if n := checkLeafChain(t, r.catalogTree); n < 2 {
		t.Fatalf("catalog tree has %d leaf, no split exercised", n)
	}
	t.Logf("overflow tree: %d records in %d leaves", len(keys), leaves)
	if mode == modeDirect { // fsck_hfs refuses a journaled volume without -f
		fsckImage(t, p)
	}
}

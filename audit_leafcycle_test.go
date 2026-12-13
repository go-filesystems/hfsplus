// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

package hfsplus

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

// FuzzLeafStep walks an arbitrary link graph (byte i = the FLink of node i) and
// asserts the walk ends, never visits a node twice (the start is in the seen
// set too), and reports ErrCorrupt exactly when it stopped before the end.
func FuzzLeafStep(f *testing.F) {
	f.Add([]byte{1, 0})
	f.Add([]byte{1, 0, 1, 0})
	f.Add([]byte{0, 1, 1, 1, 2, 3})
	img := fuzzSeed(f)
	f.Fuzz(func(t *testing.T, links []byte) {
		if len(links) == 0 {
			return
		}
		v, err := Open(bytes.NewReader(img), int64(len(img)))
		if err != nil {
			t.Fatal(err)
		}
		fk := forkOn(v, int64(len(img)), extentDescriptor{StartBlock: 0, BlockCount: uint32(len(img) / 4096)})
		tr := &btree{f: fk, header: btHeader{NodeSize: 4096}}
		var w leafWalk
		visits := map[uint32]int{}
		cur := uint32(links[0]) % uint32(len(links)+1)
		last := cur
		for cur != 0 {
			visits[cur]++
			if visits[cur] > 1 {
				t.Fatalf("node %d visited %d times", cur, visits[cur])
			}
			var next uint32
			if int(cur) < len(links) {
				next = uint32(links[cur])
			}
			last = next
			cur = leafStep(tr, cur, next, &w)
		}
		if stoppedEarly := last != 0; stoppedEarly != errors.Is(w.err, ErrCorrupt) {
			t.Fatalf("walk stopped with next = %d and err = %v", last, w.err)
		}
	})
}

// A catalog whose only leaf links back to itself: before the review of PR #85
// the first leaf was not in the seen set, so ListDir walked it twice and
// returned every child twice, with no error. It must now refuse the listing.
func TestListDirRefusesALeafLinkedToItself(t *testing.T) {
	img, err := Mkfs(4<<20, FormatConfig{Label: "SELF"})
	if err != nil {
		t.Fatal(err)
	}
	rw := &faultRW{img: bytes.Clone(img)}
	v, err := OpenWritableAt(rw, int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"/a", "/b", "/c"} {
		if err := v.WriteFile(n, []byte(n), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The directory made last has the largest CNID, so its records end the
	// leaf: listing it is the walk that reaches the FLink.
	const dir = "/z"
	if err := v.MkDir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	ents, err := v.ListDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := len(ents)
	ct := v.catalogTree
	leaf := ct.header.FirstLeaf
	if leaf == 0 || ct.header.LastLeaf != leaf {
		t.Fatalf("the catalog has leaves %d..%d, want a single one", leaf, ct.header.LastLeaf)
	}
	off := int64(ct.f.extents[0].StartBlock)*int64(v.vh.BlockSize) + int64(leaf)*int64(ct.header.NodeSize)
	binary.BigEndian.PutUint32(rw.img[off:off+4], leaf)
	v2, err := Open(bytesReaderAt(rw.img), int64(len(rw.img)))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := v2.ListDir(dir); !errors.Is(err, ErrCorrupt) {
		t.Errorf("ListDir over a self-linked leaf = %d entries (%d before the corruption), err %v; want ErrCorrupt", len(got), want, err)
	}
}

// Audit 2026-12-11 L3: the step bound alone let a two-node leaf cycle be walked
// maxNodes() times, appending the same children on every lap. A revisit now ends
// the walk on the second sight of a node, and says so.
func TestLeafStepStopsOnRevisit(t *testing.T) {
	img := fuzzSeed(t)
	v, err := Open(bytes.NewReader(img), int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	f := forkOn(v, int64(len(img)), extentDescriptor{StartBlock: 0, BlockCount: uint32(len(img) / 4096)})
	tr := &btree{f: f, header: btHeader{NodeSize: 4096}}
	if tr.maxNodes() < 100 {
		t.Fatalf("maxNodes() = %d, want a bound large enough to expose the amplification", tr.maxNodes())
	}
	walk := func(start uint32, link func(uint32) uint32) (int, error) {
		var w leafWalk
		laps := 0
		for cur := start; cur != 0; cur = leafStep(tr, cur, link(cur), &w) {
			laps++
			if laps > tr.maxNodes()+5 {
				break
			}
		}
		return laps, w.err
	}
	// A cycle back to the FIRST leaf (review of PR #85): 5 -> 6 -> 5 is seen
	// on the second step, with each node visited once.
	chain := map[uint32]uint32{5: 6, 6: 5}
	if laps, err := walk(5, func(c uint32) uint32 { return chain[c] }); laps != 2 || !errors.Is(err, ErrCorrupt) {
		t.Errorf("a 2-node cycle through the first leaf: %d laps, err %v; want 2 laps and ErrCorrupt", laps, err)
	}
	// A cycle to a later node: 1 -> 2 -> 3 -> 2.
	tail := map[uint32]uint32{1: 2, 2: 3, 3: 2}
	if laps, err := walk(1, func(c uint32) uint32 { return tail[c] }); laps != 3 || !errors.Is(err, ErrCorrupt) {
		t.Errorf("a cycle to the second leaf: %d laps, err %v; want 3 laps and ErrCorrupt", laps, err)
	}
	// An endless chain that never revisits (next = cur+1) is stopped by the step
	// bound alone: exactly maxNodes() nodes are visited, and the stop is an error.
	if laps, err := walk(1, func(c uint32) uint32 { return c + 1 }); laps != tr.maxNodes() || !errors.Is(err, ErrCorrupt) {
		t.Errorf("an endless chain: %d laps, err %v; want exactly maxNodes() = %d and ErrCorrupt", laps, err, tr.maxNodes())
	}
	// The end of the chain (next == 0) is a plain stop: it must not allocate
	// the seen set (a one-leaf tree is the common case) nor record an error.
	if n := testing.AllocsPerRun(20, func() {
		var e leafWalk
		if leafStep(tr, 7, 0, &e) != 0 || e.seen != nil || e.err != nil {
			t.Error("end of chain recorded in the seen set or as an error")
		}
	}); n != 0 {
		t.Errorf("ending a walk allocated %v times, want 0", n)
	}
	// A straight chain must still be walked in full, without an error.
	straight := map[uint32]uint32{1: 2, 2: 3, 3: 4, 4: 0}
	if laps, err := walk(1, func(c uint32) uint32 { return straight[c] }); laps != 4 || err != nil {
		t.Errorf("a straight 4-node chain: %d laps, err %v; want 4 and nil", laps, err)
	}
}

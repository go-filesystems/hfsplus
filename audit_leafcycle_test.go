// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

package hfsplus

import (
	"bytes"
	"testing"
)

// FuzzLeafStep walks an arbitrary link graph (byte i = the FLink of node i) and
// asserts the walk ends and never visits a node more than twice (the start is not
// in the seen set, so a cycle through it is seen once more).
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
		for cur != 0 {
			visits[cur]++
			if visits[cur] > 2 {
				t.Fatalf("node %d visited %d times", cur, visits[cur])
			}
			var next uint32
			if int(cur) < len(links) {
				next = uint32(links[cur])
			}
			cur = leafStep(tr, next, &w)
		}
	})
}

// Audit 2026-12-11 L3: the step bound alone let a two-node leaf cycle be walked
// maxNodes() times, appending the same children on every lap. A revisit now ends
// the walk on the second sight of a node.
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
	chain := map[uint32]uint32{5: 6, 6: 5} // 5 -> 6 -> 5 -> ...
	var w leafWalk
	laps := 0
	for cur := uint32(5); cur != 0; cur = leafStep(tr, chain[cur], &w) {
		laps++
	}
	if laps > 3 {
		t.Errorf("a 2-node cycle was walked %d times, want at most 3", laps)
	}
	// An endless chain that never revisits (next = cur+1) is stopped by the step
	// bound alone: exactly maxNodes() nodes are visited, no more, no fewer.
	w = leafWalk{}
	laps = 0
	for cur := uint32(1); cur != 0; cur = leafStep(tr, cur+1, &w) {
		laps++
		if laps > tr.maxNodes()+5 {
			break
		}
	}
	if laps != tr.maxNodes() {
		t.Errorf("an endless chain was walked %d times, want exactly maxNodes() = %d", laps, tr.maxNodes())
	}
	// The end of the chain (next == 0) is a plain stop: it must not allocate
	// the seen set (a one-leaf tree is the common case) nor record node 0.
	if n := testing.AllocsPerRun(20, func() {
		var e leafWalk
		if leafStep(tr, 0, &e) != 0 || e.seen != nil {
			t.Error("end of chain recorded in the seen set")
		}
	}); n != 0 {
		t.Errorf("ending a walk allocated %v times, want 0", n)
	}
	// A straight chain must still be walked in full.
	straight := map[uint32]uint32{1: 2, 2: 3, 3: 4, 4: 0}
	w = leafWalk{}
	laps = 0
	for cur := uint32(1); cur != 0; cur = leafStep(tr, straight[cur], &w) {
		laps++
	}
	if laps != 4 {
		t.Errorf("a straight 4-node chain was walked %d times, want 4", laps)
	}
}

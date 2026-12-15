// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

package hfsplus

import "fmt"

// spacecheck.go is the up-front space check of a mutation (issue #88). Counting
// the file's data blocks alone is not enough: the catalog insert can split B-tree
// nodes and, when the tree file has no free node left, grow the tree's fork by a
// clump (growFork); a fragmented file also inserts extents-overflow records. A
// volume whose free blocks fit the data exactly would then fail late, after the
// data was already written. The bound below is derived from this package's own
// B-tree code (btops.go, btgrow.go), not from a TN1150 clause.

// btreeInsertNodes is the most nodes inserting one record into a tree of the
// given depth can allocate: one split per level (leaf and index nodes) plus a new
// root when the root splits; an empty tree allocates one node (btops.go insert).
func btreeInsertNodes(depth uint16) uint32 { return uint32(depth) + 1 }

// growForkClump returns, for a B-tree writer, the allocation blocks one
// growFork adds and the nodes that growth makes usable. growFork adds eight
// nodes' worth of blocks, rounded up; it may spend one of the new nodes on a map
// node, hence the minus one.
func growForkClump(bw *btreeWriter) (blocks, usable uint32) {
	// A node size is positive, so the ceiling is at least one block.
	blocks = uint32((int64(8)*int64(bw.nodeSize) + bw.bs - 1) / bw.bs)
	nodes := uint32(int64(blocks) * bw.bs / int64(bw.nodeSize))
	return blocks, max(nodes, 2) - 1
}

// growsFor returns how many growFork calls cover need new nodes when the tree
// has free of them already. perGrow is the net usable nodes of one call, never
// below one.
func growsFor(need, free, perGrow uint32) uint32 {
	if need <= free {
		return 0
	}
	return (need - free + perGrow - 1) / perGrow
}

// freeRuns counts the maximal runs of free blocks, stopping at limit.
func (a *allocator) freeRuns(limit uint32) uint32 {
	var runs uint32
	inRun := false
	for n := uint32(0); n < a.bits; n++ {
		if a.test(n) {
			inRun = false
			continue
		}
		if !inRun {
			inRun = true
			runs++
			if runs >= limit {
				return runs
			}
		}
	}
	return runs
}

// roomFor refuses with ErrNoSpace, before anything is written, a mutation that
// needs dataBlocks of file data and catInserts catalog records when the free
// blocks cannot also hold the B-tree growth that follows: new nodes of the
// catalog (catInserts records) and of the extents-overflow tree (the records a
// fragmented data fork spills, plus those that fork growth of either tree
// spills), and the clumps growFork would take for them.
func (t *txn) roomFor(dataBlocks uint32, catInserts uint32) error {
	cat, ext := t.cw.bw, t.ew.bw
	// Data fork runs: each extent lies inside one maximal free run, and a journal
	// zone splits a run in at most two, so there are at most one per free run,
	// plus one per zone, plus one for a wrap-around, and never more than one per
	// block. Eight are inline; the rest go eight to a record into the
	// extents-overflow tree.
	runs := dataBlocks
	if bound := t.alc.freeRuns(dataBlocks) + uint32(len(t.alc.zones)) + 1; bound < runs {
		runs = bound
	}
	ovRecords := (max(runs, numInlineExtents) - numInlineExtents + numInlineExtents - 1) / numInlineExtents
	dExt := btreeInsertNodes(ext.treeDepth())
	needCat := catInserts * btreeInsertNodes(cat.treeDepth())
	catBlocks, catUsable := growForkClump(cat)
	gCat := growsFor(needCat, cat.freeNodes(), catUsable)

	// Each growFork may append runs to the tree's fork; past eight inline extents
	// they spill, eight to a record, into the extents-overflow tree.
	spillCat := gCat * ((catBlocks + numInlineExtents - 1) / numInlineExtents) * dExt
	extBlocks, extUsable := growForkClump(ext)
	spillExt := (extBlocks + numInlineExtents - 1) / numInlineExtents * dExt
	// The extents tree's own growth spills into itself: each of its grows costs
	// spillExt more nodes, so a grow nets extUsable-spillExt (at least one).
	extNet := extUsable
	if extNet > spillExt {
		extNet -= spillExt
	} else {
		extNet = 1
	}
	gExt := growsFor(ovRecords*dExt+spillCat, ext.freeNodes(), extNet)

	need := uint64(dataBlocks) + uint64(gCat)*uint64(catBlocks) + uint64(gExt)*uint64(extBlocks)
	if free := t.alc.free; need > uint64(free) {
		return fmt.Errorf("%w: %d data blocks and %d blocks of B-tree growth need %d, %d free",
			ErrNoSpace, dataBlocks, need-uint64(dataBlocks), need, free)
	}
	return nil
}

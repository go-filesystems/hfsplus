// SPDX-License-Identifier: BSD-3-Clause
//
// Copyright (c) 2026, the go-filesystems/hfsplus authors

package hfsplus

import (
	"encoding/binary"
	"fmt"
)

// The write side of extended attributes (issue #90): inline values only.
//
// SetXattr stores a value of up to maxInlineXattr(nodeSize) bytes (3802 on the
// 8192-byte nodes macOS and this driver create) as an inline 0x10 record. A
// longer value is refused with ErrXattrTooLarge BEFORE anything is staged:
// macOS keeps those in a fork of allocation blocks (0x20 + 0x30 records), and
// writing one means allocating, filling and journalling data blocks that no
// caller of this driver has needed yet. They remain readable (GetXattr) and
// removable (RemoveXattr, which also frees their blocks).

// xattrHook is a test seam: when set, it is asked at every step of the xattr
// writers whose failure a store fault cannot reach, and a non-nil answer
// stands for that step's error. It is nil in production.
var xattrHook func(step string) error

// xstep returns err, unless the hook answers for step with an error of its own.
func xstep(step string, err error) error {
	if h := xattrHook; h != nil {
		if e := h(step); e != nil {
			return e
		}
	}
	return err
}

// attrOps adapts the generic B-tree engine to attribute keys.
type attrOps struct{}

func (attrOps) compareRecords(a, b []byte) int {
	ka, oka := parseAttrKey(a)
	kb, okb := parseAttrKey(b)
	if !oka || !okb {
		return 0
	}
	return compareAttrKey(ka, kb)
}

func (attrOps) indexRecord(firstKey []byte, child uint32) []byte {
	return indexRecordFor(firstKey, child)
}

// attrWriter returns the writer of the attributes tree. With create set, a
// volume that has none gets one; without it, nil comes back for such a volume.
func (t *txn) attrWriter(create bool) (*btreeWriter, error) {
	v := t.v
	if v.attrsErr != nil {
		return nil, v.attrsErr
	}
	// A tree this transaction creates is private to it until the commit reparses
	// the volume: readers must not see a tree that may never be written.
	tree := v.attrsTree
	if tree == nil {
		tree = t.attrs
	}
	if tree == nil {
		if !create {
			return nil, nil
		}
		if err := t.createAttrTree(); err != nil {
			return nil, err
		}
		tree = t.attrs
	}
	if tree.header.NodeSize < 4096 {
		return nil, fmt.Errorf("%w: attributes tree with %d-byte nodes (TN1150 requires at least 4096)", ErrUnsupported, tree.header.NodeSize)
	}
	return v.newBTreeWriter(tree, forkAttributesFile, attrOps{}, t.alc)
}

// createAttrTree gives a volume its attributes B-tree: a fork of four nodes'
// worth of blocks, an empty header node (node 0 in use, nothing else), and the
// fork descriptor in both volume headers. The geometry is macOS's: 8192-byte
// nodes, maxKeyLength 266, BigKeys|VariableIndexKeys, binary key compare.
func (t *txn) createAttrTree() error {
	v := t.v
	bs := int64(v.vh.BlockSize)
	const nodes = 4
	blocks := uint32((int64(nodes)*attrsNodeSize + bs - 1) / bs)
	start, err := t.alc.allocContiguous(blocks)
	if err = xstep("allocContiguous", err); err != nil {
		return fmt.Errorf("creating the attributes tree: %w", err)
	}
	forkBytes := int64(blocks) * bs
	total := uint32(forkBytes / attrsNodeSize)
	base := int64(start) * bs
	for n := uint32(0); n < total; n++ {
		b, err := v.region(base+int64(n)*attrsNodeSize, attrsNodeSize)
		if err != nil {
			return err
		}
		clear(b)
		if n == 0 {
			(&mkfsBuilder{blockSize: uint32(forkBytes)}).writeBTHeaderNode(b, extentsTreeParams{
				nodeSize:     attrsNodeSize,
				totalNodes:   total,
				maxKeyLength: attrKeyFixed - 2 + 2*maxXattrNameUnits,
				attributes:   0x6, // kBTBigKeysMask | kBTVariableIndexKeysMask
				usedNodes:    1,
			})
		}
	}
	fd := forkData{LogicalSize: uint64(forkBytes), ClumpSize: uint32(forkBytes), TotalBlocks: blocks}
	fd.Extents[0] = extentDescriptor{StartBlock: start, BlockCount: blocks}
	off := specialBaseOffset + int(forkAttributesFile)*forkDataLen
	encodeForkData(v.hdr(false)[off:off+forkDataLen], fd)
	encodeForkData(v.hdr(true)[off:off+forkDataLen], fd)
	vh, err := readVolumeHeader(v.rs)
	if err = xstep("readVolumeHeader", err); err != nil {
		return err
	}
	v.vh = vh
	f, err := newSpecialForkResolved(v, kHFSAttributesFileID, v.vh.AttributesFile)
	if err = xstep("newSpecialFork", err); err != nil {
		return err
	}
	bt, err := openBTree(f)
	if err = xstep("openBTree", err); err != nil {
		return err
	}
	t.attrs = bt
	return nil
}

// attrRoom refuses with ErrNoSpace, before anything is staged, an insert whose
// node splits and fork growth the free blocks cannot hold (the same bound
// roomFor applies to the catalog, from the same engine).
func (t *txn) attrRoom(bw *btreeWriter) error {
	need := btreeInsertNodes(bw.treeDepth())
	blocks, usable := growForkClump(bw)
	g := growsFor(need, bw.freeNodes(), usable)
	if g == 0 {
		return nil
	}
	// A grown fork may spill past eight extents into the extents tree: leave a
	// clump of that tree's growth as margin.
	extBlocks, _ := growForkClump(t.ew.bw)
	want := uint64(g)*uint64(blocks) + uint64(extBlocks)
	if free := uint64(t.alc.free); want > free {
		return fmt.Errorf("%w: attribute needs %d blocks of B-tree growth, %d free", ErrNoSpace, want, free)
	}
	return nil
}

// walkAttrs calls fn for each leaf record from the first one not ordered before
// (fileID, name, 0), in key order, until fn returns false or the tree ends.
func (bw *btreeWriter) walkAttrs(fileID uint32, name []uint16, fn func(k attrKey, data []byte) (bool, error)) error {
	if bw.rootNode() == 0 {
		return nil
	}
	start := attrKey{fileID: fileID, name: name}
	path, _, err := bw.descend(assembleProbe(encodeAttrKey(fileID, 0, name)))
	if err != nil {
		return err
	}
	leaf := path[len(path)-1]
	var steps leafWalk
	for leaf != 0 {
		en, err := bw.loadNode(leaf)
		if err != nil {
			return err
		}
		for _, rec := range en.records {
			k, ok := parseAttrKey(rec)
			if !ok {
				return fmt.Errorf("%w: attributes leaf key", ErrCorrupt)
			}
			if compareAttrKey(k, start) < 0 {
				continue
			}
			data, _ := recordData(rec) // cannot fail after parseAttrKey (even key length)
			more, err := fn(k, data)
			if err != nil || !more {
				return err
			}
		}
		leaf = leafStep(bw.tree, leaf, en.desc.FLink, &steps)
	}
	return steps.err
}

// removeAttr deletes every record of attribute (fileID, name): the attribute
// record and, for a fork-data one, its extents records, whose blocks it frees.
// It reports whether the attribute existed.
func (t *txn) removeAttr(bw *btreeWriter, fileID uint32, name []uint16) (bool, error) {
	return t.removeAttrs(bw, fileID, name, false)
}

// removeAllAttrs deletes every attribute record of fileID, as removeAttr does
// for one name. A deleted file or folder must leave none behind.
func (t *txn) removeAllAttrs(fileID uint32) error {
	bw, err := t.attrWriter(false)
	if err = xstep("attrWriterDelete", err); err != nil || bw == nil {
		return err
	}
	if err := xstep("attrDeleteWalk", nil); err != nil {
		return err
	}
	_, err = t.removeAttrs(bw, fileID, nil, true)
	return err
}

// The CNIDs of the system files (TN1150, "Catalog File ID Numbers"): the ones
// whose forks may continue in the extents-overflow tree.
var systemFileIDs = [...]uint32{3, 4, 5, 6, 7, 8}

// overlapsReserved reports whether e touches blocks that no attribute may own:
// everything overlapsSpecial names, plus the system files' continuation extents
// in the extents-overflow tree (a fragmented catalog or attributes file keeps
// only its first eight runs in the volume header). A damaged extents tree is an
// error, not "no overlap".
//
// Blocks owned by ordinary files are NOT checked: that would need a walk of the
// whole catalog and of the overflow tree (O(files) per removal), and the
// allocation bitmap cannot tell whose a block is. An attribute extent that sits
// on a user file's blocks is a crafted volume; removing it frees blocks the bitmap
// already counts as used, which the next fsck_hfs reports.
func (v *Volume) overlapsReserved(e extentDescriptor) (bool, error) {
	if v.overlapsSpecial(e) {
		return true, nil
	}
	sys, err := v.systemOverflowRuns()
	if err != nil {
		return false, err
	}
	return overlapsAny(e, sys), nil
}

// systemOverflowRuns lists the system files' continuation extents from the
// extents-overflow tree: six lookups, so a caller checking many extents reads
// them once and uses overlapsReservedIn.
func (v *Volume) systemOverflowRuns() ([]extentDescriptor, error) {
	if v.extentsTree == nil {
		return nil, nil
	}
	var all []extentDescriptor
	for _, id := range systemFileIDs {
		more, err := v.extentsTree.overflowExtents(id, forkTypeData, 0)
		if err != nil {
			return nil, err
		}
		all = append(all, more...)
	}
	return all, nil
}

// overlapsReservedIn is overlapsReserved with the system files' continuation
// extents already read (systemOverflowRuns).
func (v *Volume) overlapsReservedIn(sys []extentDescriptor, e extentDescriptor) bool {
	return v.overlapsSpecial(e) || overlapsAny(e, sys)
}

func overlapsAny(e extentDescriptor, runs []extentDescriptor) bool {
	for _, s := range runs {
		if overlap(e, s) {
			return true
		}
	}
	return false
}

// overlap reports whether two block ranges share a block.
func overlap(a, b extentDescriptor) bool {
	return a.BlockCount != 0 && b.BlockCount != 0 &&
		uint64(a.StartBlock) < uint64(b.StartBlock)+uint64(b.BlockCount) &&
		uint64(b.StartBlock) < uint64(a.StartBlock)+uint64(a.BlockCount)
}

// overlapsSpecial reports whether e touches the volume-header blocks (the boot
// blocks and the header at the start, the alternate header at the end) or an
// extent of the allocation, extents, catalog, attributes or startup file named
// in the volume header.
func (v *Volume) overlapsSpecial(e extentDescriptor) bool {
	if bs := uint64(v.vh.BlockSize); bs != 0 {
		// Bytes [0, 1536): two boot blocks and the volume header.
		head := extentDescriptor{StartBlock: 0, BlockCount: uint32((1536 + bs - 1) / bs)}
		// The alternate header is the second-to-last 512-byte sector: the last
		// 1024 bytes of the volume are reserved.
		tail := uint32((1024 + bs - 1) / bs)
		if overlap(e, head) {
			return true
		}
		// Signed, so a volume smaller than the reserved tail needs no guard: its
		// tail then starts below block 0.
		if e.BlockCount != 0 && int64(e.StartBlock)+int64(e.BlockCount) > int64(v.vh.TotalBlocks)-int64(tail) {
			return true
		}
	}
	for _, f := range []*forkData{&v.vh.AllocationFile, &v.vh.ExtentsFile, &v.vh.CatalogFile, &v.vh.AttributesFile, &v.vh.StartupFile} {
		for _, s := range f.Extents {
			if s.BlockCount != 0 &&
				uint64(e.StartBlock) < uint64(s.StartBlock)+uint64(s.BlockCount) &&
				uint64(s.StartBlock) < uint64(e.StartBlock)+uint64(e.BlockCount) {
				return true
			}
		}
	}
	return false
}

func (t *txn) removeAttrs(bw *btreeWriter, fileID uint32, name []uint16, all bool) (bool, error) {
	var keys []attrKey
	var freed []extentDescriptor
	err := bw.walkAttrs(fileID, name, func(k attrKey, data []byte) (bool, error) {
		if k.fileID != fileID || (!all && compareUnits(k.name, name) != 0) {
			return false, nil
		}
		d, err := parseAttrData(data)
		if err != nil {
			return false, err
		}
		keys = append(keys, k)
		switch d.kind {
		case attrForkData:
			for _, e := range d.fork.Extents {
				if e.BlockCount != 0 {
					freed = append(freed, e)
				}
			}
		case attrExtents:
			freed = append(freed, d.extent...)
		}
		return true, nil
	})
	if err != nil || len(keys) == 0 {
		return false, err
	}
	// Check every extent before touching anything: a hostile record must not
	// free blocks outside the volume.
	for _, e := range freed {
		if uint64(e.StartBlock)+uint64(e.BlockCount) > uint64(t.alc.bits) {
			return false, fmt.Errorf("%w: attribute extent [%d,+%d) lies outside the volume", ErrCorrupt, e.StartBlock, e.BlockCount)
		}
		hit, err := t.v.overlapsReserved(e)
		if err != nil {
			return false, err
		}
		if hit {
			return false, fmt.Errorf("%w: attribute extent [%d,+%d) overlaps a system file", ErrCorrupt, e.StartBlock, e.BlockCount)
		}
	}
	for _, k := range keys {
		k := k
		err := bw.deleteByKey(encodeAttrKey(k.fileID, k.startBlock, k.name), func(rec []byte) bool {
			rk, ok := parseAttrKey(rec)
			return ok && compareAttrKey(rk, k) == 0
		})
		if err = xstep("deleteByKey", err); err != nil {
			return false, err
		}
	}
	for _, e := range freed {
		t.alc.freeRun(e.StartBlock, e.BlockCount)
	}
	return true, nil
}

// hasAttrs reports whether fileID still has any record.
func (bw *btreeWriter) hasAttrs(fileID uint32) (bool, error) {
	found := false
	err := bw.walkAttrs(fileID, nil, func(k attrKey, _ []byte) (bool, error) {
		found = k.fileID == fileID
		return false, nil
	})
	return found, err
}

// setHasAttributes sets or clears kHFSHasAttributesMask in the catalog record
// keyed (parent, name). The record keeps its length, so it is patched in place.
func (t *txn) setHasAttributes(parent uint32, name string, on bool) error {
	var bad bool
	err := t.cw.patchRecord(parent, name, func(data []byte) {
		bad = !patchAttrFlag(data, on)
	})
	err = xstep("patchRecord", err)
	if err == nil && bad {
		err = fmt.Errorf("%w: catalog record too short for its flags", ErrCorrupt)
	}
	return err
}

// patchAttrFlag sets or clears the has-attributes bit in the flags word of a
// catalog record body (bytes 2-3). It reports false, touching nothing, for a
// body too short to hold the word.
func patchAttrFlag(data []byte, on bool) bool {
	if len(data) < 4 {
		return false
	}
	f := binary.BigEndian.Uint16(data[2:4])
	if on {
		f |= kHFSHasAttributesMask
	} else {
		f &^= kHFSHasAttributesMask
	}
	binary.BigEndian.PutUint16(data[2:4], f)
	return true
}

// SetXattr creates or replaces the extended attribute name of the entry at p
// ("/" is the volume root) with value. The attributes B-tree is created on the
// first call for a volume that has none, and the catalog record gets the
// has-attributes flag.
//
// Only inline values are written: one longer than maxInlineXattr (3802 bytes on
// a tree with 8192-byte nodes) is refused with ErrXattrTooLarge. A name must be
// non-empty valid UTF-8 without NUL, of at most 127 bytes (ErrXattrName). A value may
// be empty.
func (v *Volume) SetXattr(p, name string, value []byte) (err error) {
	if err := v.mutable(); err != nil {
		return err
	}
	units, err := xattrNameUnits(name)
	if err != nil {
		return err
	}
	if v.attrsErr != nil {
		return v.attrsErr
	}
	ns := attrsNodeSize
	if v.attrsTree != nil {
		ns = int(v.attrsTree.header.NodeSize)
	}
	if len(value) > maxInlineXattr(ns) {
		return fmt.Errorf("%w: %d bytes, at most %d", ErrXattrTooLarge, len(value), maxInlineXattr(ns))
	}
	parent, cname, id, err := v.xattrTarget(p)
	if err = xstep("xattrTarget", err); err != nil {
		return err
	}
	t, err := v.begin()
	if err = xstep("begin", err); err != nil {
		return err
	}
	defer v.abortOnErr(&err)
	bw, err := t.attrWriter(true)
	if err = xstep("attrWriter", err); err != nil {
		return err
	}
	if err := xstep("attrRoom", t.attrRoom(bw)); err != nil {
		return err
	}
	_, err = t.removeAttr(bw, id, units)
	if err = xstep("removeAttr", err); err != nil {
		return err
	}
	err = bw.insert(assembleRecord(encodeAttrKey(id, 0, units), encodeInlineAttr(value)))
	if err = xstep("insert", err); err != nil {
		return err
	}
	if err := t.setHasAttributes(parent, cname, true); err != nil {
		return err
	}
	v.bumpWriteCount()
	return t.commit()
}

// RemoveXattr deletes the extended attribute name of the entry at p. A
// fork-data attribute's blocks are freed with it. A missing attribute is
// ErrXattrNotFound. When the last attribute goes the has-attributes flag is
// cleared; the (empty) attributes tree stays, as it does on macOS.
func (v *Volume) RemoveXattr(p, name string) (err error) {
	if err := v.mutable(); err != nil {
		return err
	}
	units, err := xattrNameUnits(name)
	if err != nil {
		return err
	}
	parent, cname, id, err := v.xattrTarget(p)
	if err = xstep("xattrTarget", err); err != nil {
		return err
	}
	missing := fmt.Errorf("%w: %q on %q", ErrXattrNotFound, name, p)
	t, err := v.begin()
	if err = xstep("begin", err); err != nil {
		return err
	}
	defer v.abortOnErr(&err)
	bw, err := t.attrWriter(false)
	if err = xstep("attrWriter", err); err != nil {
		return err
	}
	if bw == nil {
		return missing
	}
	removed, err := t.removeAttr(bw, id, units)
	if err = xstep("removeAttr", err); err != nil {
		return err
	}
	if !removed {
		return missing
	}
	left, err := bw.hasAttrs(id)
	if err = xstep("hasAttrs", err); err != nil {
		return err
	}
	if !left {
		if err := t.setHasAttributes(parent, cname, false); err != nil {
			return err
		}
	}
	v.bumpWriteCount()
	return t.commit()
}

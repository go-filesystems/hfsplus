// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

package hfsplus

import (
	"encoding/binary"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode/utf16"

	filesystem "github.com/go-filesystems/interface"
)

// write.go implements the Filesystem write contract on top of the catalog
// write engine (catwrite.go) and the allocation bitmap (alloc.go). Every
// mutator edits the in-memory image, rewrites the affected catalog records and
// bitmap, updates the volume-header counters (nextCatalogID, fileCount,
// folderCount, freeBlocks), reparses the volume, and flushes to the backing
// store via Sync.

// Compile-time assertions: a writable Volume satisfies the full Filesystem
// contract plus the optional Labeller / Symlinker / Truncater capabilities
// whose write side this driver implements.
var (
	_ filesystem.Filesystem = (*Volume)(nil)
	_ filesystem.Labeller   = (*Volume)(nil)
	_ filesystem.Symlinker  = (*Volume)(nil)
	_ filesystem.Truncater  = (*Volume)(nil)
)

// timeNow is the clock stamped on new records; a variable so a test can pin it.
var timeNow = time.Now

// txn bundles the mutable state a single operation touches.
type txn struct {
	v   *Volume
	cw  *catWriter
	alc *allocator
	ew  *extentsWriter
	// attrs is an attributes tree this transaction created; the volume only
	// adopts it when the commit reparses the image.
	attrs *btree
}

func (v *Volume) begin() (*txn, error) {
	if v.failed != nil {
		return nil, fmt.Errorf("%w: %v", ErrVolumeFailed, v.failed)
	}
	// A mutator that failed before commit left its edits in the regions: they
	// were never written, so drop them and parse the volume as it is on disk.
	if len(v.regions) > 0 || v.werr != nil {
		v.discard()
		v.reconciled = false
		if err := v.reopen(); err != nil {
			return nil, err
		}
	}
	// Every mutation allocates or frees blocks through the bitmap: one that
	// cannot be counted refuses the transaction before anything is staged.
	if _, err := v.freeBlocks(); err != nil {
		return nil, err
	}
	alc, err := v.newAllocator()
	if err != nil {
		return nil, err
	}
	// The extents-overflow writer is bound first: both the catalog writer's
	// fork-growth path and the data-fork spill path insert through it.
	ew, err := v.newExtentsWriter(alc)
	if err != nil {
		return nil, err
	}
	v.extentsWriter = ew
	// A begin that fails from here on hands the caller no transaction to abort.
	bound := false
	defer func() {
		if !bound {
			v.extentsWriter = nil
		}
	}()
	cw, err := v.newCatWriter(alc)
	if err != nil {
		return nil, err
	}
	bound = true
	return &txn{v: v, cw: cw, alc: alc, ew: ew}, nil
}

// commit flushes the allocator bitmap, reparses the volume from the mutated
// image, and syncs to the backing store.
func (t *txn) commit() error {
	if err := t.alc.flush(); err != nil {
		return err
	}
	t.v.extentsWriter = nil
	if err := t.v.reopen(); err != nil {
		return err
	}
	if err := t.v.flush(); err != nil {
		// What reached the disk is unknown beyond "a prefix of the order": forget
		// the edits and re-read the volume as it is.
		// and refuse every later mutation: the disk may hold part of this one.
		if t.v.touched {
			t.v.failed = err
			t.v.cleanOnDisk = false
			t.v.altCleanOnDisk = false
		}
		t.v.touched = false
		t.v.discard()
		_ = t.v.reopen()
		return err
	}
	return nil
}

// --- volume header counter helpers ---

func (v *Volume) headerU32(off int) uint32 {
	return binary.BigEndian.Uint32(v.hdr(false)[off : off+4])
}

func (v *Volume) setHeaderU32(off int, val uint32) {
	binary.BigEndian.PutUint32(v.hdr(false)[off:off+4], val)
	binary.BigEndian.PutUint32(v.hdr(true)[off:off+4], val)
}

const (
	vhFileCount     = 0x20
	vhFolderCount   = 0x24
	vhNextCatalogID = 0x40
	vhWriteCount    = 0x44
)

// nextCNID returns and advances the volume's next catalog ID.
func (v *Volume) nextCNID() uint32 {
	id := v.headerU32(vhNextCatalogID)
	if id < firstUserCatalogID {
		id = firstUserCatalogID
	}
	v.setHeaderU32(vhNextCatalogID, id+1)
	return id
}

func (v *Volume) bumpWriteCount() {
	v.setHeaderU32(vhWriteCount, v.headerU32(vhWriteCount)+1)
}

func (v *Volume) incFileCount(d int32) {
	v.setHeaderU32(vhFileCount, addU32(v.headerU32(vhFileCount), d))
}
func (v *Volume) incFolderCount(d int32) {
	v.setHeaderU32(vhFolderCount, addU32(v.headerU32(vhFolderCount), d))
}

func addU32(u uint32, d int32) uint32 {
	if d < 0 {
		return u - uint32(-d)
	}
	return u + uint32(d)
}

// --- path resolution for writes ---

// resolveParent splits an absolute path into (parentCNID, leafName), verifying
// the parent exists and is a directory.
func (v *Volume) resolveParent(p string) (uint32, string, error) {
	parts := splitPath(p)
	if len(parts) == 0 {
		return 0, "", fmt.Errorf("%w: cannot mutate root", ErrExists)
	}
	name := parts[len(parts)-1]
	parent := uint32(cnidRootFolder)
	for _, comp := range parts[:len(parts)-1] {
		rec, found, err := v.catalogTree.lookup(catalogKey{parentID: parent, name: comp})
		if err != nil {
			return 0, "", err
		}
		if !found {
			return 0, "", fmt.Errorf("%w: %q", ErrNotFound, comp)
		}
		if rec.file != nil && isDirHardLink(rec.file) {
			// A directory, but reached through a link this package does not
			// resolve (issue #94): the same answer lookupPath gives.
			return 0, "", fmt.Errorf("%w: directory hard link %q", ErrUnsupported, comp)
		}
		if rec.folder == nil {
			return 0, "", fmt.Errorf("%w: %q", ErrNotDirectory, comp)
		}
		parent = rec.folder.folderID
	}
	return parent, name, nil
}

// lookupChild returns the record for (parent,name).
func (v *Volume) lookupChild(parent uint32, name string) (catalogRecord, bool, error) {
	return v.catalogTree.lookup(catalogKey{parentID: parent, name: name})
}

// adjustParentValence updates the valence (child count) of the folder whose
// CNID is parent by delta, and — on HFSX volumes that carry a folderCount —
// the folderCount by folderDelta. fsck_hfs's "Invalid directory item count"
// check requires the folder record's valence to equal its number of children.
//
// The folder record is located by first reading its thread record
// (key = parent CNID, empty name) to recover its (grandparent, name) key, then
// rewriting the valence field of the folder record in place. The root folder
// (CNID 2) is keyed (1, label) and has no separate lookup wrinkle.
func (t *txn) adjustParentValence(parent uint32, delta, folderDelta int32) error {
	v := t.v
	// Find the folder's own key via its thread record.
	gp, name, ok, err := v.threadKeyOf(parent)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: no thread for folder CNID %d", ErrCorrupt, parent)
	}
	// Locate the folder record (gp, name) directly in its leaf and patch it.
	short := false
	err = t.cw.patchFolderRecord(gp, name, func(folder []byte) {
		// A record this short is not a folder record (a hostile thread can point at
		// any record): patching it would run past its end.
		if len(folder) < 88 {
			short = true
			return
		}
		val := binary.BigEndian.Uint32(folder[4:8])
		binary.BigEndian.PutUint32(folder[4:8], addU32(val, delta))
		if binary.BigEndian.Uint16(folder[2:4])&kHFSHasFolderCountMask != 0 {
			fc := binary.BigEndian.Uint32(folder[84:88])
			binary.BigEndian.PutUint32(folder[84:88], addU32(fc, folderDelta))
		}
	})
	if err == nil && short {
		err = fmt.Errorf("%w: folder record of CNID %d is %d bytes short", ErrCorrupt, parent, 88)
	}
	return err
}

// threadKeyOf returns the (parentCNID, name) recorded in the thread record of
// the given CNID — i.e. that node's own catalog key.
func (v *Volume) threadKeyOf(cnid uint32) (uint32, string, bool, error) {
	rec, found, err := v.catalogTree.lookup(catalogKey{parentID: cnid, name: ""})
	if err != nil {
		return 0, "", false, err
	}
	if !found || (rec.recType != recordFolderThread && rec.recType != recordFileThread) {
		return 0, "", false, nil
	}
	return rec.threadParent, rec.threadName, true, nil
}

// --- mutators ---

// WriteFile creates or overwrites the regular file at path with data. The data
// fork is allocated across the volume's free allocation blocks: a single
// contiguous run when one is available, otherwise multiple fragments. The first
// numInlineExtents runs are stored in the inline extent descriptors and any
// remaining runs are inserted into the extents-overflow B-tree, so an arbitrarily
// fragmented file (more than numInlineExtents extents) round-trips correctly.
func (v *Volume) WriteFile(p string, data []byte, perm os.FileMode) error {
	if err := v.mutable(); err != nil {
		return err
	}
	parent, name, err := v.resolveParent(p)
	if err != nil {
		return err
	}
	defer v.beginScope()()
	var old *catalogFile
	if rec, found, err := v.lookupChild(parent, name); err != nil {
		return err
	} else if found {
		if rec.file == nil {
			return fmt.Errorf("%w: %q is a directory", ErrExists, name)
		}
		if err := unsupportedFile(rec.file); err != nil {
			return err
		}
		old = rec.file
	}
	mode := uint16(sIFREG) | uint16(perm.Perm())
	return v.putFile(parent, name, old, data, mode)
}

// putFile stores data as the regular file name under parent in ONE transaction.
// An existing file (old) is replaced only once the new one is in place: the new
// fork is allocated beside the old, and the old is removed in the same commit.
// A refusal leaves the old file readable (issue #77).
//
// A volume that cannot hold both copies at once refuses with ErrNoSpace: there
// is deliberately no fallback that frees the old fork first. Data forks are
// written straight to their blocks, so a later failure in such a fallback would
// restore the old catalog entry over blocks already holding the new bytes -- a
// silently corrupted file instead of a refusal (review of PR #85).
func (v *Volume) putFile(parent uint32, name string, old *catalogFile, data []byte, mode uint16) (err error) {
	t, err := v.begin()
	if err != nil {
		return err
	}
	// A commit whose re-read is refused returns before it discards the edits.
	defer v.abortOnErr(&err)
	// Refuse before any data is written what the free blocks cannot hold with the
	// B-tree growth of the two catalog records (issue #88). A replacement is
	// charged no catalog growth, as a bound, not a proof: createFile keeps the old
	// CNID, so the file record and the thread record are deleted and inserted again
	// under the same keys; no state was found where an insert needed a node the
	// delete had not freed. createFile allocates and writes the new data first and removes the old
	// records last; the new data is charged without the old blocks, the
	// allocate-before-free rule of #77.
	bs := int64(v.vh.BlockSize)
	inserts := uint32(2)
	if old != nil {
		inserts = 0
	}
	if err := t.roomFor(uint32((int64(len(data))+bs-1)/bs), inserts); err != nil {
		v.abort()
		return err
	}
	if err := t.createFile(parent, name, data, mode, old); err != nil {
		v.abort()
		return err
	}
	v.bumpWriteCount()
	return t.commit()
}

// freeBlocks returns the volume's free-block count as the allocation bitmap
// states it, reconciling the header's value first: a crafted header can claim
// more free space than the bitmap has. If the bitmap cannot be counted the
// error is returned and the header's value is not: nothing may be sized from
// it. A failed count is not latched, so the next call reads the bitmap again.
func (v *Volume) freeBlocks() (uint32, error) {
	if !v.reconciled {
		if err := v.reconcileFreeBlocks(); err != nil {
			return 0, err
		}
		v.reconciled = true
	}
	return v.vh.FreeBlocks, nil
}

// insertSpill inserts a new fork's overflow extent records; a variable so a test
// can force the failure of this step, which no ordinary fault reaches (the nodes
// it reads were loaded by the removal of the old records just before).
var insertSpill = func(ew *extentsWriter, cnid, startBlock uint32, spill []extentDescriptor) error {
	return ew.insertExtentRecords(cnid, forkTypeData, startBlock, spill)
}

// abortOnErr is deferred right after begin() by a mutator with a named error
// result: a refusal before commit drops the staged edits at once, so the handle
// never serves them (review of PR #111, finding B). A commit that failed has
// already discarded its edits and cleared extentsWriter, so it is not repeated.
func (v *Volume) abortOnErr(err *error) {
	if *err != nil && (len(v.regions) > 0 || v.werr != nil || v.extentsWriter != nil) {
		v.abort()
	}
}

// abort drops every uncommitted edit and re-reads the volume as it is on disk,
// so a refused mutation leaves nothing half-applied for the next reader.
func (v *Volume) abort() {
	v.discard()
	v.extentsWriter = nil
	v.reconciled = false
	if err := v.reopen(); err != nil {
		v.failed = err
	}
}

// createFile allocates blocks, writes the data fork, and inserts the catalog
// file + thread records. The data fork may be fragmented: up to eight runs are
// stored in the inline extent descriptors and any further runs are recorded in
// the extents-overflow B-tree.
//
// When old is non-nil the file it describes is replaced: the new data fork is
// allocated and written to blocks the old one does not own, and only then is the
// old file removed, in the same transaction, so a refusal (no space) at any step
// leaves the old file untouched (issue #77).
func (t *txn) createFile(parent uint32, name string, data []byte, mode uint16, old *catalogFile) error {
	v := t.v
	bs := int64(v.vh.BlockSize)
	nblocks := uint32((int64(len(data)) + bs - 1) / bs)
	// A replacement keeps the CNID of the file it replaces: the extended
	// attributes are keyed by CNID, and macOS keeps them across a truncate or an
	// overwrite (issue #90). Keeping the id leaves the attributes tree untouched,
	// so even a damaged tree cannot refuse the replacement.
	var cnid uint32
	if old != nil {
		cnid = old.fileID
	} else {
		cnid = v.nextCNID()
	}
	var df forkData
	df.LogicalSize = uint64(len(data))
	df.ClumpSize = v.vh.BlockSize
	df.TotalBlocks = nblocks
	var spill []extentDescriptor
	if nblocks > 0 {
		runs, err := t.alc.allocData(nblocks)
		if err != nil {
			return err
		}
		// Write data across the runs in order.
		if err := t.writeForkData(runs, data); err != nil {
			return err
		}
		// Fill the eight inline extents; spill the rest into the extents tree.
		for i := 0; i < numInlineExtents && i < len(runs); i++ {
			df.Extents[i] = runs[i]
		}
		spill = runs[min(numInlineExtents, len(runs)):]
	}
	if old != nil {
		if err := t.removeFile(parent, name, old, true); err != nil {
			return err
		}
	}
	// The overflow records go in after the old ones are gone: the CNID is shared.
	if len(spill) > 0 {
		var startBlock uint32
		for _, e := range df.Extents { // the unused inline extents are zero
			startBlock += e.BlockCount
		}
		if err := insertSpill(t.ew, cnid, startBlock, spill); err != nil {
			return err
		}
	}
	fileRec := encodeFileRecord(cnid, t.v.stamp(timeNow), mode, df)
	if old != nil && old.flags&kHFSHasAttributesMask != 0 {
		patchAttrFlag(fileRec, true)
	}
	if old != nil {
		// The resource fork belongs to the CNID, not to the data fork: a rewrite of
		// the data leaves it, and its overflow records (forkType 0xFF), alone.
		encodeForkInto(fileRec[catalogRsrcForkOffset:catalogRsrcForkOffset+forkDataLen], old.rsrcFork)
	}
	key := encodeCatalogKey(parent, name)
	rec := assembleCatalogRecord(key, fileRec)
	if err := t.cw.insertRecord(rec); err != nil {
		return err
	}
	threadRec := encodeFileThreadRecord(parent, name)
	threadKey := encodeCatalogKey(cnid, "")
	if err := t.cw.insertRecord(assembleCatalogRecord(threadKey, threadRec)); err != nil {
		return err
	}
	v.incFileCount(1)
	return t.adjustParentValence(parent, +1, 0)
}

// writeForkData copies data sequentially across the allocation-block runs,
// zero-filling the tail of the final block past the data.
func (t *txn) writeForkData(runs []extentDescriptor, data []byte) error {
	v := t.v
	bs := int64(v.vh.BlockSize)
	pos := 0
	for _, r := range runs {
		off := int64(r.StartBlock) * bs
		span := int64(r.BlockCount) * bs
		n := len(data) - pos
		if int64(n) > span {
			n = int(span)
		}
		if n > 0 {
			if err := v.writeData(data[pos:pos+n], off); err != nil {
				return err
			}
			pos += n
		}
		// Zero the remainder of this run.
		for z := off + int64(n); z < off+span; {
			k := min(off+span-z, int64(len(zeroChunk)))
			if err := v.writeData(zeroChunk[:k], z); err != nil {
				return err
			}
			z += k
		}
	}
	return nil
}

// zeroChunk is the source of the zero fill past the end of a file's data.
var zeroChunk [64 << 10]byte

// removeFile frees the file's data-fork blocks (inline + extents-overflow) and
// removes its catalog + thread records.
//
// keepAttrs leaves the file's extended attributes in place: the file is being
// replaced under the same CNID, so they still belong to its successor.
func (t *txn) removeFile(parent uint32, name string, cf *catalogFile, keepAttrs bool) error {
	v := t.v
	// Reclaim the inline extents and any recorded in the overflow tree.
	if err := t.freeFork(cf.fileID, cf.dataFork, forkTypeData); err != nil {
		return err
	}
	if !keepAttrs {
		// A file that goes away takes its resource fork with it; a replacement
		// carries the fork over under the same CNID (createFile).
		if err := t.freeFork(cf.fileID, cf.rsrcFork, forkTypeRsrc); err != nil {
			return err
		}
		if err := t.removeAllAttrs(cf.fileID); err != nil {
			return err
		}
	}
	if _, err := t.cw.deleteRecord(catalogKey{parentID: parent, name: name}); err != nil {
		return err
	}
	if _, err := t.cw.deleteRecord(catalogKey{parentID: cf.fileID, name: ""}); err != nil {
		return err
	}
	v.incFileCount(-1)
	return t.adjustParentValence(parent, -1, 0)
}

// catalogRsrcForkOffset is where the resource fork's HFSPlusForkData starts in a
// catalog file record (TN1150: 88 + the data fork's 80 bytes).
const catalogRsrcForkOffset = 168

// forkOverlapsReserved is Volume.overlapsReserved; a variable so a test can make
// the check itself fail (it errors only on a damaged extents tree, which
// deleteForkRecords has already read by then).
var forkOverlapsReserved = (*Volume).overlapsReservedIn

// forkSystemRuns is Volume.systemOverflowRuns, read once per freeFork call; a
// variable so a test can make the read itself fail.
var forkSystemRuns = (*Volume).systemOverflowRuns

// deleteForkRecords drops a fork's overflow records; a variable so a test can
// force the failure of this step, which no read fault reaches (the nodes it
// edits were loaded by begin).
var deleteForkRecords = func(ew *extentsWriter, cnid uint32, forkType uint8) ([]extentDescriptor, error) {
	return ew.deleteAllForFork(cnid, forkType)
}

// freeFork frees a fork's inline extents and the extents-overflow records of
// forkType, and drops those records.
//
// The extents come from the disk, so none is trusted: before any block is freed
// every extent must lie inside the volume (no 32-bit wrap), must not touch the
// volume headers or a system file, and the extents must add up to the fork's
// TotalBlocks. A fork that fails is refused with ErrCorrupt and nothing is freed
// (the caller aborts the staged edits), so a crafted image can neither free its
// own metadata nor make freeRun loop over billions of blocks.
func (t *txn) freeFork(cnid uint32, fd forkData, forkType uint8) error {
	var runs []extentDescriptor
	for _, e := range fd.Extents {
		if e.BlockCount == 0 {
			break
		}
		runs = append(runs, e)
	}
	overflow, err := deleteForkRecords(t.ew, cnid, forkType)
	if err != nil {
		return err
	}
	runs = append(runs, overflow...)
	var sum uint64
	var sys []extentDescriptor
	haveSys := false
	for _, e := range runs {
		// The allocator covers exactly TotalBlocks blocks (alloc.go: bits is
		// vh.TotalBlocks), so one bound serves both.
		if uint64(e.StartBlock)+uint64(e.BlockCount) > uint64(t.v.vh.TotalBlocks) {
			return fmt.Errorf("%w: fork extent [%d,+%d) of file %d lies outside the volume", ErrCorrupt, e.StartBlock, e.BlockCount, cnid)
		}
		if !haveSys {
			if sys, err = forkSystemRuns(t.v); err != nil {
				return err
			}
			haveSys = true
		}
		if forkOverlapsReserved(t.v, sys, e) {
			return fmt.Errorf("%w: fork extent [%d,+%d) of file %d overlaps a system file", ErrCorrupt, e.StartBlock, e.BlockCount, cnid)
		}
		sum += uint64(e.BlockCount)
	}
	if sum != uint64(fd.TotalBlocks) {
		return fmt.Errorf("%w: file %d fork extents cover %d blocks, its fork record says %d", ErrCorrupt, cnid, sum, fd.TotalBlocks)
	}
	for _, e := range runs {
		t.alc.freeRun(e.StartBlock, e.BlockCount)
	}
	return nil
}

// MkDir creates a directory at path.
func (v *Volume) MkDir(p string, perm os.FileMode) (err error) {
	if err := v.mutable(); err != nil {
		return err
	}
	parent, name, err := v.resolveParent(p)
	if err != nil {
		return err
	}
	if _, found, err := v.lookupChild(parent, name); err != nil {
		return err
	} else if found {
		return fmt.Errorf("%w: %q", ErrExists, name)
	}
	t, err := v.begin()
	if err != nil {
		return err
	}
	defer v.abortOnErr(&err)
	cnid := v.nextCNID()
	mode := uint16(sIFDIR) | uint16(perm.Perm())
	folderRec := encodeFolderRecord(cnid, v.stamp(timeNow), 0)
	binary.BigEndian.PutUint16(folderRec[42:44], mode)
	if v.CaseSensitive() {
		setHasFolderCount(folderRec, 0)
	}
	key := encodeCatalogKey(parent, name)
	if err := t.cw.insertRecord(assembleCatalogRecord(key, folderRec)); err != nil {
		return err
	}
	threadRec := encodeFolderThreadRecord(parent, name)
	threadKey := encodeCatalogKey(cnid, "")
	if err := t.cw.insertRecord(assembleCatalogRecord(threadKey, threadRec)); err != nil {
		return err
	}
	v.incFolderCount(1)
	if err := t.adjustParentValence(parent, +1, +1); err != nil {
		return err
	}
	v.bumpWriteCount()
	return t.commit()
}

// DeleteFile removes the regular file (or symlink) at path.
func (v *Volume) DeleteFile(p string) (err error) {
	if err := v.mutable(); err != nil {
		return err
	}
	parent, name, err := v.resolveParent(p)
	if err != nil {
		return err
	}
	rec, found, err := v.lookupChild(parent, name)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%w: %q", ErrNotFound, name)
	}
	if rec.file == nil {
		return fmt.Errorf("%w: %q", ErrNotRegular, name)
	}
	if err := unsupportedFile(rec.file); err != nil {
		return err
	}
	t, err := v.begin()
	if err != nil {
		return err
	}
	defer v.abortOnErr(&err)
	if err := t.removeFile(parent, name, rec.file, false); err != nil {
		return err
	}
	v.bumpWriteCount()
	return t.commit()
}

// DeleteDir removes the empty directory at path.
func (v *Volume) DeleteDir(p string) (err error) {
	if err := v.mutable(); err != nil {
		return err
	}
	parent, name, err := v.resolveParent(p)
	if err != nil {
		return err
	}
	rec, found, err := v.lookupChild(parent, name)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%w: %q", ErrNotFound, name)
	}
	if rec.folder == nil {
		return fmt.Errorf("%w: %q", ErrNotDirectory, name)
	}
	children, err := v.catalogTree.listChildren(rec.folder.folderID)
	if err != nil {
		return err
	}
	if len(children) > 0 {
		return fmt.Errorf("%w: %q", ErrNotEmpty, name)
	}
	t, err := v.begin()
	if err != nil {
		return err
	}
	defer v.abortOnErr(&err)
	if err := t.removeAllAttrs(rec.folder.folderID); err != nil {
		return err
	}
	if _, err := t.cw.deleteRecord(catalogKey{parentID: parent, name: name}); err != nil {
		return err
	}
	if _, err := t.cw.deleteRecord(catalogKey{parentID: rec.folder.folderID, name: ""}); err != nil {
		return err
	}
	v.incFolderCount(-1)
	if err := t.adjustParentValence(parent, -1, -1); err != nil {
		return err
	}
	v.bumpWriteCount()
	return t.commit()
}

// Rename moves/renames oldPath to newPath. Both parents must exist; newPath
// must not already exist. The data fork and CNID are preserved (catalog key
// change + thread parent/name update).
func (v *Volume) Rename(oldPath, newPath string) (err error) {
	if err := v.mutable(); err != nil {
		return err
	}
	oparent, oname, err := v.resolveParent(oldPath)
	if err != nil {
		return err
	}
	nparent, nname, err := v.resolveParent(newPath)
	if err != nil {
		return err
	}
	rec, found, err := v.lookupChild(oparent, oname)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%w: %q", ErrNotFound, oname)
	}
	if _, exists, err := v.lookupChild(nparent, nname); err != nil {
		return err
	} else if exists {
		return fmt.Errorf("%w: %q", ErrExists, nname)
	}
	t, err := v.begin()
	if err != nil {
		return err
	}
	defer v.abortOnErr(&err)
	var cnid uint32
	var isDir bool
	switch {
	case rec.file != nil:
		cnid = rec.file.fileID
	case rec.folder != nil:
		cnid = rec.folder.folderID
		isDir = true
	default:
		return fmt.Errorf("%w: %q", ErrCorrupt, oname)
	}
	// Re-fetch the raw record body so we re-insert it verbatim under the new
	// key. We rebuild it from the decoded record by re-encoding the full leaf
	// record bytes captured via lookupRecordBytes.
	body, ok, err := v.recordBody(oparent, oname)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: %q", ErrNotFound, oname)
	}
	// Delete old key + old thread, insert new key + new thread.
	if _, err := t.cw.deleteRecord(catalogKey{parentID: oparent, name: oname}); err != nil {
		return err
	}
	if _, err := t.cw.deleteRecord(catalogKey{parentID: cnid, name: ""}); err != nil {
		return err
	}
	newKey := encodeCatalogKey(nparent, nname)
	if err := t.cw.insertRecord(assembleCatalogRecord(newKey, body)); err != nil {
		return err
	}
	var threadRec []byte
	if isDir {
		threadRec = encodeFolderThreadRecord(nparent, nname)
	} else {
		threadRec = encodeFileThreadRecord(nparent, nname)
	}
	if err := t.cw.insertRecord(assembleCatalogRecord(encodeCatalogKey(cnid, ""), threadRec)); err != nil {
		return err
	}
	if oparent != nparent {
		var fd int32
		if isDir {
			fd = 1
		}
		if err := t.adjustParentValence(oparent, -1, -fd); err != nil {
			return err
		}
		if err := t.adjustParentValence(nparent, +1, +fd); err != nil {
			return err
		}
	}
	v.bumpWriteCount()
	return t.commit()
}

// recordBody returns the raw catalog record data (after the key) for
// (parent,name) so Rename can re-key it verbatim.
func (v *Volume) recordBody(parent uint32, name string) ([]byte, bool, error) {
	leaf, err := v.catalogTree.findLeaf(catalogKey{parentID: parent, name: name})
	if err != nil {
		return nil, false, err
	}
	var steps leafWalk
	for leaf != 0 {
		nd, err := v.catalogTree.readNode(leaf)
		if err != nil {
			return nil, false, err
		}
		for _, r := range nd.records {
			k, ok := keyFromRecord(r)
			if !ok {
				continue
			}
			if k.parentID == parent && v.catalogTree.nameEqual(k.name, name) {
				data, ok := recordData(r)
				if !ok {
					return nil, false, ErrCorrupt
				}
				return append([]byte(nil), data...), true, nil
			}
			if k.parentID > parent {
				return nil, false, nil
			}
		}
		leaf = leafStep(v.catalogTree, leaf, nd.desc.FLink, &steps)
	}
	return nil, false, steps.err
}

// --- optional capabilities ---

// Symlink creates a symbolic link at linkPath pointing at target. HFS+ stores
// the target as the data fork of an S_IFLNK file.
func (v *Volume) Symlink(target, linkPath string) (err error) {
	if err := v.mutable(); err != nil {
		return err
	}
	parent, name, err := v.resolveParent(linkPath)
	if err != nil {
		return err
	}
	if _, found, err := v.lookupChild(parent, name); err != nil {
		return err
	} else if found {
		return fmt.Errorf("%w: %q", ErrExists, name)
	}
	t, err := v.begin()
	if err != nil {
		return err
	}
	// The same refusal as putFile, before the target block is written: a link is a
	// new file (two catalog records) with a one-block data fork at most.
	bs := int64(v.vh.BlockSize)
	if err := t.roomFor(uint32((int64(len(target))+bs-1)/bs), 2); err != nil {
		v.abort()
		return err
	}
	defer v.abortOnErr(&err)
	mode := uint16(sIFLNK) | 0o777
	if err := t.createFile(parent, name, []byte(target), mode, nil); err != nil {
		return err
	}
	v.bumpWriteCount()
	return t.commit()
}

// Truncate resizes the regular file at path to newSize bytes. Growing
// reallocates a larger contiguous run (zero-filled); shrinking reallocates a
// smaller run. Both rewrite the file's single inline extent.
func (v *Volume) Truncate(p string, newSize int64) error {
	if err := v.mutable(); err != nil {
		return err
	}
	if newSize < 0 {
		return fmt.Errorf("%w: negative size", ErrCorrupt)
	}
	parent, name, err := v.resolveParent(p)
	if err != nil {
		return err
	}
	rec, found, err := v.lookupChild(parent, name)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%w: %q", ErrNotFound, name)
	}
	if rec.file == nil {
		return fmt.Errorf("%w: %q", ErrNotRegular, name)
	}
	if err := unsupportedFile(rec.file); err != nil {
		return err
	}
	// newSize is the caller's number: refuse what the volume cannot hold BEFORE
	// allocating a buffer of that size (Truncate(p, 1<<40) was a memory bomb).
	// The resized copy is written beside the old one (putFile), so it must fit
	// in the free blocks alone.
	bs := int64(v.vh.BlockSize)
	need := newSize/bs + min(newSize%bs, 1)
	free, err := v.freeBlocks()
	if err != nil {
		return err
	}
	if need > int64(free) {
		return fmt.Errorf("%w: %d bytes need %d blocks, %d free", ErrNoSpace, newSize, need, free)
	}
	// Read existing content, resize, rewrite via overwrite.
	old, err := v.dataForkFor(rec.file)
	if err != nil {
		return err
	}
	content, err := old.readAll()
	if err != nil {
		return err
	}
	if int64(len(content)) > newSize {
		content = content[:newSize]
	} else if int64(len(content)) < newSize {
		content = append(content, make([]byte, newSize-int64(len(content)))...)
	}
	mode := rec.file.permMode
	if mode == 0 {
		mode = modeFileDefault
	}
	defer v.beginScope()()
	return v.putFile(parent, name, rec.file, content, mode)
}

// Label returns the volume label (the root folder's name in the catalog), or ""
// if the catalog cannot be read. LabelErr says why.
func (v *Volume) Label() string {
	label, _ := v.LabelErr()
	return label
}

// LabelErr returns the volume label (the root folder's name in the catalog). A
// catalog that cannot be read, whose leaf chain is cyclic or longer than the
// tree, or that has no root folder record is an error, never an empty label.
func (v *Volume) LabelErr() (string, error) {
	// The root folder record is keyed (parent=1, name=label).
	leaf, err := v.catalogTree.findLeaf(catalogKey{parentID: cnidRootParent})
	if err != nil {
		return "", err
	}
	var steps leafWalk
	for leaf != 0 {
		nd, err := v.catalogTree.readNode(leaf)
		if err != nil {
			return "", err
		}
		for _, r := range nd.records {
			k, ok := keyFromRecord(r)
			if !ok {
				continue
			}
			if k.parentID == cnidRootParent {
				return k.name, nil
			}
			if k.parentID > cnidRootParent {
				return "", errRootMissing
			}
		}
		leaf = leafStep(v.catalogTree, leaf, nd.desc.FLink, &steps)
	}
	if steps.err != nil {
		return "", steps.err
	}
	return "", errRootMissing
}

// errRootMissing reports a catalog with no root folder record (parent=1).
var errRootMissing = fmt.Errorf("%w: root folder record missing", ErrCorrupt)

// SetLabel renames the volume. The label lives as the root folder's catalog
// key (parent=1, name=label); SetLabel rewrites that key (and the root thread
// name) and is reflected by the reader and by macOS.
func (v *Volume) SetLabel(label string) (err error) {
	if err := v.mutable(); err != nil {
		return err
	}
	label = strings.TrimSpace(label)
	if label == "" {
		return fmt.Errorf("%w: empty label", ErrCorrupt)
	}
	if utf16Len(label) > 255 {
		return fmt.Errorf("%w: label too long", ErrCorrupt)
	}
	old, err := v.LabelErr()
	if err != nil {
		return err
	}
	if old == label {
		return nil
	}
	t, err := v.begin()
	if err != nil {
		return err
	}
	defer v.abortOnErr(&err)
	// Fetch the root folder record body, re-key it, and rewrite the root
	// thread's nodeName.
	body, ok, err := v.recordBody(cnidRootParent, old)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: root folder record missing", ErrCorrupt)
	}
	if _, err := t.cw.deleteRecord(catalogKey{parentID: cnidRootParent, name: old}); err != nil {
		return err
	}
	if _, err := t.cw.deleteRecord(catalogKey{parentID: cnidRootFolder, name: ""}); err != nil {
		return err
	}
	if err := t.cw.insertRecord(assembleCatalogRecord(encodeCatalogKey(cnidRootParent, label), body)); err != nil {
		return err
	}
	threadRec := encodeFolderThreadRecord(cnidRootParent, label)
	if err := t.cw.insertRecord(assembleCatalogRecord(encodeCatalogKey(cnidRootFolder, ""), threadRec)); err != nil {
		return err
	}
	v.bumpWriteCount()
	return t.commit()
}

func utf16Len(s string) int { return len(utf16.Encode([]rune(s))) }

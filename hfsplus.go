// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

package hfsplus

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	filesystem "github.com/go-filesystems/interface"
)

// Unix mode type bits used when synthesising a Stat mode for entries whose
// BSD info is absent.
const (
	sIFDIR = 0x4000
	sIFREG = 0x8000
	sIFLNK = 0xA000

	modeDirDefault  = sIFDIR | 0o755
	modeFileDefault = sIFREG | 0o644
)

// File type codes for filesystem.DirEntry.FileType.
const (
	ftRegular = 1
	ftDir     = 2
	ftSymlink = 7
)

// Volume is an opened HFS+ (or HFSX) volume. When opened read-only (Open /
// OpenFile) the mutating methods return ErrReadOnly. When opened writable
// (OpenWritable / OpenFileWritable / Format) the image is read and written in
// place: nothing but the structures one mutation touches is held in memory, and
// each mutation writes only the sectors it changed (see store.go).
type Volume struct {
	rs          io.ReaderAt
	size        int64
	vh          *volumeHeader
	catalogTree *btree
	extentsTree *btree
	// extentsErr is why a non-empty extents file could not be opened; a writable
	// handle refuses to exist with it (see openTrees).
	extentsErr error
	// attrsTree is the attributes B-tree (nil when the volume has none);
	// attrsErr is why it could not be opened. Neither fails the open: the
	// extended-attribute calls report it, and so does every call that must
	// update or delete attribute records (DeleteFile, DeleteDir). An overwrite
	// or a Truncate keeps the records and never reads the tree.
	attrsTree *btree
	attrsErr  error
	closer    io.Closer

	// wr is set for a writable volume.
	wr bool
	// img is the optional in-memory image of OpenWritable (nil for a file-backed
	// volume): the store mirrors every write into it, so Bytes() stays current.
	img []byte
	// under is the image as it is on the backing store; rs is under with the
	// current transaction's regions laid over it (writable volumes only).
	under io.ReaderAt
	// extentsWriter is the active extents-overflow tree writer during a
	// mutation; the catalog-fork growth path spills its extents through it.
	// Bound by txn.begin and cleared on commit.
	extentsWriter *extentsWriter
	// wa is the optional backing store the write path writes to. nil for purely
	// in-memory writable volumes (OpenWritable on a []byte).
	wa io.WriterAt

	// Transaction state, see store.go.
	regions     map[int64]*region
	regionBytes int64
	werr        error // first error of a setter that cannot return one
	dataDirty   bool  // file data was written since the last fsync

	// File data staged for the journal commit (journal_data.go): jdata are the
	// candidates for small data, jforced the blocks the revoke rule forces into the
	// transaction; dataSpilled: the bound was passed, later data goes in place.
	jdata, jforced           []writeRun
	jdataBytes, jforcedBytes int64
	dataSpilled              bool
	// Group commit at Lazy on a journaled volume (journal_group.go): grp holds the
	// absorbed commits until they are flushed as one transaction; jfreed the blocks
	// the commit in progress freed.
	grp    *jgroup
	jfreed []span
	// scopeBase, non-nil inside a public mutation that commits more than once
	// (beginScope): the group as it was before the mutation's first commit.
	scopeBase *jgroup
	// cleanOnDisk: the volume was cleanly unmounted when opened, so flush brackets
	// every commit with the unmounted bit cleared, then set again.
	cleanOnDisk bool
	// durability, held, restore*, unsynced: see durability.go. held: the dirty
	// mark is on the medium and the clean marks (restore*) are due at settle;
	// unsynced: sectors were written since the last fsync.
	durability                         Durability
	held, unsynced                     bool
	restoreUnmounted, restoreJournaled bool
	// altCleanOnDisk and restoreAltUnmounted are cleanOnDisk and restoreUnmounted
	// for the alternate header, which can disagree with the primary.
	altCleanOnDisk, restoreAltUnmounted bool
	// failed is the error of the write or fsync that failed; every later mutation
	// is refused with ErrVolumeFailed (see there).
	failed error
	// closed: Close was called; mutations return ErrClosed.
	closed bool
	// jw is the journal writer, nil unless journal writes are on: the writable opens
	// call EnableJournalWrites and keep the reason it refused in jwReason.
	jw       *journalWriter
	jwReason error
	// clock, when set by SetClock, stamps every date a mutation writes; nil
	// leaves the package's wall clock.
	clock func() time.Time
	// altOff is the offset of the alternate volume header (see enableWrites).
	altOff int64
	// touched: the flush in progress has begun writing (a failure now leaves the
	// disk in an unknown state, unlike one before the first write).
	touched bool
	// reconciled: freeBlocks has been checked against the bitmap (first write).
	reconciled bool
	cacheOn    bool
	rcMu       sync.Mutex
	rcache     map[int64][]byte
}

// writable reports whether the volume was opened for writing.
func (v *Volume) writable() bool { return v.wr }

// mutable is the check every mutator starts with: ErrReadOnly for a read-only
// volume, ErrVolumeFailed once a write to the backing store has failed.
func (v *Volume) mutable() error {
	if !v.wr {
		return ErrReadOnly
	}
	if v.closed {
		return ErrClosed
	}
	if v.failed != nil {
		return fmt.Errorf("%w: %v", ErrVolumeFailed, v.failed)
	}
	return nil
}

var _ filesystem.Filesystem = (*Volume)(nil)

// Open parses an HFS+ volume from rs. The caller retains ownership of rs unless
// it implements io.Closer (then Close releases it). Pass size = -1 if unknown.
//
// WithJournalReplay serves a journaled volume whose journal holds transactions
// as macOS would see it after replaying them, read-only and without writing
// anything to rs.
func Open(rs io.ReaderAt, size int64, opts ...OpenOption) (*Volume, error) {
	var cfg openConfig
	for _, o := range opts {
		o(&cfg)
	}
	vh, err := readVolumeHeader(rs)
	if err != nil {
		return nil, err
	}
	orig := rs
	if cfg.replayJournal {
		view, replayed, err := replayedView(rs, size, vh)
		if err != nil {
			return nil, err
		}
		if replayed {
			// The replayed blocks include the volume header.
			if vh, err = readVolumeHeader(view); err != nil {
				return nil, err
			}
			rs = view
		}
	}
	v := &Volume{rs: rs, size: size, vh: vh}
	if c, ok := orig.(io.Closer); ok {
		v.closer = c
	}
	if err := v.openTrees(); err != nil {
		return nil, err
	}
	return v, nil
}

// OpenOption configures Open and OpenFile.
type OpenOption func(*openConfig)

type openConfig struct{ replayJournal bool }

// WithJournalReplay makes Open replay a non-empty journal in memory (see
// replay.go). The volume stays read-only and the backing store is not written.
// OpenWritable and its variants replay such a journal onto the store instead
// (replay_write.go), and return ErrJournaled when they cannot do it safely.
// The size passed to Open must be known (not -1). A journal the replayer
// refuses makes Open fail with ErrJournalReplay.
func WithJournalReplay() OpenOption { return func(c *openConfig) { c.replayJournal = true } }

// openTrees (re)builds the extents-overflow and catalog B-trees from the
// current volume header. The extents tree is opened first (from its inline
// extents) so the catalog fork — which may have spilled past its eight inline
// extents — can resolve its full extent list through it.
func (v *Volume) openTrees() error {
	v.extentsTree, v.extentsErr = nil, nil
	if ef := newSpecialFork(v, v.vh.ExtentsFile); ef.size > 0 {
		bt, err := openBTree(ef)
		if err == nil {
			v.extentsTree = bt
		} else {
			v.extentsErr = fmt.Errorf("extents tree: %w", err)
		}
	}
	// If the extents file itself spilled past its inline extents, re-resolve it
	// through the (now-open) extents tree and reopen.
	if v.extentsTree != nil && extentsForkNeedsOverflow(v.vh.ExtentsFile) {
		ef, err := newSpecialForkResolved(v, kHFSExtentsFileID, v.vh.ExtentsFile)
		if err == nil {
			var bt *btree
			if bt, err = openBTree(ef); err == nil {
				v.extentsTree = bt
			}
		}
		if err != nil {
			v.extentsErr = fmt.Errorf("extents tree: %w", err)
		}
	}
	// A read-only handle serves what the first extents it can read cover. A
	// writable one must not: a write that reports success would leave a volume
	// that cannot take the next one (review of PR #113).
	if v.wr && v.extentsErr != nil {
		return v.extentsErr
	}
	cf, err := newSpecialForkResolved(v, kHFSCatalogFileID, v.vh.CatalogFile)
	if err != nil {
		return err
	}
	if cf.size == 0 {
		return fmt.Errorf("%w: empty catalog file", ErrCorrupt)
	}
	bt, err := openBTree(cf)
	if err != nil {
		return err
	}
	v.catalogTree = bt
	v.attrsTree, v.attrsErr = nil, nil
	if v.vh.AttributesFile.LogicalSize > 0 {
		af, err := newSpecialForkResolved(v, kHFSAttributesFileID, v.vh.AttributesFile)
		if err == nil {
			v.attrsTree, err = openBTree(af)
		}
		if err != nil {
			v.attrsTree, v.attrsErr = nil, fmt.Errorf("attributes tree: %w", err)
		}
	}
	return nil
}

// extentsForkNeedsOverflow reports whether a special file's inline extents do
// not cover its total blocks (so a continuation lives in the overflow tree).
func extentsForkNeedsOverflow(fd forkData) bool {
	var covered uint32
	for _, e := range fd.Extents {
		covered += e.BlockCount
	}
	return covered < fd.TotalBlocks
}

// OpenFile opens the image at path read-only.
func OpenFile(path string, opts ...OpenOption) (*Volume, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("hfsplus: open %s: %w", path, err)
	}
	return openHandle(f, path, opts...)
}

// openHandle opens the volume in the already-opened f, which it closes on failure.
func openHandle(f *os.File, path string, opts ...OpenOption) (*Volume, error) {
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("hfsplus: stat %s: %w", path, err)
	}
	v, err := Open(f, st.Size(), opts...)
	if err != nil {
		f.Close()
		return nil, err
	}
	return v, nil
}

// OpenWritable opens an HFS+ image held entirely in img for read/write. The
// volume edits img in place; callers can retrieve the mutated bytes with
// Bytes() or, if wa is non-nil, flush them with Sync. Pass wa = nil for a
// purely in-memory writable volume.
//
// A journaled volume whose journal holds transactions and whose lastMountedVersion
// is 'HFSJ' is replayed first (replay_write.go): the blocks, a barrier, the empty
// journal header, a barrier. If wa is non-nil the replay is written to it too.
func OpenWritable(img []byte, wa io.WriterAt) (*Volume, error) {
	if err := replayPending(&journalMemStore{img: img, wa: wa}, int64(len(img))); err != nil {
		return nil, err
	}
	v, err := Open(bytesReaderAt(img), int64(len(img)))
	if err != nil {
		return nil, err
	}
	// The write path bypasses the journal, so a journal holding transactions
	// would be replayed by macOS over what is written here (go-filesystems/
	// hfsplus#29 asked about this): replayPending emptied it, or refused.
	if _, err := checkJournal(img, v.vh); err != nil {
		return nil, err
	}
	if err := v.enableWrites(bytesReaderAt(img), int64(len(img)), false); err != nil {
		return nil, err
	}
	v.img = img
	v.wa = wa
	v.autoJournal()
	return v, nil
}

// ErrVolumeSize is returned by the writable opens when the size given for the
// image does not fit the volume it holds: smaller than the volume says it is, or
// with no volume header where the alternate header must be. Nothing is written
// in that case; a write at the wrong place would land inside the volume.
var ErrVolumeSize = errors.New("hfsplus: image size does not match the volume")

// enableWrites turns a freshly opened volume into a writable one over under.
//
// Apple TN1150, "Volume Header": the alternate volume header is "stored starting
// 1024 bytes before the end of the volume", and the volume is totalBlocks
// allocation blocks of blockSize bytes. So the alternate header is at
// totalBlocks*blockSize - 1024, wherever the file ends: bytes after the volume
// (a file longer than the volume) are not part of it. The image must be at least
// that long, and the signature of a volume header must sit at that offset, or
// the writes of a commit would land in the wrong place. (A volume wrapped in an
// HFS wrapper, where the embedded volume's end is not the file's, is not
// supported: its signature at offset 1024 is the wrapper's, and Open refuses it.)
func (v *Volume) enableWrites(under io.ReaderAt, size int64, cache bool) error {
	volEnd, err := checkWritableExtent(under, size, v.vh)
	if err != nil {
		return err
	}
	if err := checkJournalPlacement(under, size, v.vh); err != nil {
		return err
	}
	if v.extentsErr != nil {
		return v.extentsErr
	}
	v.altOff = volEnd - 1024
	v.wr = true
	v.under = under
	v.size = size
	v.rs = overlayReader{v}
	v.cleanOnDisk = v.vh.Attributes&kHFSVolumeUnmountedBit != 0
	// The alternate header can say clean while the primary does not (a crash between
	// the two dirty-mark writes, or an OS that does not rewrite it): a commit must
	// then still mark it dirty, and give it back as it found it.
	var altAttr [4]byte
	if _, err := under.ReadAt(altAttr[:], v.altOff+vhAttributes); err != nil {
		return fmt.Errorf("%w: read the alternate header: %v", ErrVolumeSize, err)
	}
	v.altCleanOnDisk = binary.BigEndian.Uint32(altAttr[:])&kHFSVolumeUnmountedBit != 0
	if cache {
		v.cacheOn = true
		v.rcache = make(map[int64][]byte)
	}
	return nil
}

// checkWritableExtent is the size and alternate-header check of enableWrites,
// returning the volume's end (totalBlocks * blockSize).
func checkWritableExtent(under io.ReaderAt, size int64, vh *volumeHeader) (volEnd int64, err error) {
	volEnd = int64(vh.TotalBlocks) * int64(vh.BlockSize)
	alt := volEnd - 1024
	if size < volEnd || alt < volumeHeaderOffset+512 {
		return 0, fmt.Errorf("%w: %d bytes given, the volume is %d blocks of %d bytes", ErrVolumeSize, size, vh.TotalBlocks, vh.BlockSize)
	}
	var sig [2]byte
	if _, err := under.ReadAt(sig[:], alt); err != nil || binary.BigEndian.Uint16(sig[:]) != vh.Signature {
		return 0, fmt.Errorf("%w: no volume header at the alternate location %d", ErrVolumeSize, alt)
	}
	return volEnd, nil
}

// OpenFileWritable opens the image at path for read/write, in place: the image
// is not copied into memory. Each mutation reads what it needs from the file and
// writes back only what it changed (see store.go); the mutators sync as they go.
func OpenFileWritable(path string) (*Volume, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("hfsplus: open %s: %w", path, err)
	}
	return openWritableHandle(f, path)
}

// openWritableHandle opens the volume in the already-opened f for read/write; f is
// closed on failure and, on success, by Volume.Close.
func openWritableHandle(f *os.File, path string) (*Volume, error) {
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("hfsplus: stat %s: %w", path, err)
	}
	v, err := OpenWritableAt(f, st.Size())
	if err != nil {
		f.Close()
		return nil, err
	}
	// The volume opened the file itself, so Close releases it.
	v.closer = f
	return v, nil
}

// ReadWriteSyncerAt is the store OpenWritableAt reads and writes in place: an
// *os.File satisfies it, and so does a block device or any other random-access
// store. Sync is part of it because the order in which a commit reaches the
// medium (data, then B-tree and bitmap sectors, then the headers) is only a
// guarantee if each stage is made durable before the next begins.
type ReadWriteSyncerAt interface {
	io.ReaderAt
	io.WriterAt
	Sync() error
}

// OpenWritableAt opens the size-byte HFS+ image held by rw for read/write, in
// place, exactly as OpenFileWritable does: no copy of the image is made, a
// journaled volume whose journal holds transactions is replayed first if its
// lastMountedVersion is 'HFSJ' (replay_write.go) and refused with ErrJournaled if
// it is not, and every mutation reads what it needs from rw and writes back only what it
// changed (see store.go).
//
// It exists so a caller that already holds the image open -- an *os.File it
// opened itself, with the checks it needs (an os.Root, O_NOFOLLOW, a descriptor
// passed in) -- is not made to reopen it by name, which another process can
// swap in between.
//
// Ownership: rw belongs to the caller. Volume.Close does NOT close it, even if
// it implements io.Closer; the caller closes it, after the last use of the
// Volume and not before (the Volume reads and writes through it until then).
// size is the number of bytes of the image (the volume's alternate header is
// 1024 bytes before its end), usually the file's size; it must be positive. Use
// only one writable Volume at a time over a store: two would each keep their own
// view of it.
func OpenWritableAt(rw ReadWriteSyncerAt, size int64) (*Volume, error) {
	if rw == nil || size <= 0 {
		return nil, fmt.Errorf("hfsplus: OpenWritableAt: need a store and a positive size (got %d)", size)
	}
	if err := replayPending(rw, size); err != nil {
		return nil, err
	}
	v, err := Open(rw, size)
	if err != nil {
		return nil, err
	}
	v.closer = nil // Open took rw's Close for its own; it is the caller's
	// The write path bypasses the journal; see OpenWritable.
	if _, err := checkJournalAt(rw, size, v.vh); err != nil {
		return nil, err
	}
	if err := v.enableWrites(rw, size, true); err != nil {
		return nil, err
	}
	v.wa = rw
	v.autoJournal()
	return v, nil
}

// Bytes returns the current (possibly mutated) image bytes of a volume opened
// with OpenWritable over a []byte, or nil for any other volume (read-only, or
// file-backed, which holds no copy of the image). The slice aliases the
// volume's buffer; copy it if you need a stable snapshot. On a journaled volume at
// DurabilityLazy the commits not yet written (the open group, journal_group.go) are
// flushed first, as one journal transaction, so the image is current; a failure of
// that flush latches like any other write failure and shows in the next call that
// returns an error.
func (v *Volume) Bytes() []byte {
	if v.img != nil && v.wr && !v.closed && v.failed == nil && v.grp != nil {
		if err := v.flushGroup(); err != nil {
			v.failed = err
		}
	}
	return v.img
}

// Sync makes what the volume has written durable. Every mutator has already
// written its changes (data, then B-trees and bitmap, then the alternate and the
// primary volume header, with an fsync after each stage), so this is a final
// fsync; it is a no-op for read-only or purely in-memory volumes.
//
// Over a writable backing store that has no Sync of its own (an OpenWritable wa
// that is a bare io.WriterAt), nothing can be made durable and Sync returns
// ErrSyncUnsupported instead of nil (it used to say nil, which a fsync-failure
// latch above could not tell from a real flush). A volume with no backing
// store (wa nil, the caller reads Bytes) or opened read-only still returns nil.
// Close, SetDurability and Batch settle through sync, which keeps that
// supported no-Sync path working.
func (v *Volume) Sync() error {
	if err := v.sync(); err != nil {
		return err
	}
	if v.wa != nil && v.wr && !v.closed {
		if _, ok := v.wa.(interface{ Sync() error }); !ok {
			return ErrSyncUnsupported
		}
	}
	return nil
}

// ErrSyncUnsupported is what Sync returns when the volume's backing store is
// writable but has no Sync of its own. It wraps errors.ErrUnsupported, the way
// fsync(2) answers EINVAL for an object that cannot be synchronised. A caller
// that only wants the data written, not durable, may treat
// errors.Is(err, ErrSyncUnsupported) as success.
var ErrSyncUnsupported = fmt.Errorf("hfsplus: the backing store has no Sync, so durability cannot be promised: %w", errors.ErrUnsupported)

// sync is the settle-and-latch body of Sync, without the unsupported check.
func (v *Volume) sync() error {
	// No test of v.wr here: on a volume that was not opened for writing, failed,
	// held, unsynced, jw, grp and wa are all unset (only enableWrites and the
	// mutators set them), so settle reaches fsync with no writer and returns nil
	// without touching anything (TestSyncReadOnlyIsANoOp).
	if v.failed != nil {
		// A write or fsync failed earlier. A retried fsync may succeed (the
		// kernel reports an error once, then forgets it: fsyncgate) without the
		// data that failed being on the medium, so answering nil would tell a
		// caller its data is durable. The failure stays latched until reopen.
		return fmt.Errorf("%w: %v", ErrVolumeFailed, v.failed)
	}
	if err := v.settle(); err != nil {
		v.failed = err
		return err
	}
	return nil
}

// reopen rebuilds the parsed view (volume header + catalog/extents trees) from
// the current image bytes after a mutation rewrote on-disk structures.
func (v *Volume) reopen() error {
	vh, err := readVolumeHeader(v.rs)
	if err != nil {
		return err
	}
	v.vh = vh
	return v.openTrees()
}

// bytesReaderAt is a minimal io.ReaderAt over a byte slice (avoids importing
// bytes for a one-method shim and lets the writable volume re-bind to a live
// image buffer).
type bytesReaderAt []byte

func (b bytesReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off >= int64(len(b)) {
		return 0, io.EOF
	}
	n := copy(p, b[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// VolumeHeader exposes the decoded volume header (owned by Volume).
func (v *Volume) VolumeHeader() *volumeHeader { return v.vh }

// CaseSensitive reports whether the volume is HFSX with binary key comparison.
func (v *Volume) CaseSensitive() bool {
	return v.catalogTree != nil && v.catalogTree.header.KeyCompare == keyCompareBinary
}

// Close releases the backing handle if Volume opened one.
//
// After Close a writable volume refuses every mutation with ErrClosed, and its
// cache and edit state are dropped. A store given to OpenWritableAt is not
// closed (it is the caller's).
func (v *Volume) Close() error {
	var serr error
	if v.wr && !v.closed && v.failed == nil && v.grp != nil {
		// Group commit: the accumulated commits become one transaction first.
		if err := v.flushGroup(); err != nil {
			v.failed = err
			serr = err
		}
	}
	if v.wr && !v.closed && v.failed == nil && v.journaling() {
		// Journal writes: empty the journal and put the clean mark back.
		if err := v.closeJournal(); err != nil {
			v.failed = err
			serr = err
		}
	}
	if v.wr && !v.closed && (v.held || v.unsynced || v.failed != nil) {
		// DurabilityMounted / DurabilityLazy: make the writes durable and put the
		// clean marks back. A failed volume, at any level (a strict commit that
		// failed mid-write holds nothing, but is not consistent), gets Sync's
		// latched ErrVolumeFailed.
		serr = errors.Join(serr, v.sync())
	}
	if v.wr {
		v.closed = true
		v.discard()
		v.rcMu.Lock()
		v.rcache = nil
		v.rcMu.Unlock()
		v.cacheOn = false
	}
	if v.closer != nil {
		return errors.Join(serr, v.closer.Close())
	}
	return serr
}

// resolved is the outcome of a path lookup: the matching catalog record plus
// the CNID it resolves to.
type resolved struct {
	rec  catalogRecord
	cnid uint32
}

// splitPath normalises an absolute path into its non-empty, non-"." parts.
func splitPath(p string) []string {
	out := make([]string, 0, 8)
	for _, s := range strings.Split(p, "/") {
		if s == "" || s == "." {
			continue
		}
		out = append(out, s)
	}
	return out
}

// lookupPath resolves an absolute path to a catalog record, walking from the
// root folder (CNID 2) one component at a time.
func (v *Volume) lookupPath(path string) (resolved, error) {
	parts := splitPath(path)
	if len(parts) == 0 {
		// The root directory itself.
		return resolved{
			rec:  catalogRecord{recType: recordFolder, folder: &catalogFolder{folderID: cnidRootFolder}},
			cnid: cnidRootFolder,
		}, nil
	}
	parent := uint32(cnidRootFolder)
	var last catalogRecord
	for i, name := range parts {
		rec, found, err := v.catalogTree.lookup(catalogKey{parentID: parent, name: name})
		if err != nil {
			return resolved{}, err
		}
		if !found {
			return resolved{}, fmt.Errorf("%w: %q", ErrNotFound, name)
		}
		last = rec
		switch {
		case rec.folder != nil:
			parent = rec.folder.folderID
		case rec.file != nil:
			if i != len(parts)-1 && isDirHardLink(rec.file) {
				// A directory, but reached through a link this package does
				// not resolve (issue #94).
				return resolved{}, fmt.Errorf("%w: directory hard link %q", ErrUnsupported, name)
			}
			if i != len(parts)-1 {
				return resolved{}, fmt.Errorf("%w: %q", ErrNotDirectory, name)
			}
			parent = rec.file.fileID
		default:
			return resolved{}, fmt.Errorf("%w: %q", ErrCorrupt, name)
		}
	}
	return resolved{rec: last, cnid: parent}, nil
}

// ListDir enumerates the directory at path.
func (v *Volume) ListDir(path string) ([]filesystem.DirEntry, error) {
	r, err := v.lookupPath(path)
	if err != nil {
		return nil, err
	}
	if r.rec.file != nil && isDirHardLink(r.rec.file) {
		// A directory, but one reached through a link this package does not
		// resolve: unsupported, not "not a directory" (the same answer as a
		// path that goes through one).
		return nil, fmt.Errorf("%w: directory hard link %s", ErrUnsupported, path)
	}
	if r.rec.folder == nil {
		return nil, fmt.Errorf("%w: %s", ErrNotDirectory, path)
	}
	children, err := v.catalogTree.listChildren(r.rec.folder.folderID)
	if err != nil {
		return nil, err
	}
	out := make([]filesystem.DirEntry, 0, len(children))
	for _, c := range children {
		var (
			ftype uint8
			inode uint64
		)
		switch {
		case c.rec.folder != nil:
			ftype = ftDir
			inode = uint64(c.rec.folder.folderID)
		case c.rec.file != nil:
			ftype = ftRegular
			inode = uint64(c.rec.file.fileID)
			if isSymlinkMode(c.rec.file.permMode) {
				ftype = ftSymlink
			}
			if isDirHardLink(c.rec.file) {
				ftype = ftDir
			}
		default:
			continue
		}
		out = append(out, filesystem.NewDirEntry(inode, c.key.name, ftype))
	}
	return out, nil
}

// Stat resolves path and returns mode, size, and the CNID as a pseudo-inode.
func (v *Volume) Stat(path string) (filesystem.Stat, error) {
	r, err := v.lookupPath(path)
	if err != nil {
		return nil, err
	}
	switch {
	case r.rec.folder != nil:
		mode := r.rec.folder.permMode
		if mode == 0 {
			mode = modeDirDefault
		}
		return filesystem.NewStat(mode, 0, uint64(r.rec.folder.folderID)), nil
	case r.rec.file != nil:
		// A compressed file's size is in its decmpfs header and a hard link's
		// in its inode; the data fork of either says 0 (issue #94).
		if err := unsupportedFile(r.rec.file); err != nil {
			return nil, err
		}
		mode := r.rec.file.permMode
		if mode == 0 {
			mode = modeFileDefault
		}
		return filesystem.NewStat(mode, r.rec.file.dataFork.LogicalSize, uint64(r.rec.file.fileID)), nil
	}
	return nil, fmt.Errorf("%w: %s", ErrCorrupt, path)
}

// dataForkFor builds a fork reader for the data fork of a catalog file,
// resolving inline + overflow extents.
func (v *Volume) dataForkFor(cf *catalogFile) (*fork, error) {
	exts, err := v.resolveForkExtents(cf.fileID, forkTypeData, cf.dataFork)
	if err != nil {
		return nil, err
	}
	return &fork{vol: v, size: int64(cf.dataFork.LogicalSize), extents: exts}, nil
}

// ReadFile returns the full contents of the regular file at path.
func (v *Volume) ReadFile(path string) ([]byte, error) {
	r, err := v.lookupPath(path)
	if err != nil {
		return nil, err
	}
	if r.rec.file == nil {
		return nil, fmt.Errorf("%w: %s", ErrNotRegular, path)
	}
	if err := unsupportedFile(r.rec.file); err != nil {
		return nil, err
	}
	f, err := v.dataForkFor(r.rec.file)
	if err != nil {
		return nil, err
	}
	return f.readAll()
}

// isDirHardLink reports whether cf is a directory hard link: the file record
// that stands in its parent for a directory inode.
func isDirHardLink(cf *catalogFile) bool {
	return cf.fileType == dirLinkFileType && isHardLink(cf)
}

// refuseHardLinkRecord refuses a metadata edit of the raw catalog record body:
// on a hard-link record the BSD, date and Finder fields belong to the link, not
// to the inode it names (the BSD special/owner words hold the link chain, the
// Finder type and creator mark it as a link), so writing them corrupts the
// chain or turns the link into an empty regular file (issue #94).
func refuseHardLinkRecord(body []byte) error {
	rec, ok := parseCatalogRecord(body)
	if ok && rec.file != nil && isHardLink(rec.file) {
		return fmt.Errorf("%w: hard link", ErrUnsupported)
	}
	return nil
}

// ReadLink returns the target of a symbolic link. HFS+ stores the target as
// the data-fork contents of a file whose BSD mode marks it S_IFLNK.
func (v *Volume) ReadLink(path string) (string, error) {
	r, err := v.lookupPath(path)
	if err != nil {
		return "", err
	}
	if r.rec.file == nil || !isSymlinkMode(r.rec.file.permMode) {
		return "", fmt.Errorf("%w: %s", ErrNotSymlink, path)
	}
	if err := unsupportedFile(r.rec.file); err != nil {
		return "", err
	}
	f, err := v.dataForkFor(r.rec.file)
	if err != nil {
		return "", err
	}
	target, err := f.readAll()
	if err != nil {
		return "", err
	}
	return string(target), nil
}

// isSymlinkMode reports whether a BSD mode value marks a symbolic link.
func isSymlinkMode(mode uint16) bool {
	return mode&0xF000 == sIFLNK
}

// ufCompressed is UF_COMPRESSED (sys/stat.h): the file's data is stored by
// decmpfs in its com.apple.decmpfs extended attribute or its resource fork, and
// its data fork is empty. The bit lives in HFSPlusBSDInfo.ownerFlags, NOT in the
// catalog record's flags: bit 0x0020 there is kHFSHasLinkChainMask
// (hfs_format.h), set on every hard-link record (issue #86).
const ufCompressed = 0x20

// Finder type/creator codes of the hard-link records (TN1150 "Hard Links";
// hfs_format.h kHardLinkFileType, kHFSPlusCreator; hfs_catalog.h kHFSAliasType,
// kHFSAliasCreator). A file hard link is an empty file whose BSD special field
// names an inode in the private metadata directory; a directory hard link
// points the same way at a directory inode.
const (
	hardLinkFileType = 0x686C6E6B // 'hlnk'
	hfsPlusCreator   = 0x6866732B // 'hfs+'
	dirLinkFileType  = 0x66647270 // 'fdrp'
	dirLinkCreator   = 0x4D414353 // 'MACS'
)

// hasLinkChain is kHFSHasLinkChainMask (hfs_format.h) in the catalog record's
// flags.
const hasLinkChain = 0x0020

func isCompressed(cf *catalogFile) bool { return cf.ownerFlags&ufCompressed != 0 }

// isHardLink follows xnu's hfs_catalog.c (cat_lookupbykey,
// getentriesattr_callback): a file hard link is known by its type and creator;
// a directory hard link also needs kHFSHasLinkChainMask, because 'fdrp'/'MACS'
// alone is an ordinary Finder folder alias, which is a regular file.
func isHardLink(cf *catalogFile) bool {
	return (cf.fileType == hardLinkFileType && cf.creator == hfsPlusCreator) ||
		(cf.fileType == dirLinkFileType && cf.creator == dirLinkCreator && cf.flags&hasLinkChain != 0)
}

// unsupportedFile returns ErrUnsupported for a file record whose data fork is
// not its content: a decmpfs-compressed file or a hard link. Reading the data
// fork of either would return empty (or wrong) bytes without an error, and
// rewriting or removing either would leave its decmpfs attribute, resource fork
// or inode link count behind (#90).
func unsupportedFile(cf *catalogFile) error {
	switch {
	case isCompressed(cf):
		return fmt.Errorf("%w: compressed fork", ErrUnsupported)
	case isHardLink(cf):
		return fmt.Errorf("%w: hard link", ErrUnsupported)
	}
	return nil
}

// Mutating methods (WriteFile, MkDir, DeleteFile, DeleteDir, Rename) plus the
// optional Symlinker/Truncater/Labeller capabilities live in write.go. On a
// read-only volume (Open / OpenFile) they return ErrReadOnly; on a writable
// volume (OpenWritable / OpenFileWritable / Format) they edit the image and
// flush via Sync.

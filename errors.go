// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

// Package hfsplus is a pure-Go, CGO-free read/write driver for the HFS+ (Mac
// OS Extended) on-disk format, including its HFSX (case-sensitive) variant.
//
// HFS+ stores every multi-byte field big-endian. The volume header lives at
// byte offset 1024 and carries the block size, block counts, and the special
// fork descriptors for the catalog, extents-overflow, and allocation files.
// File and directory metadata live in the catalog B-tree, keyed by the parent
// CNID plus the UTF-16 node name; file contents are addressed by allocation
// blocks via up to eight inline extents per fork, spilling into the
// extents-overflow B-tree for fragmented files.
//
// The package implements the full shared github.com/go-filesystems/interface
// Filesystem contract:
//
//   - Open / OpenFile open a volume read-only.
//   - OpenWritable / OpenFileWritable open it for read/write, in place: no
//     copy of the image is held, and each mutation writes only what it changed.
//   - Format (and the lower-level Mkfs) lay down a fresh, empty HFS+/HFSX
//     volume in pure Go — no host tooling — that passes fsck_hfs -n clean and
//     mounts read/write on macOS.
//   - WriteFile, MkDir, DeleteFile, DeleteDir, Rename mutate the catalog
//     B-tree (insert/delete with node splitting and tree-height growth),
//     manage the allocation bitmap, and keep the volume-header counters in
//     sync. The optional Labeller (SetLabel), Symlinker (Symlink), and
//     Truncater (Truncate) capabilities are implemented too.
//
// Write paths are validated against the native macOS tooling by the
// *_darwin_test.go suites (fsck_hfs -n reports the volume clean and macOS mounts
// the image read/write and reads the exact files and bytes the Go side wrote, in
// both directions). Those run on a macOS host, not in CI, which has no macOS
// lane; the cross-arch, big-endian (s390x) round-trip runs in pure Go on every
// architecture.
//
// Case-folding: case-insensitive name comparison implements Apple's
// FastUnicodeCompare for the practical character set (ASCII, Latin-1, Latin
// Extended-A, and the ignorable-NUL handling fsck requires) rather than
// embedding the full 8 KiB fold table; exotic case-folding corner cases
// outside that range fall back to identity ordering.
//
// Out of scope (deliberate non-goals, as with the btrfs/xfs siblings):
//
//   - decmpfs compression, resource forks and
//     indirect-node hardlink following are not implemented (extended
//     attributes are: GetXattr, ListXattr, SetXattr, RemoveXattr; a value
//     too large for an inline record is readable but not writable); see the README
//     Status section. A compressed file or a hard-link record is refused with
//     ErrUnsupported by every read or replace of its data fork. Journaling IS implemented: a non-empty HFSJ journal is
//     replayed (WithJournalReplay, and at a writable open) and a journaled
//     volume is written through its journal (EnableJournalWrites). A writable
//     open refuses with ErrJournaled a journal that cannot be verified, one
//     whose transactions are not HFSJ's, and a non-empty journal behind a
//     writer that cannot Sync (its replay could not be ordered).
//
// Fragmented data forks (more than eight extents), catalog and
// extents-overflow B-tree growth, and node-underflow rebalancing/merging on
// delete ARE implemented: a written fork fills its eight inline extents and
// spills the remainder into the extents-overflow tree, the B-tree files grow
// their backing forks when their node reservation is exhausted, and deletion
// rebalances/merges underflowing nodes and frees emptied ones.
package hfsplus

import (
	"errors"
	"fmt"
	iofs "io/fs"
)

// Sentinel errors. Compare with errors.Is so wrapped errors keep matching.
var (
	// ErrReadOnly is returned by every mutating method when the volume was
	// opened read-only (Open / OpenFile). Open it writable (OpenWritable /
	// OpenFileWritable / Format) to mutate it.
	ErrReadOnly = errors.New("hfsplus: filesystem is read-only")

	// ErrClosed is returned by every mutating method of a writable volume after
	// Close.
	ErrClosed = errors.New("hfsplus: volume is closed")

	// ErrVolumeFailed is returned by every mutating method of a writable volume
	// after a write or fsync to its backing store failed. What reached the disk is
	// then unknown (some B-tree sectors written, the headers not), so no further
	// mutation is attempted -- one would write over a half-written volume and mark
	// it cleanly unmounted. Close it and open it again; reads still work.
	ErrVolumeFailed = errors.New("hfsplus: an earlier write failed; reopen the volume")

	// ErrBadHeader is returned when the volume header at offset 1024 lacks a
	// recognized HFS+ ("H+") or HFSX ("HX") signature.
	ErrBadHeader = errors.New("hfsplus: no valid volume header")

	// ErrNotFound is returned when a path component cannot be located in the
	// catalog.
	ErrNotFound = fmt.Errorf("hfsplus: path not found: %w", iofs.ErrNotExist)

	// ErrNotDirectory is returned when ListDir targets a non-directory.
	ErrNotDirectory = errors.New("hfsplus: not a directory")

	// ErrNotRegular is returned when ReadFile targets a non-regular file.
	ErrNotRegular = errors.New("hfsplus: not a regular file")

	// ErrNotSymlink is returned by ReadLink when the target is not a symlink.
	ErrNotSymlink = errors.New("hfsplus: not a symbolic link")

	// ErrCorrupt is returned when an on-disk structure fails a sanity check.
	ErrCorrupt = errors.New("hfsplus: corrupt image")

	// ErrUnsupported is returned for on-disk features the driver does not yet
	// decode/encode (e.g. compressed forks).
	ErrUnsupported = errors.New("hfsplus: unsupported feature")

	// ErrNoSpace is returned by the write path when the volume has no free
	// allocation blocks (or no contiguous run) to satisfy a request. An
	// overwrite or a Truncate writes the new data beside the old one, so it is
	// also refused when the new size does not fit in the free blocks alone;
	// the old file is then left intact.
	ErrNoSpace = errors.New("hfsplus: no space left on volume")

	// ErrExists is returned by mutators when the target path already exists.
	ErrExists = errors.New("hfsplus: path already exists")

	// ErrNotEmpty is returned by DeleteDir when the directory still has
	// children.
	ErrNotEmpty = errors.New("hfsplus: directory not empty")
)

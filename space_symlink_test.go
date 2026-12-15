// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

package hfsplus

import (
	"bytes"
	"errors"
	"testing"
)

// edgeLeaving is edgeOfCatalogGrowth with the allocation bitmap filled directly
// (no catalog record moves) so that exactly leave blocks stay free: creating
// anything at the returned name splits a catalog leaf of a tree with no free node,
// and the split needs a clump of blocks.
func edgeLeaving(t *testing.T, leave uint32) (*Volume, string) {
	t.Helper()
	v, name, free := edgeOfCatalogGrowth(t)
	if leave > free {
		t.Fatalf("cannot leave %d blocks of %d", leave, free)
	}
	tx, err := v.begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.alc.allocData(free - leave); err != nil {
		t.Fatal(err)
	}
	if err := tx.commit(); err != nil {
		t.Fatal(err)
	}
	if got, err := v.freeBlocks(); err != nil || got != leave {
		t.Fatalf("free blocks = %d, %v; want %d", got, err, leave)
	}
	return v, name
}

// symlinkBound is the exact number of free blocks Symlink needs at the edge
// state: one target block plus the 24 blocks of worst-case B-tree growth (two
// clumps of the catalog and one of the extents tree) that roomFor charges.
const symlinkBound = 1 + 24

// Symlink has the late-failure class of #88: with 1 to 8 blocks free its target
// block is written and the catalog growth then fails. Up front it is refused, with
// the image untouched; and the bound is exact, so a weakened charge goes red:
// symlinkBound-1 free blocks are refused, symlinkBound are admitted.
func TestSymlinkRefusesWhenNodeGrowthDoesNotFit(t *testing.T) {
	for _, leave := range []uint32{1, 2, 7, 8, 9, symlinkBound - 1} {
		v, name := edgeLeaving(t, leave)
		before := bytes.Clone(v.Bytes())
		if err := v.Symlink("/t", name); !errors.Is(err, ErrNoSpace) {
			t.Fatalf("leave %d: Symlink err = %v, want ErrNoSpace", leave, err)
		}
		if !bytes.Equal(before, v.Bytes()) {
			t.Fatalf("leave %d: the refused Symlink changed the image", leave)
		}
		if _, err := v.ReadFile(name); err == nil {
			t.Fatalf("leave %d: %s exists after the refusal", leave, name)
		}
	}
	v, name := edgeLeaving(t, symlinkBound)
	if err := v.Symlink("/t", name); err != nil {
		t.Fatalf("leave %d (the bound): Symlink: %v", symlinkBound, err)
	}
	if got, err := v.ReadLink(name); err != nil || got != "/t" {
		t.Fatalf("Readlink = %q, %v", got, err)
	}
}

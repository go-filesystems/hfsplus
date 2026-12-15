// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

package hfsplus

import (
	"bytes"
	"errors"
	"testing"
)

// edgeWithOneFreeBlock is edgeOfCatalogGrowth with all but one free block taken
// by /t (an overwrite is not charged growth, so it succeeds): creating anything
// at the returned path splits a catalog leaf of a tree with no free node, and the
// split needs a clump of blocks that are not there.
func edgeWithOneFreeBlock(t *testing.T) (*Volume, string) {
	t.Helper()
	v, name, free := edgeOfCatalogGrowth(t)
	if err := v.Truncate("/t", int64(free)*int64(v.vh.BlockSize)); err != nil {
		t.Fatal(err)
	}
	if left, err := v.freeBlocks(); err != nil || left != 1 {
		t.Fatalf("free blocks left = %d, %v; want 1", left, err)
	}
	return v, name
}

// Symlink has the late-failure class of #88: its target block fits, the catalog
// growth does not. It is refused up front, with the image untouched.
func TestSymlinkRefusesWhenNodeGrowthDoesNotFit(t *testing.T) {
	v, name := edgeWithOneFreeBlock(t)
	before := bytes.Clone(v.Bytes())
	if err := v.Symlink("/t", name); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("Symlink with one free block and a catalog split pending: err = %v, want ErrNoSpace", err)
	}
	if !bytes.Equal(before, v.Bytes()) {
		t.Fatal("the refused Symlink changed the image")
	}
	if _, err := v.ReadFile(name); err == nil {
		t.Fatalf("%s exists after the refusal", name)
	}
}

// MkDir writes no data block but can grow the catalog by a clump: same refusal.
func TestMkDirRefusesWhenNodeGrowthDoesNotFit(t *testing.T) {
	v, name := edgeWithOneFreeBlock(t)
	before := bytes.Clone(v.Bytes())
	if err := v.MkDir(name, 0o755); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("MkDir with one free block and a catalog split pending: err = %v, want ErrNoSpace", err)
	}
	if !bytes.Equal(before, v.Bytes()) {
		t.Fatal("the refused MkDir changed the image")
	}
}

// The check is not a flat refusal: with room for the growth both succeed.
func TestSymlinkAndMkDirSucceedWithRoom(t *testing.T) {
	v := openMem(t, 2<<20, FormatConfig{Label: "N"})
	defer v.Close()
	if err := v.Symlink("/target", "/lnk"); err != nil {
		t.Fatal(err)
	}
	if err := v.MkDir("/d", 0o755); err != nil {
		t.Fatal(err)
	}
}

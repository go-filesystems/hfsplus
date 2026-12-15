// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

package hfsplus

import (
	"bytes"
	"errors"
	"testing"
)

// failAt is a store whose read of the 4 attribute bytes of the alternate header
// fails.
type failAt struct {
	faultRW
	off int64
}

func (f *failAt) ReadAt(p []byte, off int64) (int, error) {
	if off == f.off && len(p) == 4 {
		return 0, errInjectedIO
	}
	return f.faultRW.ReadAt(p, off)
}

// The dirty mark of a commit is decided from the alternate header's attributes, so
// a failure to read them must be returned by the open: ignoring it would assume the
// alternate says dirty and leave a clean one clean over a torn volume.
func TestOpenWritableAtReturnsTheAlternateHeaderReadFailure(t *testing.T) {
	img, err := Mkfs(4<<20, FormatConfig{Label: "ALTRD"})
	if err != nil {
		t.Fatal(err)
	}
	rw := &failAt{faultRW: faultRW{img: bytes.Clone(img)}, off: int64(len(img)) - 1024 + vhAttributes}
	v, err := OpenWritableAt(rw, int64(len(img)))
	if err == nil {
		_ = v.Close()
		t.Fatal("the alternate header's attributes could not be read and the open succeeded")
	}
	if !errors.Is(err, ErrVolumeSize) {
		t.Fatalf("got %v, want ErrVolumeSize", err)
	}
}

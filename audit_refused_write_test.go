// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

package hfsplus

import (
	"bytes"
	"errors"
	"runtime/debug"
	"testing"
)

// Issue #77: a refused overwrite or Truncate (no space) used to delete the file.
func TestTruncateNoSpaceKeepsFile(t *testing.T) {
	v := openMem(t, 8<<20, FormatConfig{Label: "A"})
	defer v.Close()
	if err := v.WriteFile("/f", []byte("precious"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := v.Truncate("/f", 64<<20); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("Truncate to 64 MiB on an 8 MiB volume: err = %v, want ErrNoSpace", err)
	}
	got, err := v.ReadFile("/f")
	if err != nil || string(got) != "precious" {
		t.Fatalf("after the refused Truncate, ReadFile(/f) = %q, %v; want the old content", got, err)
	}
}

func TestWriteFileNoSpaceKeepsFile(t *testing.T) {
	v := openMem(t, 8<<20, FormatConfig{Label: "A"})
	defer v.Close()
	if err := v.WriteFile("/f", []byte("precious"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := v.WriteFile("/f", make([]byte, 64<<20), 0o644); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("overwrite with 64 MiB: err = %v, want ErrNoSpace", err)
	}
	got, err := v.ReadFile("/f")
	if err != nil || string(got) != "precious" {
		t.Fatalf("after the refused overwrite, ReadFile(/f) = %q, %v; want the old content", got, err)
	}
	// The refusal leaves the volume writable and consistent.
	if err := v.WriteFile("/g", []byte("next"), 0o644); err != nil {
		t.Fatalf("write after a refusal: %v", err)
	}
}

// The overwrite that does not fit beside the old file but fits in the space the
// old one frees must still succeed (it did before the fix) and read back whole.
func TestWriteFileOverwriteNearFullStillWorks(t *testing.T) {
	// A 4 MiB volume has ~762 free 4 KiB blocks: 2 MiB (512) does not fit twice.
	v := openMem(t, 4<<20, FormatConfig{Label: "A"})
	defer v.Close()
	big := bytes.Repeat([]byte{0xA5}, 2<<20)
	if err := v.WriteFile("/f", big, 0o644); err != nil {
		t.Fatal(err)
	}
	big2 := bytes.Repeat([]byte{0x5A}, 2<<20)
	if err := v.WriteFile("/f", big2, 0o644); err != nil {
		t.Fatalf("same-size overwrite of a 2 MiB file on a 4 MiB volume: %v", err)
	}
	got, err := v.ReadFile("/f")
	if err != nil || !bytes.Equal(got, big2) {
		t.Fatalf("ReadFile after overwrite: len %d, err %v", len(got), err)
	}
	// And one that fits in neither way is refused with the old content intact.
	if err := v.WriteFile("/f", bytes.Repeat([]byte{1}, 3584<<10), 0o644); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("err = %v, want ErrNoSpace", err)
	}
	got, err = v.ReadFile("/f")
	if err != nil || !bytes.Equal(got, big2) {
		t.Fatalf("ReadFile after refusal: len %d, err %v", len(got), err)
	}
}

// Bomb: Truncate takes a size from the caller; a hostile one is refused before a
// buffer of that size exists, under a small memory limit.
func TestTruncateBombRefused(t *testing.T) {
	old := debug.SetMemoryLimit(256 << 20)
	defer debug.SetMemoryLimit(old)
	v := openMem(t, 4<<20, FormatConfig{Label: "A"})
	defer v.Close()
	if err := v.WriteFile("/f", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, n := range []int64{100 * miB, 200 * miB} {
		n := n
		var err error
		if a := allocated(func() { err = v.Truncate("/f", n) }); a > 64*miB {
			t.Errorf("Truncate(%d) allocated %d bytes", n, a)
		}
		if !errors.Is(err, ErrNoSpace) {
			t.Errorf("Truncate(%d) = %v, want ErrNoSpace", n, err)
		}
	}
	if got, err := v.ReadFile("/f"); err != nil || string(got) != "x" {
		t.Errorf("ReadFile = %q, %v", got, err)
	}
}

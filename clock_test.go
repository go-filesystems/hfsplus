// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

package hfsplus

import (
	"bytes"
	"testing"
	"time"
)

// build formats an image, writes a folder and a file into it and returns the
// bytes. clock nil is the wall clock.
func buildClocked(t *testing.T, clock func() time.Time) []byte {
	t.Helper()
	img, err := Mkfs(8<<20, FormatConfig{Label: "CLK", Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	v, err := OpenWritable(img, nil)
	if err != nil {
		t.Fatal(err)
	}
	v.SetClock(clock)
	if err := v.MkDir("/d", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := v.WriteFile("/d/f", []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := v.Chtimes("/d/f", time.Time{}, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	return img
}

// A fixed clock makes the image a function of its inputs, across a gap longer
// than the format's one-second resolution.
func TestFixedClockMakesTheImageReproducible(t *testing.T) {
	fixed := func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }
	a := buildClocked(t, fixed)
	time.Sleep(1100 * time.Millisecond)
	b := buildClocked(t, fixed)
	if !bytes.Equal(a, b) {
		t.Fatal("two images built with the same clock differ")
	}
}

// The control: without a clock the dates move, so the test above could not
// pass by the dates being ignored.
func TestWallClockImagesDiffer(t *testing.T) {
	a := buildClocked(t, nil)
	time.Sleep(1100 * time.Millisecond)
	b := buildClocked(t, nil)
	if bytes.Equal(a, b) {
		t.Fatal("images a second apart are identical: the control measures nothing")
	}
}

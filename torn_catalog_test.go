// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

package hfsplus

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"testing"
)

// The guarantee of a non-journaled commit (go-filesystems/hfsplus#87, TN1150
// "Volume Attributes"): the B-tree and bitmap sectors are edited in place, so a
// write fault can tear them, but only while the disk still says "not cleanly
// unmounted". Whatever happens after the fault, a later mutation, a Sync, a Close
// included, the disk must never carry the unmounted bit over a torn volume.
//
// The unit swept is a mutation, then a second mutation on the same volume (it is
// refused when the first one latched a failure), then Close. A write fault is
// injected at each write of the unit in turn; at the end the image either opens
// and walks clean, or it is torn and its primary header has the bit CLEAR.
func TestTornCatalogNeverCarriesTheCleanBit(t *testing.T) {
	img, err := Mkfs(4<<20, FormatConfig{Label: "TORN"})
	if err != nil {
		t.Fatal(err)
	}
	many := func(v *Volume) error {
		// Enough long names to split catalog leaf nodes inside one unit.
		for i := range 24 {
			if err := v.WriteFile(fmt.Sprintf("/a-long-file-name-for-the-split-%03d", i), []byte("x"), 0o644); err != nil {
				return err
			}
		}
		return nil
	}
	ops := []struct {
		name string
		op   func(v *Volume) error
	}{
		{"symlink", func(v *Volume) error { return v.Symlink("/target", "/lnk") }},
		{"create", func(v *Volume) error { return v.WriteFile("/n", bytes.Repeat([]byte{7}, 5000), 0o644) }},
		{"many", many},
	}
	levels := []struct {
		name string
		d    Durability
	}{{"strict", DurabilityStrict}, {"mounted", DurabilityMounted}, {"lazy", DurabilityLazy}}
	torn, tornSet, runs := 0, 0, 0
	// Two starting states: both headers clean, and a primary that is already dirty
	// over an alternate that still says clean (what an OS crash leaves, and what a
	// fault between this driver's two dirty-mark writes leaves; the review of #100).
	for _, dirtyP := range []bool{false, true} {
		for _, o := range ops {
			for _, l := range levels {
				open := func() (*Volume, *faultRW) {
					rw := &faultRW{img: bytes.Clone(img)}
					if dirtyP {
						rw.img[volumeHeaderOffset+vhAttributes+2] &^= kHFSVolumeUnmountedBit >> 8
					}
					v, err := OpenWritableAt(rw, int64(len(img)))
					if err != nil {
						t.Fatal(err)
					}
					v.cacheOn = false
					if err := v.SetDurability(l.d); err != nil {
						t.Fatal(err)
					}
					return v, rw
				}
				unit := func(v *Volume) {
					_ = o.op(v)
					_ = v.WriteFile("/after", []byte("again"), 0o644)
					_ = v.Close()
				}
				v, rw := open()
				unit(v)
				writes := rw.writes.Load()
				if writes < 3 {
					t.Fatalf("%s/%s: the unit made %d writes; the sweep would be vacuous", o.name, l.name, writes)
				}
				for n := int64(1); n <= writes; n++ {
					v, rw := open()
					rw.failWrite = n
					unit(v)
					runs++
					var bad error
					if v2, err := Open(bytesReaderAt(rw.img), int64(len(rw.img))); err != nil {
						bad = err
					} else if _, _, _, err := walkVolume(v2); err != nil {
						bad = err
					}
					if bad == nil {
						continue
					}
					torn++
					if diskSaysClean(rw.img) {
						tornSet++
						t.Errorf("%s/%s write %d: the volume is torn (%v) and the disk says cleanly unmounted", o.name, l.name, n, bad)
					}
					// The alternate header is the fallback copy: it must not
					// claim a clean unmount either (#97 review).
					if alt := rw.img[len(rw.img)-1024:]; alt[vhAttributes+2]&(kHFSVolumeUnmountedBit>>8) != 0 {
						tornSet++
						t.Errorf("%s/%s write %d: the volume is torn (%v) and the ALTERNATE header says cleanly unmounted", o.name, l.name, n, bad)
					}
					if !errors.Is(bad, ErrCorrupt) {
						t.Errorf("%s/%s write %d: torn volume reports %v, want ErrCorrupt", o.name, l.name, n, bad)
					}
				}
			}
		}
	}
	t.Logf("%d faulted runs: %d torn, of them %d with the unmounted bit set", runs, torn, tornSet)
	if torn == 0 {
		t.Error("no run tore the volume: the sweep no longer reaches the tear it guards")
	}
}

// TestEachHeaderIsGivenBackAsFound: a commit marks both headers dirty and, once
// the volume is settled, leaves each as it found it: a dirty primary stays dirty
// (a volume that was not cleanly unmounted is not made clean by a write), and the
// alternate that said clean says clean again.
func TestEachHeaderIsGivenBackAsFound(t *testing.T) {
	img, err := Mkfs(4<<20, FormatConfig{Label: "ASFOUND"})
	if err != nil {
		t.Fatal(err)
	}
	bit := func(b []byte, off int) bool { return b[off+vhAttributes+2]&(kHFSVolumeUnmountedBit>>8) != 0 }
	for _, d := range []Durability{DurabilityStrict, DurabilityMounted, DurabilityLazy} {
		for _, st := range []struct{ p, a bool }{{true, true}, {false, true}, {true, false}, {false, false}} {
			rw := &faultRW{img: bytes.Clone(img)}
			if !st.p {
				rw.img[volumeHeaderOffset+vhAttributes+2] &^= kHFSVolumeUnmountedBit >> 8
			}
			if !st.a {
				rw.img[len(rw.img)-1024+vhAttributes+2] &^= kHFSVolumeUnmountedBit >> 8
			}
			v, err := OpenWritableAt(rw, int64(len(img)))
			if err != nil {
				t.Fatal(err)
			}
			if err := v.SetDurability(d); err != nil {
				t.Fatal(err)
			}
			if err := v.MkDir("/d", 0o755); err != nil {
				t.Fatal(err)
			}
			if err := v.Close(); err != nil {
				t.Fatal(err)
			}
			if p, a := bit(rw.img, volumeHeaderOffset), bit(rw.img, len(rw.img)-1024); p != st.p || a != st.a {
				t.Errorf("%v: headers clean (primary, alternate) = (%v, %v) at open, (%v, %v) after the commit", d, st.p, st.a, p, a)
			}
		}
	}
}

// TestDirtyMarkWriteFailureIsReturned: a failure of either header write of the
// dirty mark, at every durability level, is the error of the mutation (it is
// not swallowed and the commit does not go on past an unmarked volume).
func TestDirtyMarkWriteFailureIsReturned(t *testing.T) {
	for _, d := range []Durability{DurabilityStrict, DurabilityMounted, DurabilityLazy} {
		p := sparseImage(t, 8<<20)
		orig, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		probe, err := OpenFileWritable(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := probe.SetDurability(d); err != nil {
			t.Fatal(err)
		}
		pc := instrument(probe)
		if err := probe.MkDir("/d", 0o755); err != nil {
			t.Fatal(err)
		}
		k := 0
		for k < len(pc.writes) && pc.writes[k].off != volumeHeaderOffset {
			k++
		}
		probe.Close()
		if k+1 >= len(pc.writes) {
			t.Fatalf("%v: no dirty mark found in %d writes", d, len(pc.writes))
		}
		for _, i := range []int{k, k + 1} { // the primary, then the alternate header
			if err := os.WriteFile(p, orig, 0o644); err != nil {
				t.Fatal(err)
			}
			v, err := OpenFileWritable(p)
			if err != nil {
				t.Fatal(err)
			}
			if err := v.SetDurability(d); err != nil {
				t.Fatal(err)
			}
			c := instrument(v)
			c.failAt = i
			if err := v.MkDir("/d", 0o755); !errors.Is(err, errInjected) {
				t.Errorf("%v: failure at the dirty-mark write %d: err = %v", d, i, err)
			}
			v.Close()
		}
	}
}

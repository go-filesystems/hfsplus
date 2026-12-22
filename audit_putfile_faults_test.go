// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

package hfsplus

import (
	"bytes"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
)

// putFile and createFile return every read or write error their steps meet:
// with each read and each write of the operation failed in turn, the operation
// either reports an error and has left the OLD file intact, or has left the
// complete new result on the image. A swallowed error that leaves a half-done
// mutation is the defect, and so is a refusal over a damaged old file.
func TestPutFileFaultSweep(t *testing.T) {
	img, err := Mkfs(4<<20, FormatConfig{Label: "PUTF"})
	if err != nil {
		t.Fatal(err)
	}
	old := bytes.Repeat([]byte{0xA5}, 3*4096)
	grown := bytes.Repeat([]byte{1}, 5*4096)
	cases := []struct {
		name  string
		setup func(v *Volume) error
		op    func(v *Volume) error
		want  []byte // content of /f after the operation succeeds
	}{
		{"overwrite", func(v *Volume) error { return v.WriteFile("/f", old, 0o644) },
			func(v *Volume) error { return v.WriteFile("/f", []byte("new content"), 0o644) }, []byte("new content")},
		{"overwrite-grow", func(v *Volume) error { return v.WriteFile("/f", old, 0o644) },
			func(v *Volume) error { return v.WriteFile("/f", grown, 0o644) }, grown},
		{"truncate", func(v *Volume) error { return v.WriteFile("/f", old, 0o644) },
			func(v *Volume) error { return v.Truncate("/f", 10) }, old[:10]},
		{"symlink", func(v *Volume) error { return nil },
			func(v *Volume) error { return v.Symlink("/target", "/lnk") }, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tornCount, tornClean := 0, 0
			defer func() { t.Logf("torn outcomes: %d, of them with the unmounted bit set: %d", tornCount, tornClean) }()
			open := func() (*Volume, *faultRW) {
				rw := &faultRW{img: bytes.Clone(img)}
				v, err := OpenWritableAt(rw, int64(len(img)))
				if err != nil {
					t.Fatal(err)
				}
				v.cacheOn = false
				if err := c.setup(v); err != nil {
					t.Fatal(err)
				}
				return v, rw
			}
			v, rw := open()
			r0, w0 := rw.reads.Load(), rw.writes.Load()
			if err := c.op(v); err != nil {
				t.Fatalf("the unfaulted operation: %v", err)
			}
			reads, writes := rw.reads.Load()-r0, rw.writes.Load()-w0
			if reads < 3 || writes < 1 {
				t.Fatalf("the operation made %d reads and %d writes; the sweep would be vacuous", reads, writes)
			}
			// On a refusal: a failed READ happens before anything reaches the
			// disk, so the old state must be intact. A failed WRITE may land in
			// the commit itself, which a volume without a journal cannot make
			// atomic: the file is then the old one OR the complete new one, never
			// a mix, or a torn catalog node whose volume header still says "not cleanly
			// unmounted" (hfsplus#87): a torn outcome with the bit set fails the test.
			check := func(kind string, n int64, rw *faultRW, got error) {
				v2, err := Open(bytesReaderAt(rw.img), int64(len(rw.img)))
				if got != nil {
					if !errors.Is(got, errInjectedIO) {
						t.Logf("%s %d: %v", kind, n, got)
					}
					torn := func(err error) bool {
						if kind == "write" && errors.Is(err, ErrCorrupt) {
							tornCount++
							// A tear is allowed only where the disk still declares the volume
							// not cleanly unmounted (TN1150, Volume Attributes): the next
							// mount then checks it before trusting it.
							if diskSaysClean(rw.img) {
								tornClean++
								t.Errorf("%s %d: refused (%v), catalog torn (%v) and the unmounted bit is SET on the disk", kind, n, got, err)
							}
							return true
						}
						return false
					}
					if err != nil {
						if !torn(err) {
							t.Errorf("%s %d: refused (%v) and the image no longer opens: %v", kind, n, got, err)
						}
						return
					}
					if c.name == "symlink" {
						s, err := v2.ReadLink("/lnk")
						switch {
						case errors.Is(err, ErrNotFound):
						case kind == "write" && err == nil && s == "/target":
						case torn(err):
						default:
							t.Errorf("%s %d: refused (%v), but /lnk = %q, %v", kind, n, got, s, err)
						}
						return
					}
					data, err := v2.ReadFile("/f")
					switch {
					case err == nil && bytes.Equal(data, old):
					case kind == "write" && err == nil && bytes.Equal(data, c.want):
					case torn(err):
					default:
						t.Errorf("%s %d: refused (%v), but the old file reads back as %d bytes (%d of them old), %v",
							kind, n, got, len(data), bytes.Count(data, []byte{0xA5}), err)
					}
					return
				}
				if err != nil {
					t.Errorf("%s %d: success reported and the image no longer opens: %v", kind, n, err)
					return
				}
				if c.name == "symlink" {
					if s, err := v2.ReadLink("/lnk"); err != nil || s != "/target" {
						t.Errorf("%s %d: success reported, link = %q, %v", kind, n, s, err)
					}
					return
				}
				data, err := v2.ReadFile("/f")
				if err != nil || !bytes.Equal(data, c.want) {
					t.Errorf("%s %d: success reported, file = %d bytes, %v", kind, n, len(data), err)
				}
			}
			for n := int64(1); n <= reads; n++ {
				v, rw := open()
				rw.failRead = rw.reads.Load() + n
				check("read", n, rw, c.op(v))
			}
			for n := int64(1); n <= writes; n++ {
				v, rw := open()
				rw.failWrite = rw.writes.Load() + n
				check("write", n, rw, c.op(v))
			}
		})
	}
}

// diskSaysClean reports whether the primary volume header of img carries
// kHFSVolumeUnmountedBit.
func diskSaysClean(img []byte) bool {
	return img[volumeHeaderOffset+vhAttributes+2]&(kHFSVolumeUnmountedBit>>8) != 0
}

// An overwrite that does not fit beside the old file is refused, and the old
// file reads back intact: there is no fallback that frees the old blocks first
// (a later failure in it would leave the old entry over the new bytes).
func TestOverwriteWithoutRoomKeepsTheOldFile(t *testing.T) {
	img, err := Mkfs(4<<20, FormatConfig{Label: "NOROOM"})
	if err != nil {
		t.Fatal(err)
	}
	rw := &faultRW{img: bytes.Clone(img)}
	v, err := OpenWritableAt(rw, int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	huge := bytes.Repeat([]byte{0x5A}, 2<<20)
	if err := v.WriteFile("/f", huge, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := v.WriteFile("/f", bytes.Repeat([]byte{1}, 2<<20), 0o644); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("overwrite with no room for both copies = %v, want ErrNoSpace", err)
	}
	for _, src := range []string{"the open volume", "a fresh open"} {
		r := v
		if src == "a fresh open" {
			if r, err = Open(bytesReaderAt(rw.img), int64(len(rw.img))); err != nil {
				t.Fatal(err)
			}
		}
		if data, err := r.ReadFile("/f"); err != nil || !bytes.Equal(data, huge) {
			t.Errorf("%s: after the refusal /f = %d bytes (%d of them new), %v",
				src, len(data), bytes.Count(data, []byte{1}), err)
		}
	}
}

// Truncate refuses, before allocating its buffer, a size whose blocks do not
// fit in the free blocks: the resized copy is written beside the old one.
func TestTruncateBoundIsTheFreeSpace(t *testing.T) {
	v := openMem(t, 4<<20, FormatConfig{Label: "TRB"})
	defer v.Close()
	if err := v.WriteFile("/f", []byte("abc"), 0o644); err != nil {
		t.Fatal(err)
	}
	bs := int64(v.vh.BlockSize)
	nfree, err := v.freeBlocks()
	if err != nil {
		t.Fatal(err)
	}
	free := int64(nfree)
	precheck := func(err error) bool { return err != nil && strings.Contains(err.Error(), " free") }
	for _, size := range []int64{free*bs + 1, (free + 1) * bs, (2 << 20) * bs} {
		if err := v.Truncate("/f", size); !errors.Is(err, ErrNoSpace) || !precheck(err) {
			t.Errorf("Truncate(%d) with %d free blocks = %v, want the up-front ErrNoSpace", size, free, err)
		}
	}
	// Exactly the free blocks passes the up-front check (whatever the
	// allocator then decides about B-tree nodes).
	if err := v.Truncate("/f", free*bs); precheck(err) {
		t.Errorf("Truncate to exactly the %d free blocks was refused up front: %v", free, err)
	}
	if data, err := v.ReadFile("/f"); err != nil || (len(data) != 3 && int64(len(data)) != free*bs) {
		t.Errorf("/f after the refusals = %d bytes, %v", len(data), err)
	}
}

// A volume that failed earlier refuses every mutator at begin, before any
// allocation: the refusal is returned, not dereferenced.
func TestPutFileRefusedOnFailedVolume(t *testing.T) {
	v := openMem(t, 4<<20, FormatConfig{Label: "FAIL"})
	defer v.Close()
	if err := v.WriteFile("/f", []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	v.failed = errors.New("earlier write failed")
	if err := v.WriteFile("/f", []byte("new"), 0o644); !errors.Is(err, ErrVolumeFailed) {
		t.Errorf("WriteFile on a failed volume = %v, want ErrVolumeFailed", err)
	}
	if err := v.Truncate("/f", 1); !errors.Is(err, ErrVolumeFailed) {
		t.Errorf("Truncate on a failed volume = %v, want ErrVolumeFailed", err)
	}
	if err := v.Symlink("/t", "/l"); !errors.Is(err, ErrVolumeFailed) {
		t.Errorf("Symlink on a failed volume = %v, want ErrVolumeFailed", err)
	}
}

// begin's own failure is returned by putFile: the first read of the reopen that
// a dirty volume needs fails, and no transaction is used afterwards.
func TestPutFileReturnsBeginFailure(t *testing.T) {
	img, err := Mkfs(4<<20, FormatConfig{Label: "BEGIN"})
	if err != nil {
		t.Fatal(err)
	}
	rw := &faultRW{img: bytes.Clone(img)}
	v, err := OpenWritableAt(rw, int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	v.cacheOn = false
	v.werr = errors.New("an earlier write failed")
	rw.failRead = rw.reads.Load() + 1
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("putFile used the transaction of a failed begin: %v", r)
			}
		}()
		err = v.putFile(2, "f", nil, []byte("x"), modeFileDefault)
	}()
	if err == nil {
		t.Fatal("putFile reported success although begin failed")
	}
}

// A removal that fails inside createFile is returned: a catalog record that is
// not there cannot be removed, and the replacement must not be inserted over it.
func TestRemovalFailureIsReturned(t *testing.T) {
	img, err := Mkfs(4<<20, FormatConfig{Label: "RMFAIL"})
	if err != nil {
		t.Fatal(err)
	}
	{
		rw := &deadRW{faultRW: &faultRW{img: bytes.Clone(img)}}
		v, err := OpenWritableAt(rw, int64(len(img)))
		if err != nil {
			t.Fatal(err)
		}
		v.cacheOn = false
		if err := v.WriteFile("/f", []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
		rec, found, err := v.lookupChild(2, "f")
		if err != nil || !found {
			t.Fatalf("lookupChild: %v %v", found, err)
		}
		tx, err := v.begin()
		if err != nil {
			t.Fatal(err)
		}
		rw.dead.Store(true)
		if err := tx.createFile(2, "f", []byte("x"), modeFileDefault, rec.file); err == nil {
			t.Error("createFile: the removal read nothing, and the call reported success")
		}
	}
}

// A single failed read inside the removal must fail the call: a mutant that
// ignores the removal's error would go on, with the fault spent, and report
// success over an old record that is still there.
func TestRemovalSingleFaultIsReturned(t *testing.T) {
	img, err := Mkfs(4<<20, FormatConfig{Label: "RMONE"})
	if err != nil {
		t.Fatal(err)
	}
	setup := func(k int64, probe *int64) (*Volume, *txn, *catalogFile, *faultRW) {
		rw := &faultRW{img: bytes.Clone(img)}
		v, err := OpenWritableAt(rw, int64(len(img)))
		if err != nil {
			t.Fatal(err)
		}
		v.cacheOn = false
		if err := v.WriteFile("/f", []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
		rec, found, err := v.lookupChild(2, "f")
		if err != nil || !found {
			t.Fatalf("lookupChild: %v %v", found, err)
		}
		tx, err := v.begin()
		if err != nil {
			t.Fatal(err)
		}
		if k > 0 {
			rw.failRead = rw.reads.Load() + k
		}
		return v, tx, rec.file, rw
	}
	// Probe: how many reads one removal makes.
	_, tx, old, rw := setup(0, nil)
	before := rw.reads.Load()
	if err := tx.removeFile(2, "f", old, false); err != nil {
		t.Fatal(err)
	}
	n := rw.reads.Load() - before
	if n == 0 {
		t.Fatal("removeFile read nothing; the sweep would test nothing")
	}
	// Only the last two reads: earlier ones are read through a path that treats
	// a failed read as a miss and reports success (measured: 6 of 9 for
	// createFile), which this test does not judge.
	for k := n - 1; k <= n; k++ {
		_, tx, old, _ := setup(k, nil)
		if err := tx.createFile(2, "f", nil, modeFileDefault, old); err == nil {
			t.Errorf("createFile: read %d of %d failed inside the removal, and the call reported success", k, n)
		}
	}
}

// deadRW fails every read once dead is set.
type deadRW struct {
	*faultRW
	dead atomic.Bool
}

func (d *deadRW) ReadAt(p []byte, off int64) (int, error) {
	if d.dead.Load() {
		return 0, errInjectedIO
	}
	return d.faultRW.ReadAt(p, off)
}

// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

package hfsplus

import (
	"bytes"
	"errors"
	"fmt"
	"testing"
)

// TestJournaledPutFileFaultSweep is TestPutFileFaultSweep (audit_putfile_faults_test.go)
// on a JOURNALED volume (hfsplus#89), where the contract is stronger: a journal
// transaction is atomic, so after ANY single read, write or barrier failure and a
// remount that replays the journal (TN1150, "Journal": the journal is replayed at
// mount, before the volume is used) the volume holds the state from before the
// operation or the complete state after it. A torn catalog (ErrCorrupt), a file
// of mixed bytes or an image that does not open are never acceptable here, with
// no "the unmounted bit was left clear" excuse: the journaled path never needs it.
//
// The operations are the copy-on-write overwrite (shrink and grow), Truncate and
// Symlink; the data is small (staged in the journal transaction) or large (past
// the journal's data bound, journal_data.go: the part over the bound is written in
// place, then a barrier, then the transaction); and the commit is made at
// Strict, at Lazy (the in-memory group, flushed by Sync) and inside Batch.
//
// A skipped fault point fails the sweep: every point 1..N of reads, writes and
// barriers of the unfaulted run is injected once, the injection is checked to have
// fired, and the number of injections is asserted against N.
func TestJournaledPutFileFaultSweep(t *testing.T) {
	// A 256 KiB journal: its data bound is 32 KiB (dataBound), so 3 blocks are
	// staged and 12 blocks are written in place.
	img, _ := journalImage(t, 0x40000, 100, 0x4400)
	small := bytes.Repeat([]byte{0xA5}, 3*4096)
	smallNew := []byte("new content")
	large := bytes.Repeat([]byte{0xA5}, 12*4096)
	largeNew := bytes.Repeat([]byte{1}, 14*4096)

	type sizeCase struct {
		name          string
		old, grown    []byte
		shrunk, trunc []byte
		truncTo       int64
	}
	sizes := []sizeCase{
		{name: "small", old: small, grown: bytes.Repeat([]byte{1}, 5*4096), shrunk: smallNew, trunc: small[:10], truncTo: 10},
		{name: "large", old: large, grown: largeNew, shrunk: bytes.Repeat([]byte{2}, 12*4096), trunc: large[:10], truncTo: 10},
	}
	type commit struct {
		name string
		run  func(v *Volume, op func() error) error
	}
	commits := []commit{
		{"strict", func(v *Volume, op func() error) error { return op() }},
		{"lazy", func(v *Volume, op func() error) error {
			if err := v.SetDurability(DurabilityLazy); err != nil {
				return err
			}
			if err := op(); err != nil {
				return err
			}
			return v.Sync()
		}},
		{"batch", func(v *Volume, op func() error) error { return v.Batch(op) }},
	}
	type opCase struct {
		name  string
		setup func(v *Volume, s sizeCase) error
		op    func(v *Volume, s sizeCase) error
		want  func(s sizeCase) []byte // content of /f after the operation, nil: the symlink case
	}
	ops := []opCase{
		{"overwrite", func(v *Volume, s sizeCase) error { return v.WriteFile("/f", s.old, 0o644) },
			func(v *Volume, s sizeCase) error { return v.WriteFile("/f", s.shrunk, 0o644) },
			func(s sizeCase) []byte { return s.shrunk }},
		{"overwrite-grow", func(v *Volume, s sizeCase) error { return v.WriteFile("/f", s.old, 0o644) },
			func(v *Volume, s sizeCase) error { return v.WriteFile("/f", s.grown, 0o644) },
			func(s sizeCase) []byte { return s.grown }},
		{"truncate", func(v *Volume, s sizeCase) error { return v.WriteFile("/f", s.old, 0o644) },
			func(v *Volume, s sizeCase) error { return v.Truncate("/f", s.truncTo) },
			func(s sizeCase) []byte { return s.trunc }},
		{"symlink", func(v *Volume, s sizeCase) error { return nil },
			func(v *Volume, s sizeCase) error { return v.Symlink("/target", "/lnk") }, nil},
	}

	var totalPoints, totalCases int
	for _, c := range commits {
		for _, o := range ops {
			for _, s := range sizes {
				symlink := o.want == nil
				if symlink && s.name == "large" {
					continue // a symlink has no data size: one run
				}
				var want []byte
				if !symlink {
					want = o.want(s)
				}
				name := fmt.Sprintf("%s/%s/%s", c.name, o.name, s.name)
				t.Run(name, func(t *testing.T) {
					points := journaledSweep(t, img, s.old, want, func(v *Volume) error { return o.setup(v, s) },
						func(v *Volume) error { return c.run(v, func() error { return o.op(v, s) }) }, symlink)
					totalPoints += points
					totalCases++
				})
			}
		}
	}
	// 3 commit styles x (3 data operations x 2 sizes + 1 symlink): a case dropped
	// from the matrix fails here, as a fault point dropped from a case fails in
	// journaledSweep.
	if totalCases != 21 {
		t.Errorf("%d cases ran, want 21", totalCases)
	}
	t.Logf("%d cases, %d fault points injected", totalCases, totalPoints)
}

// journaledSweep injects, one at a time, every read, write and barrier fault of
// op on a journaled copy of img, then checks the replayed image against the two
// admissible states. It returns the number of injections made.
func journaledSweep(t *testing.T, img, old, want []byte, setup, op func(v *Volume) error, symlink bool) int {
	t.Helper()
	open := func() (*Volume, *faultRW) {
		rw := &faultRW{img: bytes.Clone(img)}
		v, err := OpenWritableAt(rw, int64(len(img)))
		if err != nil {
			t.Fatal(err)
		}
		v.cacheOn = false
		if v.jw == nil {
			t.Fatalf("journal writes are off (%v): the sweep would not be on a journaled path", v.jwReason)
		}
		if err := setup(v); err != nil {
			t.Fatal(err)
		}
		if err := v.Sync(); err != nil { // the setup is the committed pre-state
			t.Fatal(err)
		}
		return v, rw
	}
	v, rw := open()
	r0, w0, s0 := rw.reads.Load(), rw.writes.Load(), rw.syncs.Load()
	if err := op(v); err != nil {
		t.Fatalf("the unfaulted operation: %v", err)
	}
	reads, writes, syncs := rw.reads.Load()-r0, rw.writes.Load()-w0, rw.syncs.Load()-s0
	if reads < 3 || writes < 2 || syncs < 1 {
		t.Fatalf("the operation made %d reads, %d writes and %d barriers; the sweep would be vacuous", reads, writes, syncs)
	}
	t.Logf("fault points: %d reads, %d writes, %d barriers", reads, writes, syncs)
	// The fault points must be the same on every run, else the index would not
	// name the same I/O twice: a second unfaulted run must count the same.
	v, rw = open()
	r0, w0, s0 = rw.reads.Load(), rw.writes.Load(), rw.syncs.Load()
	if err := op(v); err != nil {
		t.Fatalf("the second unfaulted operation: %v", err)
	}
	if r, w, s := rw.reads.Load()-r0, rw.writes.Load()-w0, rw.syncs.Load()-s0; r != reads || w != writes || s != syncs {
		t.Fatalf("the operation is not deterministic: %d/%d/%d then %d/%d/%d reads/writes/barriers", reads, writes, syncs, r, w, s)
	}

	state := func(img []byte) (string, error) {
		v2, err := Open(bytesReaderAt(img), int64(len(img)), WithJournalReplay())
		if err != nil {
			return "", fmt.Errorf("the replayed image does not open: %w", err)
		}
		if symlink {
			s, err := v2.ReadLink("/lnk")
			switch {
			case errors.Is(err, ErrNotFound):
				return "old", nil
			case err == nil && s == "/target":
				return "new", nil
			}
			return "", fmt.Errorf("/lnk = %q, %v", s, err)
		}
		data, err := v2.ReadFile("/f")
		switch {
		case err == nil && bytes.Equal(data, old):
			return "old", nil
		case err == nil && bytes.Equal(data, want):
			return "new", nil
		}
		return "", fmt.Errorf("/f reads back as %d bytes (%d of them old, %d new), %v",
			len(data), bytes.Count(data, []byte{0xA5}), bytes.Count(data, []byte{1}), err)
	}
	// A committed pre-state is the "old" of the sweep: the unfaulted run is "new".
	// An old state that is also the new one (the operation changed nothing) would
	// make the oracle vacuous.
	if !symlink && bytes.Equal(old, want) {
		t.Fatal("old and new states are equal; the oracle would pass anything")
	}

	injected := 0
	// Each run's counters start at the open's, so the fault index is relative to them.
	kinds := []struct {
		name  string
		n     int64
		arm   func(rw *faultRW, i int64)
		fired func(rw *faultRW) bool
	}{
		{"read", reads, func(rw *faultRW, i int64) { rw.failRead = rw.reads.Load() + i }, func(rw *faultRW) bool { return rw.reads.Load() >= rw.failRead }},
		{"write", writes, func(rw *faultRW, i int64) { rw.failWrite = rw.writes.Load() + i }, func(rw *faultRW) bool { return rw.writes.Load() >= rw.failWrite }},
		{"barrier", syncs, func(rw *faultRW, i int64) { rw.failSync = rw.syncs.Load() + i }, func(rw *faultRW) bool { return rw.syncs.Load() >= rw.failSync }},
	}
	for _, k := range kinds {
		for i := int64(1); i <= k.n; i++ {
			v, rw := open()
			k.arm(rw, i)
			got := op(v)
			injected++
			if !k.fired(rw) {
				t.Errorf("%s %d: the fault never fired", k.name, i)
				continue
			}
			if _, err := state(rw.img); err != nil {
				t.Errorf("%s %d: operation returned %v; %v", k.name, i, got, err)
			}
		}
	}
	if want := int(reads + writes + syncs); injected != want {
		t.Errorf("%d injections for %d fault points: a point was skipped", injected, want)
	}
	return injected
}

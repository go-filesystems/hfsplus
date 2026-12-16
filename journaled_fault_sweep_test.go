// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

package hfsplus

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"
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
	// The dates are part of the compared B-tree bytes: pin the clocks.
	fixed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	oldNow, oldHFS := timeNow, hfsNow
	timeNow = func() time.Time { return fixed }
	hfsNow = func() time.Time { return fixed }
	t.Cleanup(func() { timeNow, hfsNow = oldNow, oldHFS })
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
		// the setup commits a file, so that in the same session the symlink is a LATER commit
		{"symlink", func(v *Volume, s sizeCase) error { return v.WriteFile("/g", s.old, 0o644) },
			func(v *Volume, s sizeCase) error { return v.Symlink("/target", "/lnk") }, nil},
	}

	var totalPoints, totalCuts, totalCases int
	for _, session := range []string{"fresh", "same"} {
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
					name := fmt.Sprintf("%s/%s/%s/%s", session, c.name, o.name, s.name)
					t.Run(name, func(t *testing.T) {
						points, cuts := journaledSweep(t, img, s.old, want, func(v *Volume) error { return o.setup(v, s) },
							func(v *Volume) error { return c.run(v, func() error { return o.op(v, s) }) },
							symlink, session == "fresh", s.name == "large" && o.name != "truncate") // truncate writes no data: no data barrier
						totalPoints += points
						totalCuts += cuts
						totalCases++
					})
				}
			}
		}
	}
	// 2 sessions x 3 commit styles x (3 data operations x 2 sizes + 1 symlink): a
	// case dropped from the matrix fails here, as a fault point dropped from a case
	// fails in journaledSweep.
	if totalCases != 42 {
		t.Errorf("%d cases ran, want 42", totalCases)
	}
	t.Logf("%d cases, %d fault points injected, %d power-cut images checked", totalCases, totalPoints, totalCuts)
}

// replayedFree is the number of free blocks the bitmap of img holds once its
// journal is replayed.
func replayedFree(t *testing.T, img []byte) uint32 {
	t.Helper()
	v, err := Open(bytesReaderAt(img), int64(len(img)), WithJournalReplay())
	if err != nil {
		t.Fatal(err)
	}
	if err := v.reconcileFreeBlocks(); err != nil {
		t.Fatal(err)
	}
	return v.vh.FreeBlocks
}

// journaledSweep injects, one at a time, every read, write and barrier fault of
// op on a journaled copy of img, then checks the replayed image against the two
// admissible states. It returns the number of injections made.
func journaledSweep(t *testing.T, img, old, want []byte, setup, op func(v *Volume) error, symlink, fresh, large bool) (int, int) {
	t.Helper()
	base := jwBaseline(t, img)
	openJ := func(rw *faultRW) *Volume {
		v, err := OpenWritableAt(rw, int64(len(img)))
		if err != nil {
			t.Fatal(err)
		}
		v.cacheOn = false
		if v.jw == nil {
			t.Fatalf("journal writes are off (%v): the sweep would not be on a journaled path", v.jwReason)
		}
		return v
	}
	// open returns the volume with the setup committed. fresh: the session is closed
	// and reopened after the setup, so the setup's transaction is CHECKPOINTED (not
	// live in the journal) and the operation is the session's first commit (group 1:
	// T_1, the header written in place, two barriers). Otherwise the setup's
	// transaction T_{k-1} is still live and the operation is a later commit, whose
	// header H_k = [T_{k-1}] makes a replay re-apply T_{k-1} over the same metadata
	// blocks (the reviewer's finding on #107: that masks a torn in-place write).
	open := func() (*Volume, *faultRW) {
		rw := &faultRW{img: bytes.Clone(img)}
		v := openJ(rw)
		if err := setup(v); err != nil {
			t.Fatal(err)
		}
		if err := v.Sync(); err != nil { // the setup is the committed pre-state
			t.Fatal(err)
		}
		if fresh {
			if err := v.Close(); err != nil {
				t.Fatal(err)
			}
			v = openJ(rw)
		}
		rw.track = true // the log starts with the operation
		rw.hist, rw.barrier = nil, 0
		return v, rw
	}
	v, rw := open()
	oldFree, oldMap, oldTrees := replayedFree(t, rw.img), replayedBitmap(t, rw.img), replayedTrees(t, rw.img)
	r0, w0, s0 := rw.reads.Load(), rw.writes.Load(), rw.syncs.Load()
	if err := op(v); err != nil {
		t.Fatalf("the unfaulted operation: %v", err)
	}
	reads, writes, syncs := rw.reads.Load()-r0, rw.writes.Load()-w0, rw.syncs.Load()-s0
	newFree, newMap, newTrees := replayedFree(t, rw.img), replayedBitmap(t, rw.img), replayedTrees(t, rw.img)
	// The floor comes from the commit protocol (journal_writer.go commit): a group
	// writes its transaction into the ring, then one in-place run per run of T_k;
	// the first group of a session also writes the primary header in place and H_1,
	// with two barriers, while a later group has one barrier and its header only if
	// it changed. A large write adds the barrier that makes its in-place data durable.
	minWrites, minSyncs := int64(2), int64(1)
	if fresh {
		minWrites, minSyncs = 4, 2
	}
	if large {
		minSyncs++
	}
	if reads < 3 || writes < minWrites || syncs < minSyncs {
		t.Fatalf("the operation made %d reads, %d writes and %d barriers; the protocol needs >= 3, %d and %d", reads, writes, syncs, minWrites, minSyncs)
	}
	t.Logf("fault points: %d reads, %d writes, %d barriers; free blocks %d -> %d", reads, writes, syncs, oldFree, newFree)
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
		if msg := jwConsistent(v2, base); msg != "" {
			return "", fmt.Errorf("the replayed volume is inconsistent: %s", msg)
		}
		got, free := "", v2.vh.FreeBlocks
		if err := v2.reconcileFreeBlocks(); err != nil {
			return "", fmt.Errorf("the replayed bitmap does not count: %w", err)
		}
		if free != v2.vh.FreeBlocks {
			return "", fmt.Errorf("freeBlocks %d, but the bitmap has %d free", free, v2.vh.FreeBlocks)
		}
		if symlink {
			s, err := v2.ReadLink("/lnk")
			switch {
			case errors.Is(err, ErrNotFound):
				got = "old"
			case err == nil && s == "/target":
				got = "new"
			default:
				return "", fmt.Errorf("/lnk = %q, %v", s, err)
			}
		} else {
			data, err := v2.ReadFile("/f")
			switch {
			case err == nil && bytes.Equal(data, old):
				got = "old"
			case err == nil && bytes.Equal(data, want):
				got = "new"
			default:
				return "", fmt.Errorf("/f reads back as %d bytes (%d of them old, %d new), %v",
					len(data), bytes.Count(data, []byte{0xA5}), bytes.Count(data, []byte{1}), err)
			}
		}
		// The allocation must be the one of the state the content shows: the bitmap
		// BYTES equal the pre-state's or the unfaulted result's (a count cannot see a
		// copy-on-write operation that swapped N blocks for N others), and so does the
		// free count.
		if wantFree := map[string]uint32{"old": oldFree, "new": newFree}[got]; free != wantFree {
			return "", fmt.Errorf("content is %s but freeBlocks is %d, want %d", got, free, wantFree)
		}
		bm, err := bitmapBytes(v2)
		if err != nil {
			return "", err
		}
		if !bytes.Equal(bm, map[string][]byte{"old": oldMap, "new": newMap}[got]) {
			return "", fmt.Errorf("content is %s but the replayed bitmap is not the %s bitmap", got, got)
		}
		// The metadata B-trees must be the bytes of the state too: the catalog, extents
		// and attributes trees and the header counts (the clock is pinned, so the
		// dates are equal). The bitmap and the content alone cannot see a torn tree.
		tb, err := treeBytes(v2)
		if err != nil {
			return "", err
		}
		if !bytes.Equal(tb, map[string][]byte{"old": oldTrees, "new": newTrees}[got]) {
			return "", fmt.Errorf("content is %s but the replayed B-trees are not the %s trees", got, got)
		}
		return got, nil
	}
	// A committed pre-state is the "old" of the sweep: the unfaulted run is "new".
	// An old state that is also the new one (the operation changed nothing) would
	// make the oracle vacuous.
	if !symlink && bytes.Equal(old, want) {
		t.Fatal("old and new states are equal; the oracle would pass anything")
	}

	// The journal must hold the operation: take the finished unfaulted run, undo what
	// it wrote in place after it first wrote the journal (the transaction's blocks
	// and the primary header, none of the data written before the transaction), and
	// replay: the journal alone must give the new state. A commit that never writes
	// its transaction to the ring, or a header that does not reach it, fails here.
	{
		jlo := int64(v.jw.loc.off)
		jhi := jlo + int64(v.jw.loc.hdr.size)
		inJournal := func(off int64) bool { return off >= jlo && off < jhi }
		first := -1
		for i, w := range rw.hist {
			if inJournal(w.off) {
				first = i
				break
			}
		}
		if first < 0 {
			t.Fatal("the operation wrote nothing to the journal")
		}
		cut := bytes.Clone(rw.img)
		for i := len(rw.hist) - 1; i > first; i-- {
			if w := rw.hist[i]; !inJournal(w.off) {
				copy(cut[w.off:], w.old)
			}
		}
		if got, err := state(cut); err != nil || got != "new" {
			t.Fatalf("the journal alone does not give the new state: %q, %v", got, err)
		}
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
	// Two fault models. kept: the failed I/O is the only loss, every earlier write is
	// kept. Power cut (write and barrier faults: a read fault leaves the same pending
	// writes as the next write's): the device persists the writes before the last
	// completed barrier and ANY subset of the later ones, so a write the program
	// ordered after a barrier may land before one it ordered before it.
	cuts, cutPoints := 0, 0
	cutAt := func(label string, rw *faultRW) {
		cutPoints++
		n := len(rw.pending())
		subsets := powerSubsets(n)
		if len(subsets) != subsetCount(n) {
			t.Fatalf("%d subsets of %d pending writes, want %d", len(subsets), n, subsetCount(n))
		}
		for j, keep := range subsets {
			cuts++
			if _, err := state(rw.powerCut(keep)); err != nil {
				t.Errorf("%s, power cut %d/%d (pending %d, kept %v): %v", label, j, len(subsets), n, keep, err)
			}
		}
	}
	{ // a power cut right after the operation returned: its last writes are unbarriered
		v, rw := open()
		if err := op(v); err != nil {
			t.Fatal(err)
		}
		cutAt("after the operation", rw)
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
			if k.name == "read" {
				continue
			}
			cutAt(fmt.Sprintf("%s %d", k.name, i), rw)
		}
	}
	t.Logf("%d power cuts at %d points", cuts, cutPoints)
	if want := int(reads + writes + syncs); injected != want {
		t.Errorf("%d injections for %d fault points: a point was skipped", injected, want)
	}
	return injected, cuts
}

// maxExhaustive is the largest pending set whose every subset is enumerated; past
// it the subsets are the empty one, the full one, each write alone, each write
// missing, and sampleSubsets pseudo-random ones from a fixed seed.
const (
	maxExhaustive = 5
	sampleSubsets = 24
)

// subsetCount is the number of power-cut images powerSubsets(n) makes.
func subsetCount(n int) int {
	if n <= maxExhaustive {
		return 1 << n
	}
	return 2 + 2*n + sampleSubsets
}

// powerSubsets lists, deterministically, which of n pending writes reach the medium.
func powerSubsets(n int) [][]bool {
	var out [][]bool
	if n <= maxExhaustive {
		for m := 0; m < 1<<n; m++ {
			keep := make([]bool, n)
			for i := range keep {
				keep[i] = m>>i&1 == 1
			}
			out = append(out, keep)
		}
		return out
	}
	all, none := make([]bool, n), make([]bool, n)
	for i := range all {
		all[i] = true
	}
	out = append(out, none, all)
	for i := 0; i < n; i++ {
		one, miss := make([]bool, n), bytes.Clone(boolBytes(all))
		one[i] = true
		out = append(out, one, bytesBool(miss))
		out[len(out)-1][i] = false
	}
	rng := rand.New(rand.NewPCG(89, uint64(n)))
	for s := 0; s < sampleSubsets; s++ {
		keep := make([]bool, n)
		for i := range keep {
			keep[i] = rng.IntN(2) == 1
		}
		out = append(out, keep)
	}
	return out
}

func boolBytes(b []bool) []byte {
	out := make([]byte, len(b))
	for i, x := range b {
		if x {
			out[i] = 1
		}
	}
	return out
}

func bytesBool(b []byte) []bool {
	out := make([]bool, len(b))
	for i, x := range b {
		out[i] = x == 1
	}
	return out
}

// bitmapBytes returns the allocation bitmap of v, bit for bit.
func bitmapBytes(v *Volume) ([]byte, error) {
	a, err := v.newAllocator()
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, (a.bits+7)/8)
	for n := uint32(0); n < a.bits; n += 8 {
		b, ok := a.byteAt(int64(n / 8))
		if !ok {
			return nil, fmt.Errorf("the bitmap cannot be read at byte %d: %v", n/8, a.err)
		}
		out = append(out, b)
	}
	return out, nil
}

// replayedBitmap is the bitmap of img once its journal is replayed.
func replayedBitmap(t *testing.T, img []byte) []byte {
	t.Helper()
	v, err := Open(bytesReaderAt(img), int64(len(img)), WithJournalReplay())
	if err != nil {
		t.Fatal(err)
	}
	b, err := bitmapBytes(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

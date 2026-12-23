// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

package hfsplus

import (
	"os"
	"strconv"
	"testing"
)

// crashStrideEnv thins the dense crash-oracle sweeps (checkJWScenario) on the
// emulated CI lanes, where every sector write costs ~4-30x a native one: with
// HFSPLUS_CRASH_STRIDE=N only every Nth event prefix is a crash point, plus the
// edges of every commit (thinnedPoints). Unset or 1 is the dense sweep, which every
// native lane and every local run keeps. The scenarios that choose their own crash
// points (s.points: the big-endian oracle, wraparound) are never thinned.
const crashStrideEnv = "HFSPLUS_CRASH_STRIDE"

// crashStride is the stride the environment asks for; a malformed value fails the
// test rather than silently running the dense sweep.
func crashStride(t testing.TB) int {
	t.Helper()
	raw := os.Getenv(crashStrideEnv)
	if raw == "" {
		return 1
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 1000 {
		t.Fatalf("%s=%q: want an integer in 1..1000", crashStrideEnv, raw)
	}
	return n
}

// thinnedPoints is the crash-point set of a stride-thinned sweep over the events
// ev: every stride-th prefix, the first and the last, for every commit its start,
// its end and the prefixes next to them, and for every barrier the prefix right
// before it (i: the barrier group is complete and not yet durable, the only point
// where its last write is tested alone, omitted or torn) and right after it (i+1:
// the group just became durable).
func thinnedPoints(ev []crashEvent, starts, ends []int, stride int) map[int]bool {
	n := len(ev)
	pts := map[int]bool{0: true, n: true}
	for p := 0; p <= n; p += stride {
		pts[p] = true
	}
	for i, e := range ev {
		if e.sync {
			pts[i], pts[i+1] = true, true
		}
	}
	for k := range starts {
		for _, p := range []int{starts[k], starts[k] + 1, ends[k] - 1, ends[k], ends[k] + 1} {
			if p >= 0 && p <= n {
				pts[p] = true
			}
		}
	}
	return pts
}

// thinnedFloor is the minimum number of crash images a thinned sweep must
// produce: the dense floor (100) scaled by the stride, never below 1 so that a
// stride above 100 cannot disable the anti-vacuity check.
func thinnedFloor(stride int) int {
	return max(1, 100/stride)
}

func TestThinnedFloorNeverReachesZero(t *testing.T) {
	for stride, want := range map[int]int{1: 100, 8: 12, 100: 1, 101: 1, 1000: 1} {
		if got := thinnedFloor(stride); got != want {
			t.Errorf("thinnedFloor(%d) = %d, want %d", stride, got, want)
		}
	}
}

func TestCrashStrideParsing(t *testing.T) {
	t.Setenv(crashStrideEnv, "")
	if got := crashStride(t); got != 1 {
		t.Errorf("unset: stride %d, want 1", got)
	}
	t.Setenv(crashStrideEnv, "4")
	if got := crashStride(t); got != 4 {
		t.Errorf("4: stride %d", got)
	}
}

func TestThinnedPointsKeepTheCommitEdges(t *testing.T) {
	ev := make([]crashEvent, 100)
	starts, ends := []int{10, 40}, []int{30, 70}
	pts := thinnedPoints(ev, starts, ends, 16)
	for _, p := range []int{0, 100, 16, 32, 48, 64, 80, 96, 10, 11, 29, 30, 31, 40, 41, 69, 70, 71} {
		if !pts[p] {
			t.Errorf("crash point %d is missing", p)
		}
	}
	if pts[17] || pts[55] {
		t.Errorf("points between the stride and the edges were kept: %v", pts)
	}
	if got := len(thinnedPoints(ev, starts, ends, 1)); got != 101 {
		t.Errorf("stride 1 keeps %d points of 101", got)
	}
}

// On a real scenario (k=1..4, the dense gate of PR 3) every point right before and
// right after a barrier survives the thinning, at the CI stride and beyond.
func TestThinnedPointsKeepEveryBarrierOfARealScenario(t *testing.T) {
	img, _ := journalImage(t, 0x40000, 100, 0x4400)
	ev, starts, ends, _, _, _ := runJWScenario(t, jwScenario{name: "k=1..4", img: img, ops: mkdirOps(4)})
	sev, sstarts, sends := splitSectors(ev, starts, ends)
	barriers := 0
	for _, stride := range []int{8, 64} {
		pts := thinnedPoints(sev, sstarts, sends, stride)
		barriers = 0
		for i, e := range sev {
			if !e.sync {
				continue
			}
			barriers++
			if !pts[i] || !pts[i+1] {
				t.Errorf("stride %d: barrier at event %d: before kept %v, after kept %v", stride, i, pts[i], pts[i+1])
			}
		}
		if len(pts) >= len(sev)+1 && stride > 1 {
			t.Errorf("stride %d thinned nothing: %d of %d points", stride, len(pts), len(sev)+1)
		}
	}
	if barriers < 5 {
		t.Errorf("only %d barriers in the scenario", barriers)
	}
}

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

// thinnedPoints is the crash-point set of a stride-thinned sweep over n events:
// every stride-th prefix, the first and the last, and for every commit its start,
// its end and the prefixes next to them (the points where a commit begins to
// reach the medium and where its last write and header land).
func thinnedPoints(starts, ends []int, n, stride int) map[int]bool {
	pts := map[int]bool{0: true, n: true}
	for p := 0; p <= n; p += stride {
		pts[p] = true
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
	starts, ends := []int{10, 40}, []int{30, 70}
	pts := thinnedPoints(starts, ends, 100, 16)
	for _, p := range []int{0, 100, 16, 32, 48, 64, 80, 96, 10, 11, 29, 30, 31, 40, 41, 69, 70, 71} {
		if !pts[p] {
			t.Errorf("crash point %d is missing", p)
		}
	}
	if pts[17] || pts[55] {
		t.Errorf("points between the stride and the edges were kept: %v", pts)
	}
	if got := len(thinnedPoints(starts, ends, 100, 1)); got != 101 {
		t.Errorf("stride 1 keeps %d points of 101", got)
	}
}

// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

//go:build darwin

package hfsplus

import (
	"os/exec"
	"testing"
)

// fsckImage runs the real fsck_hfs -n over the image at path; the test is
// reported as skipped (t.Skipf, never a silent pass) when hdiutil or fsck_hfs is
// missing. It is the last step of its caller. The verdict line is parsed by
// fsckClean.
func fsckImage(t *testing.T, path string) {
	t.Helper()
	for _, tool := range []string{"hdiutil", "fsck_hfs"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s unavailable: the fsck step cannot run (everything before it passed)", tool)
		}
	}
	dev := attachRaw(t, path, true)
	defer detach(dev)
	fsckClean(t, dev)
}

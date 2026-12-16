// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

//go:build darwin

package hfsplus

import (
	"os/exec"
	"testing"
)

// fsckImage runs the real fsck_hfs -n over the image at path, skipping that
// step (not the test) when hdiutil or fsck_hfs is missing. The verdict line is
// parsed by fsckClean.
func fsckImage(t *testing.T, path string) {
	t.Helper()
	for _, tool := range []string{"hdiutil", "fsck_hfs"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Logf("%s unavailable: fsck step skipped", tool)
			return
		}
	}
	dev := attachRaw(t, path, true)
	defer detach(dev)
	fsckClean(t, dev)
}

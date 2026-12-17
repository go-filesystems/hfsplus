// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

//go:build !darwin

package hfsplus

import "testing"

// fsckImage is the darwin-only fsck_hfs step; elsewhere there is no fsck.
func fsckImage(t *testing.T, path string) { t.Helper() }

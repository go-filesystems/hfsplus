// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

package hfsplus

import "time"

// SetClock makes every date a later mutation writes (new files' and folders'
// create/modify dates, and the attributeModDate that Chtimes and the chmod
// family refresh) come from now instead of the wall clock. With
// FormatConfig.Clock set to the same function, an image built from the same
// inputs is the same bytes, which a reproducible release needs. A nil now
// restores the wall clock. Call it before the first mutation, not while one
// runs: like the rest of Volume's mutators it is not synchronised.
func (v *Volume) SetClock(now func() time.Time) {
	v.clock = now
}

// stamp is the time a mutation writes: the volume's clock if SetClock gave
// one, else def (the package's wall clock, which tests pin).
func (v *Volume) stamp(def func() time.Time) time.Time {
	if v.clock != nil {
		return v.clock()
	}
	return def()
}

package hfsplus

import "testing"

// The journaled close decides from the primary header's unmounted bit alone
// (cleanOnDisk); the alternate's bit is read at open (altCleanOnDisk) but the
// journaled path never looks at it. A volume whose two headers disagree (a crash
// between the two header writes of a mount or unmount) must still end as a
// reader of either header would expect: no header that said "dirty" may be
// turned into "clean" over a journal this session did not replay.
func TestJournalCloseWithDisagreeingHeaders(t *testing.T) {
	cases := []struct {
		name                string
		primClean, altClean bool
	}{
		{"primary clean, alternate dirty", true, false},
		{"primary dirty, alternate clean", false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			img, _ := journalImage(t, 0x80000, 1000, 0x4400)
			for off, clean := range map[int]bool{volumeHeaderOffset: c.primClean, len(img) - 1024: c.altClean} {
				if clean {
					img[off+vhAttributes+2] |= byte(kHFSVolumeUnmountedBit >> 8)
				} else {
					img[off+vhAttributes+2] &^= byte(kHFSVolumeUnmountedBit >> 8)
				}
			}
			v, _, path := jwFile(t, img, true)
			if err := v.MkDir("/a", 0o755); err != nil {
				t.Fatal(err)
			}
			if err := v.Close(); err != nil {
				t.Fatal(err)
			}
			b := mustRead(t, path)
			prim := b[volumeHeaderOffset+vhAttributes+2]&byte(kHFSVolumeUnmountedBit>>8) != 0
			alt := b[len(b)-1024+vhAttributes+2]&byte(kHFSVolumeUnmountedBit>>8) != 0
			// The primary is the authority: a dirty primary must stay dirty on
			// BOTH headers (never an alternate marked clean over it), and a
			// clean primary leaves both clean. The alternate's own bit at open
			// cannot flip the decision either way.
			if prim != c.primClean || alt != c.primClean {
				t.Fatalf("primary clean=%v alternate clean=%v at open; after Close primary=%v alternate=%v, want both %v",
					c.primClean, c.altClean, prim, alt, c.primClean)
			}
		})
	}
}

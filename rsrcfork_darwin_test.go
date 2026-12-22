//go:build darwin

package hfsplus

import (
	"path/filepath"
	"testing"
)

// Apple's fsck_hfs finds no orphaned blocks and a right free count after an
// overwrite and a Truncate of a file that has a resource fork (review of PR #112,
// finding 1: it reported 3770 free blocks where 3765 were free).
func TestDarwinResourceForkSurvivesOverwriteFsckClean(t *testing.T) {
	requireTools(t)
	p := filepath.Join(t.TempDir(), "rsrc.img")
	v := formatFileVolume(t, p, 16<<20, FormatConfig{Label: "GORSRC"})
	if err := v.WriteFile("/f", []byte("first"), 0o644); err != nil {
		t.Fatal(err)
	}
	want := rsrcPlant(t, v, "/f", 5)
	if err := v.WriteFile("/f", make([]byte, 20000), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := v.Truncate("/f", 3); err != nil {
		t.Fatal(err)
	}
	if _, got := rsrcRead(t, v, "/f"); string(got) != string(want) {
		t.Fatal("the resource fork's bytes changed")
	}
	if err := v.WriteFile("/g", []byte("second"), 0o644); err != nil {
		t.Fatal(err)
	}
	rsrcPlant(t, v, "/g", 2)
	if err := v.DeleteFile("/g"); err != nil {
		t.Fatal(err)
	}
	v.Close()
	fsckImage(t, p)
}

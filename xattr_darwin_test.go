//go:build darwin

package hfsplus

import (
	"errors"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// xattrFsck has Apple's fsck_hfs check the (unmounted) image read-only.
func xattrFsck(t *testing.T, img string) {
	t.Helper()
	cmd := exec.Command("hdiutil", "attach", "-imagekey", "diskimage-class=CRawDiskImage", "-nomount", "-readonly", img)
	var stderr strings.Builder
	cmd.Stderr = &stderr // hdiutil warns on stderr on some hosts: only stdout names the device
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("hdiutil attach: %v: %s%s", err, out, stderr.String())
	}
	dev := strings.Fields(strings.SplitN(string(out), "\n", 2)[0])[0]
	defer detach(dev)
	fsckClean(t, dev)
}

func xattrCmd(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("xattr", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("xattr %v: %v: %s", args, err, out)
	}
	return string(out)
}

// TestDarwinXattrReadsWhatMacOSWrites: attributes set by `xattr -w` on a
// mounted volume (inline, empty and fork-data values, on a file, a folder and
// the root) are read back by this package.
func TestDarwinXattrReadsWhatMacOSWrites(t *testing.T) {
	requireTools(t)
	p := filepath.Join(t.TempDir(), "xr.img")
	v := formatFileVolume(t, p, 16<<20, FormatConfig{Label: "GOXR"})
	if err := v.MkDir("/DIR", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := v.WriteFile("/f.txt", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	v.Close()

	dev, mnt := mountRaw(t, p)
	waitMount(mnt)
	for path, attrs := range xattrFixtureValues() {
		for k, val := range attrs {
			xattrCmd(t, "-w", k, val, filepath.Join(mnt, path))
		}
	}
	detach(dev)
	xattrFsck(t, p)

	r, err := OpenFile(p)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for path, attrs := range xattrFixtureValues() {
		names, err := r.ListXattr(path)
		if err != nil {
			t.Fatal(err)
		}
		for k, val := range attrs {
			if !slices.Contains(names, k) {
				t.Errorf("%s: %q missing from %v", path, k, names)
			}
			got, err := r.GetXattr(path, k)
			if err != nil || string(got) != val {
				t.Errorf("%s %s: %d bytes, %v; want %d bytes", path, k, len(got), err, len(val))
			}
		}
	}
}

// TestDarwinXattrWritesWhatMacOSReads: attributes written (and replaced, and
// removed) by this package on a volume that has no attributes tree are read by
// `xattr`, and fsck_hfs accepts the volume: the tree this package creates, the
// has-attributes catalog flag, and the record order.
func TestDarwinXattrWritesWhatMacOSReads(t *testing.T) {
	requireTools(t)
	p := filepath.Join(t.TempDir(), "xw.img")
	v := formatFileVolume(t, p, 16<<20, FormatConfig{Label: "GOXW"})
	if err := v.MkDir("/DIR", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := v.WriteFile("/f.txt", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	set := func(path, name, val string) {
		t.Helper()
		if err := v.SetXattr(path, name, []byte(val)); err != nil {
			t.Fatalf("SetXattr(%s,%s): %v", path, name, err)
		}
	}
	set("/f.txt", "user.one", "1")
	set("/f.txt", "user.two", "two")
	set("/f.txt", "user.one", "replaced")
	set("/f.txt", "user.empty", "")
	set("/f.txt", "user.gone", "x")
	set("/DIR", "user.dir", "folder")
	set("/", "user.root", "root")
	set("/f.txt", "user.max", strings.Repeat("m", maxInlineXattr(attrsNodeSize)))
	if err := v.RemoveXattr("/f.txt", "user.gone"); err != nil {
		t.Fatal(err)
	}
	v.Close()
	xattrFsck(t, p)

	dev, mnt := mountRaw(t, p)
	defer detach(dev)
	waitMount(mnt)
	f := filepath.Join(mnt, "f.txt")
	for k, want := range map[string]string{"user.one": "replaced", "user.two": "two", "user.empty": "", "user.max": strings.Repeat("m", maxInlineXattr(attrsNodeSize))} {
		if got := xattrCmd(t, "-p", k, f); strings.TrimRight(got, "\n") != want {
			t.Errorf("xattr -p %s = %d bytes, want %d", k, len(got), len(want))
		}
	}
	if l := xattrCmd(t, "-l", f); strings.Contains(l, "user.gone") {
		t.Errorf("removed attribute still listed:\n%s", l)
	}
	if got := xattrCmd(t, "-p", "user.dir", filepath.Join(mnt, "DIR")); strings.TrimSpace(got) != "folder" {
		t.Errorf("folder attribute = %q", got)
	}
	if got := xattrCmd(t, "-p", "user.root", mnt); strings.TrimSpace(got) != "root" {
		t.Errorf("root attribute = %q", got)
	}
}

// TestDarwinXattrMutatesATreeMacOSBuilt: this package replaces and removes
// attributes in a tree Apple's code created, including a fork-data attribute
// whose blocks must be freed, and fsck_hfs still accepts the volume.
func TestDarwinXattrMutatesATreeMacOSBuilt(t *testing.T) {
	requireTools(t)
	p := filepath.Join(t.TempDir(), "xm.img")
	v := formatFileVolume(t, p, 16<<20, FormatConfig{Label: "GOXM"})
	if err := v.WriteFile("/f.txt", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	v.Close()
	dev, mnt := mountRaw(t, p)
	waitMount(mnt)
	xattrCmd(t, "-w", "user.big", strings.Repeat("0123456789", 1500), filepath.Join(mnt, "f.txt"))
	xattrCmd(t, "-w", "user.keep", "kept", filepath.Join(mnt, "f.txt"))
	detach(dev)

	w, err := OpenFileWritable(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.RemoveXattr("/f.txt", "user.big"); err != nil {
		t.Fatal(err)
	}
	if err := w.SetXattr("/f.txt", "user.new", []byte("fresh")); err != nil {
		t.Fatal(err)
	}
	if err := w.SetXattr("/f.txt", "user.keep", []byte("changed")); err != nil {
		t.Fatal(err)
	}
	w.Close()
	xattrFsck(t, p)

	dev, mnt = mountRaw(t, p)
	defer detach(dev)
	waitMount(mnt)
	f := filepath.Join(mnt, "f.txt")
	if l := xattrCmd(t, "-l", f); strings.Contains(l, "user.big") {
		t.Errorf("removed fork attribute still listed:\n%s", l)
	}
	for k, want := range map[string]string{"user.new": "fresh", "user.keep": "changed"} {
		if got := xattrCmd(t, "-p", k, f); strings.TrimSpace(got) != want {
			t.Errorf("xattr -p %s = %q, want %q", k, got, want)
		}
	}
}

// TestDarwinXattrDeleteLeavesNoOrphans: deleting a file and a folder that carry
// attributes deletes their attribute records, so fsck_hfs counts none left
// (it reported "Incorrect number of extended attributes" before).
func TestDarwinXattrDeleteLeavesNoOrphans(t *testing.T) {
	requireTools(t)
	p := filepath.Join(t.TempDir(), "orph.img")
	v := formatFileVolume(t, p, 16<<20, FormatConfig{Label: "GODO"})
	if err := v.WriteFile("/f.txt", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := v.MkDir("/D", 0o755); err != nil {
		t.Fatal(err)
	}
	for _, a := range []struct{ p, n, v string }{{"/f.txt", "user.a", "1"}, {"/f.txt", "user.c", "3"}, {"/D", "user.b", "2"}} {
		if err := v.SetXattr(a.p, a.n, []byte(a.v)); err != nil {
			t.Fatal(err)
		}
	}
	if err := v.DeleteFile("/f.txt"); err != nil {
		t.Fatal(err)
	}
	if err := v.DeleteDir("/D"); err != nil {
		t.Fatal(err)
	}
	v.Close()
	xattrFsck(t, p)
}

// TestDarwinXattrSurvivesOverwrite: a Truncate and an overwriting WriteFile keep
// the file's CNID, hence its attributes, and fsck_hfs finds
// the volume consistent (the has-attributes flag and the attribute count agree).
func TestDarwinXattrSurvivesOverwrite(t *testing.T) {
	requireTools(t)
	p := filepath.Join(t.TempDir(), "keep.img")
	v := formatFileVolume(t, p, 16<<20, FormatConfig{Label: "GOKEEP"})
	if err := v.WriteFile("/f.txt", []byte("first"), 0o644); err != nil {
		t.Fatal(err)
	}
	big := []byte(strings.Repeat("0123456789", 300)) // the driver writes inline records only
	for _, a := range []struct {
		n string
		v []byte
	}{{"user.small", []byte("hello")}, {"user.big", big}} {
		if err := v.SetXattr("/f.txt", a.n, a.v); err != nil {
			t.Fatal(err)
		}
	}
	check := func(step string) {
		t.Helper()
		for _, a := range []struct {
			n string
			v []byte
		}{{"user.small", []byte("hello")}, {"user.big", big}} {
			if got, err := v.GetXattr("/f.txt", a.n); err != nil || string(got) != string(a.v) {
				t.Fatalf("%s: GetXattr(%s) = %d bytes, %v", step, a.n, len(got), err)
			}
		}
	}
	if err := v.Truncate("/f.txt", 2); err != nil {
		t.Fatal(err)
	}
	check("truncate")
	if err := v.WriteFile("/f.txt", []byte(strings.Repeat("y", 40000)), 0o644); err != nil {
		t.Fatal(err)
	}
	check("overwrite")
	if got, err := v.ReadFile("/f.txt"); err != nil || len(got) != 40000 {
		t.Fatalf("ReadFile = %d bytes, %v", len(got), err)
	}
	v.Close()
	xattrFsck(t, p)
}

// TestDarwinXattrLongMultiByteName: names are limited to 127 UTF-8 bytes
// (XATTR_MAXNAMELEN); a 127-byte multi-byte name is accepted and macOS reads it,
// a 128-byte one is refused.
func TestDarwinXattrLongMultiByteName(t *testing.T) {
	requireTools(t)
	p := filepath.Join(t.TempDir(), "name.img")
	v := formatFileVolume(t, p, 16<<20, FormatConfig{Label: "GOLN"})
	if err := v.WriteFile("/f.txt", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	name := strings.Repeat("é", 63) + "a" // 127 bytes
	if err := v.SetXattr("/f.txt", name, []byte("v")); err != nil {
		t.Fatalf("127-byte name: %v", err)
	}
	if err := v.SetXattr("/f.txt", name+"b", []byte("v")); !errors.Is(err, ErrXattrName) {
		t.Fatalf("128-byte name: %v, want ErrXattrName", err)
	}
	v.Close()
	xattrFsck(t, p)
	dev, mnt := mountRaw(t, p)
	defer detach(dev)
	waitMount(mnt)
	if got := xattrCmd(t, "-p", name, filepath.Join(mnt, "f.txt")); strings.TrimSpace(got) != "v" {
		t.Errorf("xattr -p = %q", got)
	}
}

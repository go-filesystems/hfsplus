//go:build darwin

package hfsplus

import (
	"compress/gzip"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestXattrRegenerateFixture(t *testing.T) {
	if os.Getenv("HFSPLUS_REGEN_XATTR") != "1" {
		t.Skip("set HFSPLUS_REGEN_XATTR=1 (macOS) to rebuild " + xattrFixture)
	}
	img := filepath.Join(t.TempDir(), "x.img")
	if err := os.WriteFile(img, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(img, 16<<20); err != nil {
		t.Fatal(err)
	}
	run := func(name string, args ...string) string {
		t.Helper()
		cmd := exec.Command(name, args...)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s %v: %v\n%s%s", name, args, err, out, stderr.String())
		}
		return string(out)
	}
	disk := strings.TrimSpace(run("hdiutil", "attach", "-imagekey", "diskimage-class=CRawDiskImage", "-nomount", img))
	detachDisk := func() { _ = exec.Command("hdiutil", "detach", disk).Run() }
	defer detachDisk()
	run("newfs_hfs", "-v", "XATTR", disk)
	run("diskutil", "mount", disk)
	mnt := "/Volumes/XATTR"
	if err := os.Mkdir(filepath.Join(mnt, "DIR"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mnt, "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for p, attrs := range xattrFixtureValues() {
		for k, val := range attrs {
			run("xattr", "-w", k, val, filepath.Join(mnt, p))
		}
	}
	run("diskutil", "unmount", mnt)
	detachDisk()
	in, err := os.Open(img)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.Create(xattrFixture)
	if err != nil {
		t.Fatal(err)
	}
	zw, _ := gzip.NewWriterLevel(out, gzip.BestCompression)
	if _, err := io.Copy(zw, in); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	out.Close()
}

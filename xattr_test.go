package hfsplus

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// xattrFixture is an HFS+ image written by Apple's implementation: newfs_hfs
// on a raw image, mounted, then `xattr -w` on a file, a folder and the root,
// including one value too large for an inline record (fork-data record).
// Regenerate on macOS with HFSPLUS_REGEN_XATTR=1.
const xattrFixture = "testdata/xattr-hfsplus.img.gz"

// xattrFixtureValues are the attributes the fixture holds, keyed by path.
func xattrFixtureValues() map[string]map[string]string {
	return map[string]map[string]string{
		"/f.txt": {
			"user.small": "hello",
			"user.empty": "",
			"user.big":   strings.Repeat("0123456789", 1500), // 15000 bytes: fork-data record
		},
		"/DIR": {"user.dir": "on a folder"},
		"/":    {"user.root": "on the root"},
	}
}

// openXattrFixture unpacks the macOS-written image and opens it (writable
// when rw is set).
func openXattrFixture(t *testing.T, rw bool) *Volume {
	t.Helper()
	gz, err := os.Open(xattrFixture)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	zr, err := gzip.NewReader(gz)
	if err != nil {
		t.Fatal(err)
	}
	img := filepath.Join(t.TempDir(), "x.img")
	out, err := os.Create(img)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, zr); err != nil {
		t.Fatal(err)
	}
	out.Close()
	var v *Volume
	if rw {
		v, err = OpenFileWritable(img)
	} else {
		v, err = OpenFile(img)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v.Close() })
	return v
}

func TestXattrReadsAppleWrittenFixture(t *testing.T) {
	v := openXattrFixture(t, false)
	for p, want := range xattrFixtureValues() {
		names, err := v.ListXattr(p)
		if err != nil {
			t.Fatalf("ListXattr(%s): %v", p, err)
		}
		for n, val := range want {
			if !slices.Contains(names, n) {
				t.Errorf("ListXattr(%s) = %v, missing %q", p, names, n)
			}
			got, err := v.GetXattr(p, n)
			if err != nil {
				t.Fatalf("GetXattr(%s,%s): %v", p, n, err)
			}
			if string(got) != val {
				t.Errorf("GetXattr(%s,%s) = %d bytes, want %d", p, n, len(got), len(val))
			}
		}
	}
	if _, err := v.GetXattr("/f.txt", "user.nope"); !errors.Is(err, ErrXattrNotFound) {
		t.Errorf("absent attribute: %v, want ErrXattrNotFound", err)
	}
	if _, err := v.GetXattr("/nope", "user.small"); err == nil {
		t.Error("absent path: want an error")
	}
}

func TestXattrRemovesAForkAttributeAndFreesItsBlocks(t *testing.T) {
	v := openXattrFixture(t, true)
	before := v.vh.FreeBlocks
	if err := v.RemoveXattr("/f.txt", "user.big"); err != nil {
		t.Fatal(err)
	}
	if v.vh.FreeBlocks <= before {
		t.Errorf("free blocks %d -> %d, want an increase", before, v.vh.FreeBlocks)
	}
	if _, err := v.GetXattr("/f.txt", "user.big"); !errors.Is(err, ErrXattrNotFound) {
		t.Errorf("after remove: %v", err)
	}
	if got, err := v.GetXattr("/f.txt", "user.small"); err != nil || string(got) != "hello" {
		t.Errorf("neighbour damaged: %q, %v", got, err)
	}
}

func xattrVolume(t *testing.T) *Volume {
	v, _ := xattrVolumeAt(t)
	return v
}

func xattrVolumeAt(t *testing.T) (*Volume, string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "xa.img")
	if _, err := Format(p, 16<<20, FormatConfig{Label: "XATTR"}); err != nil {
		t.Fatalf("Format: %v", err)
	}
	v, err := OpenFileWritable(p)
	if err != nil {
		t.Fatalf("OpenFileWritable: %v", err)
	}
	t.Cleanup(func() { _ = v.Close() })
	return v, p
}

func TestXattrRoundTripCreatesTheTree(t *testing.T) {
	v, path := xattrVolumeAt(t)
	if err := v.WriteFile("/f.txt", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if v.attrsTree != nil {
		t.Fatal("a fresh volume should have no attributes tree")
	}
	if names, err := v.ListXattr("/f.txt"); err != nil || len(names) != 0 {
		t.Fatalf("fresh list = %v, %v", names, err)
	}
	if err := v.SetXattr("/f.txt", "user.a", []byte("one")); err != nil {
		t.Fatal(err)
	}
	if v.attrsTree == nil {
		t.Fatal("no attributes tree after the first set")
	}
	if err := v.SetXattr("/f.txt", "user.a", []byte("two")); err != nil { // replace
		t.Fatal(err)
	}
	if err := v.SetXattr("/f.txt", "user.e", nil); err != nil {
		t.Fatal(err)
	}
	if err := v.SetXattr("/", "user.root", []byte("r")); err != nil {
		t.Fatal(err)
	}
	if got, err := v.GetXattr("/f.txt", "user.a"); err != nil || string(got) != "two" {
		t.Fatalf("get = %q, %v", got, err)
	}
	if got, err := v.GetXattr("/f.txt", "user.e"); err != nil || len(got) != 0 {
		t.Fatalf("empty get = %q, %v", got, err)
	}
	names, _ := v.ListXattr("/f.txt")
	slices.Sort(names)
	if !slices.Equal(names, []string{"user.a", "user.e"}) {
		t.Fatalf("list = %v", names)
	}
	// Reopen: the data is on disk, not in a cache.
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := OpenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if got, err := r.GetXattr("/", "user.root"); err != nil || string(got) != "r" {
		t.Fatalf("reopened root get = %q, %v", got, err)
	}
	if err := r.SetXattr("/f.txt", "user.b", nil); err == nil {
		t.Error("a read-only volume accepted SetXattr")
	}
}

func TestXattrRemoveClearsTheCatalogFlag(t *testing.T) {
	v := xattrVolume(t)
	if err := v.WriteFile("/f.txt", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	hasFlag := func() bool {
		parent, name, _, err := v.xattrTarget("/f.txt")
		if err != nil {
			t.Fatal(err)
		}
		body, _, err := v.recordBody(parent, name)
		if err != nil {
			t.Fatal(err)
		}
		return body[3]&0x04 != 0
	}
	if hasFlag() {
		t.Fatal("flag set on a fresh file")
	}
	_ = v.SetXattr("/f.txt", "user.a", []byte("1"))
	_ = v.SetXattr("/f.txt", "user.b", []byte("2"))
	if !hasFlag() {
		t.Fatal("flag not set")
	}
	if err := v.RemoveXattr("/f.txt", "user.a"); err != nil {
		t.Fatal(err)
	}
	if !hasFlag() {
		t.Fatal("flag cleared while an attribute remains")
	}
	if err := v.RemoveXattr("/f.txt", "user.b"); err != nil {
		t.Fatal(err)
	}
	if hasFlag() {
		t.Fatal("flag still set after the last removal")
	}
	if err := v.RemoveXattr("/f.txt", "user.b"); !errors.Is(err, ErrXattrNotFound) {
		t.Fatalf("second remove: %v", err)
	}
}

func TestXattrManyAttributesSplitTheTree(t *testing.T) {
	v := xattrVolume(t)
	const n = 60
	val := bytes.Repeat([]byte{'v'}, 3000)
	for i := range n {
		f := fmt.Sprintf("/f%02d", i)
		if err := v.WriteFile(f, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := v.SetXattr(f, fmt.Sprintf("user.n%d", i), val); err != nil {
			t.Fatalf("set %d: %v", i, err)
		}
	}
	for i := range n {
		got, err := v.GetXattr(fmt.Sprintf("/f%02d", i), fmt.Sprintf("user.n%d", i))
		if err != nil || !bytes.Equal(got, val) {
			t.Fatalf("get %d: %d bytes, %v", i, len(got), err)
		}
	}
	for i := 0; i < n; i += 2 {
		if err := v.RemoveXattr(fmt.Sprintf("/f%02d", i), fmt.Sprintf("user.n%d", i)); err != nil {
			t.Fatalf("remove %d: %v", i, err)
		}
	}
	for i := range n {
		_, err := v.GetXattr(fmt.Sprintf("/f%02d", i), fmt.Sprintf("user.n%d", i))
		if (i%2 == 0) != errors.Is(err, ErrXattrNotFound) {
			t.Fatalf("after removals, %d: %v", i, err)
		}
	}
}

func TestXattrRefusals(t *testing.T) {
	v := xattrVolume(t)
	if err := v.WriteFile("/f.txt", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("a", 128)
	for _, bad := range []string{"", long, "bad\xffname"} {
		if err := v.SetXattr("/f.txt", bad, nil); !errors.Is(err, ErrXattrName) {
			t.Errorf("SetXattr(%q) = %v, want ErrXattrName", bad, err)
		}
	}
	if err := v.SetXattr("/f.txt", strings.Repeat("a", 127), []byte("ok")); err != nil {
		t.Errorf("127-unit name refused: %v", err)
	}
	if err := v.SetXattr("/f.txt", "user.big", make([]byte, maxInlineXattr(attrsNodeSize)+1)); !errors.Is(err, ErrXattrTooLarge) {
		t.Errorf("oversized value: %v, want ErrXattrTooLarge", err)
	}
	if err := v.SetXattr("/f.txt", "user.max", make([]byte, maxInlineXattr(attrsNodeSize))); err != nil {
		t.Errorf("largest inline value refused: %v", err)
	}
	if err := v.SetXattr("/missing", "user.a", nil); err == nil {
		t.Error("absent path accepted")
	}
}

func TestXattrDecodersRefuseMalformedRecords(t *testing.T) {
	good := encodeAttrKey(16, 0, []uint16{'a'})
	if _, ok := parseAttrKey(good); !ok {
		t.Fatal("well-formed key refused")
	}
	for i := range len(good) {
		if _, ok := parseAttrKey(good[:i]); ok {
			t.Errorf("truncated key (%d bytes) accepted", i)
		}
	}
	over := encodeAttrKey(16, 0, make([]uint16, maxXattrNameUnits+1))
	if _, ok := parseAttrKey(over); ok {
		t.Error("128-unit name accepted")
	}
	inline := encodeInlineAttr([]byte("abc"))
	if d, err := parseAttrData(inline); err != nil || string(d.value) != "abc" {
		t.Fatalf("inline round trip: %v %v", d, err)
	}
	for i := range attrInlineHeader + 3 { // the pad byte after the value is optional
		if err := mutateNoPanic(func() error { _, err := parseAttrData(inline[:i]); return err }); !errors.Is(err, ErrCorrupt) {
			t.Errorf("truncated data (%d) = %v", i, err)
		}
	}
	lie := append([]byte(nil), inline...)
	lie[12], lie[13], lie[14], lie[15] = 0xff, 0xff, 0xff, 0xff // attrSize 4 GiB-1
	if _, err := parseAttrData(lie); !errors.Is(err, ErrCorrupt) {
		t.Errorf("huge attrSize = %v", err)
	}
	if _, err := parseAttrData([]byte{0, 0, 0, 0x99, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}); !errors.Is(err, ErrCorrupt) {
		t.Errorf("unknown type = %v", err)
	}
}

func FuzzParseAttrRecord(f *testing.F) {
	f.Add(encodeAttrKey(16, 0, []uint16{'u', 's'}), encodeInlineAttr([]byte("hello")))
	f.Add(encodeAttrKey(2, 7, nil), make([]byte, 88))
	f.Add([]byte{0, 12, 0, 0, 0, 0, 0, 2, 0, 0, 0, 0, 0, 0}, []byte{0, 0, 0, 0x30})
	f.Fuzz(func(t *testing.T, key, data []byte) {
		if k, ok := parseAttrKey(key); ok {
			if len(k.name) > maxXattrNameUnits {
				t.Fatalf("name of %d units accepted", len(k.name))
			}
			// The pad word (bytes 2-3) is reserved and not part of the key's meaning.
			n := 2 + (int(key[0])<<8 | int(key[1]))
			canon := append([]byte(nil), key[:n]...)
			canon[2], canon[3] = 0, 0
			if !bytes.Equal(encodeAttrKey(k.fileID, k.startBlock, k.name), canon) {
				t.Fatal("key does not re-encode to itself")
			}
		}
		if d, err := parseAttrData(data); err == nil && d.kind == attrInlineData && len(d.value) > len(data) {
			t.Fatal("inline value longer than its record")
		}
	})
}

package hfsplus

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
)

// Forged attributes trees: every refusal asserted by its exact error, built byte
// by byte from an image the code itself wrote (or the macOS-written fixture).

var errSeam = errors.New("injected at the seam")

func xaOpen(t *testing.T, img []byte) (*Volume, *faultRW) {
	t.Helper()
	f := &faultRW{img: img}
	v, err := OpenWritableAt(f, int64(len(img)))
	if err != nil {
		t.Fatalf("OpenWritableAt: %v", err)
	}
	return v, f
}

// xaBase returns an image holding files /a and /b, with user.a=1 on /a and
// user.b=2 on /b (so the attributes tree exists and has one leaf of two records).
func xaBase(t *testing.T, withAttrs bool) []byte {
	t.Helper()
	base, err := Mkfs(8<<20, FormatConfig{Label: "XFORGE"})
	if err != nil {
		t.Fatal(err)
	}
	v, f := xaOpen(t, base)
	for _, p := range []string{"/a", "/b"} {
		if err := v.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if withAttrs {
		if err := v.SetXattr("/a", "user.a", []byte("1")); err != nil {
			t.Fatal(err)
		}
		if err := v.SetXattr("/b", "user.b", []byte("2")); err != nil {
			t.Fatal(err)
		}
	}
	return bytes.Clone(f.img)
}

func xaFixtureImage(t *testing.T) []byte {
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
	img, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return img
}

// xaGeo locates the attributes tree inside an image.
type xaGeo struct {
	img   []byte
	ns    int
	base  int64
	nodes int
	root  uint32
}

func xaGeometry(t *testing.T, img []byte) xaGeo {
	t.Helper()
	bs := int64(binary.BigEndian.Uint32(img[1024+40:]))
	fd := img[1024+0x160:]
	logical := int64(binary.BigEndian.Uint64(fd[0:8]))
	start := int64(binary.BigEndian.Uint32(fd[16:20]))
	g := xaGeo{img: img, base: start * bs}
	hdr := img[g.base+14:]
	g.ns = int(binary.BigEndian.Uint16(hdr[18:20]))
	g.root = binary.BigEndian.Uint32(hdr[2:6])
	if g.ns == 0 || logical == 0 {
		t.Fatalf("no attributes tree in the image (node size %d, size %d)", g.ns, logical)
	}
	g.nodes = int(logical) / g.ns
	return g
}

func (g xaGeo) node(n uint32) []byte {
	o := g.base + int64(n)*int64(g.ns)
	return g.img[o : o+int64(g.ns)]
}

// off returns the offset-table entry i of node nd (entry n is the free space).
func (g xaGeo) off(nd []byte, i int) int {
	return int(binary.BigEndian.Uint16(nd[g.ns-2*(i+1):]))
}

func (g xaGeo) setOff(nd []byte, i, v int) {
	binary.BigEndian.PutUint16(nd[g.ns-2*(i+1):], uint16(v))
}

func (g xaGeo) rec(nd []byte, i int) []byte { return nd[g.off(nd, i):g.off(nd, i+1)] }

// xaRecord is one leaf record, aliasing the image.
type xaRecord struct {
	key  attrKey
	data []byte
}

func (g xaGeo) leafRecords(t *testing.T) []xaRecord {
	var out []xaRecord
	for n := 1; n < g.nodes; n++ {
		nd := g.node(uint32(n))
		if nd[8] != 0xFF {
			continue
		}
		for i := 0; i < int(binary.BigEndian.Uint16(nd[10:12])); i++ {
			rec := g.rec(nd, i)
			k, ok := parseAttrKey(rec)
			if !ok {
				t.Fatalf("node %d record %d: bad key in an image we wrote", n, i)
			}
			data, _ := recordData(rec)
			out = append(out, xaRecord{k, data})
		}
	}
	return out
}

func TestXattrForgedTreesAreRefusedExactly(t *testing.T) {
	cases := []struct {
		name   string
		tamper func(g xaGeo, root []byte)
	}{
		{"root node is a header node", func(g xaGeo, root []byte) { root[8] = 1 }},
		{"index node without records", func(g xaGeo, root []byte) {
			root[8] = 0
			binary.BigEndian.PutUint16(root[10:12], 0)
		}},
		{"index key too short", func(g xaGeo, root []byte) {
			root[8] = 0
			binary.BigEndian.PutUint16(g.rec(root, 0)[0:2], 11)
		}},
		{"index child missing", func(g xaGeo, root []byte) {
			root[8] = 0
			kl := int(binary.BigEndian.Uint16(g.rec(root, 0)[0:2]))
			g.setOff(root, 1, g.off(root, 0)+2+kl)
		}},
		{"leaf key too short", func(g xaGeo, root []byte) {
			binary.BigEndian.PutUint16(g.rec(root, 0)[0:2], 11)
		}},
		{"leaf key name overruns", func(g xaGeo, root []byte) {
			r := g.rec(root, 0)
			binary.BigEndian.PutUint16(r[12:14], 200)
		}},
		{"leaf record without data", func(g xaGeo, root []byte) {
			kl := int(binary.BigEndian.Uint16(g.rec(root, 0)[0:2]))
			g.setOff(root, 1, g.off(root, 0)+2+kl)
		}},
		{"inline size lies", func(g xaGeo, root []byte) {
			r := g.rec(root, 0)
			kl := int(binary.BigEndian.Uint16(r[0:2]))
			binary.BigEndian.PutUint32(r[2+kl+12:], 0xFFFF)
		}},
		{"unknown record type", func(g xaGeo, root []byte) {
			r := g.rec(root, 0)
			kl := int(binary.BigEndian.Uint16(r[0:2]))
			binary.BigEndian.PutUint32(r[2+kl:], 0x99)
		}},
	}
	// The refusal's own words, where the generic ErrCorrupt would hide a guard
	// that was removed (the next check would refuse the same tree).
	msgs := map[string]string{
		"index key too short": "attributes index key",
		"index child missing": "attributes index child",
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			img := xaBase(t, true)
			g := xaGeometry(t, img)
			c.tamper(g, g.node(g.root))
			v, f := xaOpen(t, img)
			before := bytes.Clone(f.img)
			if err := mutateNoPanic(func() error { _, err := v.GetXattr("/a", "user.a"); return err }); !errors.Is(err, ErrCorrupt) {
				t.Errorf("GetXattr = %v, want ErrCorrupt", err)
			} else if want := msgs[c.name]; want != "" && !strings.Contains(err.Error(), want) {
				t.Errorf("GetXattr = %v, want it to say %q", err, want)
			}
			if err := mutateNoPanic(func() error { _, err := v.ListXattr("/a"); return err }); !errors.Is(err, ErrCorrupt) {
				t.Errorf("ListXattr = %v, want ErrCorrupt", err)
			}
			if err := mutateNoPanic(func() error { return v.SetXattr("/a", "user.a", []byte("9")) }); err == nil || isRecoveredPanic(err) {
				t.Errorf("SetXattr = %v, want a refusal", err)
			}
			if err := mutateNoPanic(func() error { return v.RemoveXattr("/a", "user.a") }); err == nil || isRecoveredPanic(err) {
				t.Errorf("RemoveXattr = %v, want a refusal", err)
			}
			if !bytes.Equal(before, f.img) {
				t.Error("a refused operation changed the image")
			}
		})
	}
}

func TestXattrForgedLeafChain(t *testing.T) {
	img := xaBase(t, true)
	g := xaGeometry(t, img)
	root := g.node(g.root)
	// The leaf's forward link leaves the tree: /a is answered from the first
	// leaf (a later fileID ends the scan), /b needs the next leaf and fails.
	binary.BigEndian.PutUint32(root[0:4], uint32(g.nodes+100))
	v, _ := xaOpen(t, img)
	if got, err := v.GetXattr("/a", "user.a"); err != nil || string(got) != "1" {
		t.Errorf("GetXattr(/a) = %q, %v, want 1", got, err)
	}
	if err := mutateNoPanic(func() error { _, err := v.GetXattr("/b", "user.b"); return err }); err == nil || isRecoveredPanic(err) || errors.Is(err, ErrXattrNotFound) {
		t.Errorf("GetXattr(/b) past a broken link = %v, want a read error", err)
	}
	if err := mutateNoPanic(func() error { _, err := v.ListXattr("/b"); return err }); err == nil || isRecoveredPanic(err) {
		t.Errorf("ListXattr(/b) past a broken link = %v, want a read error", err)
	}
	if err := mutateNoPanic(func() error { return v.RemoveXattr("/b", "user.b") }); isRecoveredPanic(err) {
		t.Errorf("RemoveXattr(/b) panicked: %v", err)
	}

	// The link reaches a node that is not a leaf.
	img = xaBase(t, true)
	g = xaGeometry(t, img)
	binary.BigEndian.PutUint32(g.node(g.root)[0:4], uint32(g.nodes-1))
	v, _ = xaOpen(t, img)
	if err := mutateNoPanic(func() error { _, err := v.GetXattr("/b", "user.b"); return err }); !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), "leaf chain") {
		t.Errorf("GetXattr through a non-leaf link = %v, want ErrCorrupt (leaf chain)", err)
	}
}

func TestXattrCorruptTreeHeaderIsReportedByEveryOperation(t *testing.T) {
	img := xaBase(t, true)
	g := xaGeometry(t, img)
	binary.BigEndian.PutUint16(g.img[g.base+14+18:], 0) // node size 0
	v, f := xaOpen(t, img)
	if v.attrsErr == nil {
		t.Fatal("a zero node size was accepted")
	}
	before := bytes.Clone(f.img)
	ops := map[string]func() error{
		"Get":    func() error { _, err := v.GetXattr("/a", "user.a"); return err },
		"List":   func() error { _, err := v.ListXattr("/a"); return err },
		"Set":    func() error { return v.SetXattr("/a", "user.a", []byte("1")) },
		"Remove": func() error { return v.RemoveXattr("/a", "user.a") },
		// The tree's own error comes before the value-size and path checks.
		"Set too large": func() error { return v.SetXattr("/a", "user.a", make([]byte, 5000)) },
		"Set no path":   func() error { return v.SetXattr("/nowhere", "user.a", []byte("1")) },
	}
	// A refused mutation aborts, which reopens the attributes tree and so
	// rebuilds attrsErr: compare the message and the class, not the instance.
	want := v.attrsErr.Error()
	for name, op := range ops {
		if err := mutateNoPanic(op); err == nil || err.Error() != want || !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s = %v, want the tree's own error %v", name, err, want)
		}
	}
	if !bytes.Equal(before, f.img) {
		t.Error("a refused operation changed the image")
	}
}

func TestXattrAttrWriterRefusesSmallNodes(t *testing.T) {
	v, _ := xaOpen(t, xaBase(t, true))
	tx, err := v.begin()
	if err != nil {
		t.Fatal(err)
	}
	orig := v.attrsTree.header.NodeSize
	t.Cleanup(func() { v.attrsTree.header.NodeSize = orig })
	v.attrsTree.header.NodeSize = 2048
	if _, err := tx.attrWriter(false); !errors.Is(err, ErrUnsupported) {
		t.Errorf("attrWriter with 2048-byte nodes = %v, want ErrUnsupported", err)
	}
	v.attrsTree.header.NodeSize = 4096
	if _, err := tx.attrWriter(false); errors.Is(err, ErrUnsupported) {
		t.Errorf("attrWriter with 4096-byte nodes = %v, want it accepted", err)
	}
	v.attrsTree.header.NodeSize = orig
	if bw, err := tx.attrWriter(false); err != nil || bw == nil {
		t.Errorf("attrWriter = %v, %v", bw, err)
	}
}

func TestXattrNoTreeWriterIsNilAndRemoveDoesNotCreateOne(t *testing.T) {
	v, f := xaOpen(t, xaBase(t, false))
	before := bytes.Clone(f.img)
	tx, err := v.begin()
	if err != nil {
		t.Fatal(err)
	}
	if bw, err := tx.attrWriter(false); bw != nil || err != nil {
		t.Errorf("attrWriter(false) without a tree = %v, %v, want nil, nil", bw, err)
	}
	if err := v.RemoveXattr("/a", "user.a"); !errors.Is(err, ErrXattrNotFound) {
		t.Errorf("RemoveXattr without a tree = %v, want ErrXattrNotFound", err)
	}
	if v.attrsTree != nil || !bytes.Equal(before, f.img) {
		t.Error("RemoveXattr created a tree or changed the image")
	}
}

func TestXattrNames(t *testing.T) {
	v, _ := xaOpen(t, xaBase(t, false))
	long := strings.Repeat("a", 127)
	if err := v.SetXattr("/a", long, []byte("v")); err != nil {
		t.Fatalf("127-unit name: %v", err)
	}
	if got, err := v.GetXattr("/a", long); err != nil || string(got) != "v" {
		t.Errorf("127-unit name read back: %q, %v", got, err)
	}
	// The bound is 127 UTF-8 BYTES (macOS XATTR_MAXNAMELEN), not UTF-16 units.
	for _, ok127 := range []string{
		strings.Repeat("\U0001F600", 31) + "abc", // 4*31+3 = 127 bytes
		strings.Repeat("é", 63) + "a",            // 2*63+1 = 127 bytes
	} {
		if len(ok127) != 127 {
			t.Fatalf("fixture is %d bytes", len(ok127))
		}
		if err := v.SetXattr("/a", ok127, nil); err != nil {
			t.Errorf("127-byte name: %v", err)
		}
	}
	for _, bad := range []string{
		"", "\xff", strings.Repeat("a", 128), strings.Repeat("\U0001F600", 64),
		strings.Repeat("é", 64),                   // 128 bytes, 64 units
		strings.Repeat("é", 127),                  // the reviewer's probe: 254 bytes
		strings.Repeat("\U0001F600", 31) + "abcd", // 128 bytes
		"user.a\x00b", "\x00",
	} {
		for op, fn := range map[string]func() error{
			"Get":    func() error { _, err := v.GetXattr("/a", bad); return err },
			"Set":    func() error { return v.SetXattr("/a", bad, nil) },
			"Remove": func() error { return v.RemoveXattr("/a", bad) },
		} {
			if err := mutateNoPanic(fn); !errors.Is(err, ErrXattrName) {
				t.Errorf("%s(%q...) = %v, want ErrXattrName", op, bad[:min(len(bad), 8)], err)
			}
		}
	}
	// The value bound is exact.
	max := maxInlineXattr(attrsNodeSize)
	if err := v.SetXattr("/a", "user.max", make([]byte, max)); err != nil {
		t.Errorf("value of %d bytes: %v", max, err)
	}
	if err := v.SetXattr("/a", "user.over", make([]byte, max+1)); !errors.Is(err, ErrXattrTooLarge) {
		t.Errorf("value of %d bytes = %v, want ErrXattrTooLarge", max+1, err)
	}
}

func TestXattrTargetErrors(t *testing.T) {
	v, f := xaOpen(t, xaBase(t, true))
	before := bytes.Clone(f.img)
	for _, p := range []string{"/nope", "/nope/x"} {
		ops := map[string]func() error{
			"Get":    func() error { _, err := v.GetXattr(p, "user.a"); return err },
			"List":   func() error { _, err := v.ListXattr(p); return err },
			"Set":    func() error { return v.SetXattr(p, "user.a", nil) },
			"Remove": func() error { return v.RemoveXattr(p, "user.a") },
		}
		for name, op := range ops {
			if err := mutateNoPanic(op); !errors.Is(err, ErrNotFound) {
				t.Errorf("%s(%s) = %v, want ErrNotFound", name, p, err)
			}
		}
	}
	if !bytes.Equal(before, f.img) {
		t.Error("a refused operation changed the image")
	}

	// A hard-link record is refused by all four.
	parent, name, _, err := v.xattrTarget("/b")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := v.begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.cw.patchRecord(parent, name, patchFileHardLink); err != nil {
		t.Fatal(err)
	}
	if err := tx.commit(); err != nil {
		t.Fatal(err)
	}
	ops := map[string]func() error{
		"Get":    func() error { _, err := v.GetXattr("/b", "user.b"); return err },
		"List":   func() error { _, err := v.ListXattr("/b"); return err },
		"Set":    func() error { return v.SetXattr("/b", "user.b", nil) },
		"Remove": func() error { return v.RemoveXattr("/b", "user.b") },
	}
	for name, op := range ops {
		if err := mutateNoPanic(op); !errors.Is(err, ErrUnsupported) {
			t.Errorf("%s on a hard link = %v, want ErrUnsupported", name, err)
		}
	}
}

func TestXattrSeamPropagatesEveryStep(t *testing.T) {
	type tc struct {
		step      string
		withAttrs bool
		op        func(v *Volume) error
	}
	set := func(v *Volume) error { return v.SetXattr("/a", "user.n", []byte("v")) }
	rm := func(v *Volume) error { return v.RemoveXattr("/a", "user.a") }
	get := func(v *Volume) error { _, err := v.GetXattr("/a", "user.a"); return err }
	list := func(v *Volume) error { _, err := v.ListXattr("/a"); return err }
	var cases []tc
	for _, s := range []string{"xattrTarget", "begin", "attrWriter", "attrRoom", "removeAttr", "insert", "patchRecord"} {
		cases = append(cases, tc{s, true, set})
	}
	for _, s := range []string{"allocContiguous", "readVolumeHeader", "newSpecialFork", "openBTree"} {
		cases = append(cases, tc{s, false, set})
	}
	for _, s := range []string{"xattrTarget", "begin", "attrWriter", "removeAttr", "hasAttrs", "patchRecord", "deleteByKey"} {
		cases = append(cases, tc{s, true, rm})
	}
	for _, s := range []string{"finderInfoKey", "recordBody"} {
		cases = append(cases, tc{s, true, get}, tc{s, true, list})
	}
	cases = append(cases, tc{"readNode", true, get}, tc{"readNode", true, list}) // writers descend with the shared engine's own readers
	for i, c := range cases {
		t.Run(fmt.Sprintf("%d-%s", i, c.step), func(t *testing.T) {
			v, f := xaOpen(t, xaBase(t, c.withAttrs))
			before := bytes.Clone(f.img)
			xattrHook = func(step string) error {
				if step == c.step {
					return errSeam
				}
				return nil
			}
			t.Cleanup(func() { xattrHook = nil })
			err := mutateNoPanic(func() error { return c.op(v) })
			xattrHook = nil
			if !errors.Is(err, errSeam) {
				t.Fatalf("step %s: got %v, want the injected error", c.step, err)
			}
			if !bytes.Equal(before, f.img) {
				t.Errorf("step %s: the image changed although the operation failed", c.step)
			}
			if c.withAttrs {
				w, _ := xaOpen(t, bytes.Clone(f.img))
				if got, err := w.GetXattr("/a", "user.a"); err != nil || string(got) != "1" {
					t.Errorf("step %s: user.a after the failure = %q, %v", c.step, got, err)
				}
			}
		})
	}
}

func TestXattrPureDecoders(t *testing.T) {
	mk := func(kind uint32, n int) []byte {
		b := make([]byte, n)
		if n >= 4 {
			binary.BigEndian.PutUint32(b, kind)
		}
		return b
	}
	for _, c := range []struct {
		kind    uint32
		n       int
		corrupt bool
	}{
		{attrInlineData, 3, true}, {attrInlineData, 15, true}, {attrInlineData, 16, false},
		{attrForkData, 87, true}, {attrForkData, 88, false},
		{attrExtents, 71, true}, {attrExtents, 72, false},
		{0x40, 100, true},
	} {
		err := mutateNoPanic(func() error { _, err := parseAttrData(mk(c.kind, c.n)); return err })
		if c.corrupt != errors.Is(err, ErrCorrupt) || (!c.corrupt && err != nil) {
			t.Errorf("parseAttrData(kind %#x, %d bytes) = %v, corrupt want %v", c.kind, c.n, err, c.corrupt)
		}
	}
	// An extents record stops at the first empty descriptor.
	ex := mk(attrExtents, 72)
	binary.BigEndian.PutUint32(ex[8:], 5)
	binary.BigEndian.PutUint32(ex[12:], 2)
	binary.BigEndian.PutUint32(ex[24:], 9) // after a hole
	binary.BigEndian.PutUint32(ex[28:], 1)
	if d, err := parseAttrData(ex); err != nil || len(d.extent) != 1 || d.extent[0].StartBlock != 5 || d.extent[0].BlockCount != 2 {
		t.Errorf("extents record = %+v, %v, want the single descriptor before the hole", d.extent, err)
	}

	// parseAttrKey: lengths and bounds.
	if _, ok := parseAttrKey(encodeAttrKey(1, 0, nil)); !ok {
		t.Error("empty name refused")
	}
	if k, ok := parseAttrKey(encodeAttrKey(7, 3, make([]uint16, 127))); !ok || len(k.name) != 127 || k.fileID != 7 || k.startBlock != 3 {
		t.Errorf("127-unit key = %+v, %v", k, ok)
	}
	if _, ok := parseAttrKey(encodeAttrKey(1, 0, make([]uint16, 128))); ok {
		t.Error("128-unit key accepted")
	}
	short := make([]byte, 2+11)
	binary.BigEndian.PutUint16(short, 11)
	var gotShort bool
	if err := mutateNoPanic(func() error { _, gotShort = parseAttrKey(short); return nil }); err != nil || gotShort {
		t.Errorf("11-byte key: ok=%v err=%v, want refused without panic", gotShort, err)
	}
	skew := encodeAttrKey(1, 0, make([]uint16, 2))
	binary.BigEndian.PutUint16(skew[0:2], 12+2*2+2) // keyLength disagrees with the name
	skew = append(skew, 0, 0)
	if _, ok := parseAttrKey(skew); ok {
		t.Error("key whose length disagrees with its name accepted")
	}

	// patchAttrFlag.
	for _, n := range []int{0, 3} {
		b := make([]byte, n)
		var patched bool
		if err := mutateNoPanic(func() error { patched = patchAttrFlag(b, true); return nil }); err != nil || patched {
			t.Errorf("patchAttrFlag on %d bytes: reported %v, err %v", n, patched, err)
		}
		if !bytes.Equal(b, make([]byte, n)) {
			t.Errorf("patchAttrFlag on %d bytes wrote", n)
		}
	}
	b := make([]byte, 4)
	if !patchAttrFlag(b, true) || binary.BigEndian.Uint16(b[2:]) != kHFSHasAttributesMask {
		t.Errorf("set: %x", b)
	}
	if !patchAttrFlag(b, false) || binary.BigEndian.Uint16(b[2:]) != 0 {
		t.Errorf("clear: %x", b)
	}
	if err := mutateNoPanic(func() error { _, err := (&Volume{}).scanAttrs(5); return err }); err != nil {
		t.Errorf("scanAttrs with no tree = %v, want nil", err)
	}
	if items, _ := (&Volume{}).scanAttrs(5); items != nil {
		t.Errorf("scanAttrs with no tree = %v", items)
	}
}

func TestXattrReadForkAttrBounds(t *testing.T) {
	v, _ := xaOpen(t, xaFixtureImage(t))
	_, _, id, err := v.xattrTarget("/f.txt")
	if err != nil {
		t.Fatal(err)
	}
	items, err := v.scanAttrs(id)
	if err != nil {
		t.Fatal(err)
	}
	units, _ := xattrNameUnits("user.big")
	var head attrItem
	for _, it := range items {
		if it.data.kind == attrForkData && compareUnits(it.key.name, units) == 0 {
			head = it
		}
	}
	if head.data.kind != attrForkData {
		t.Fatal("fixture has no user.big fork record")
	}
	e0 := head.data.fork.Extents[0]
	if e0.BlockCount < 2 || head.data.fork.Extents[1].BlockCount != 0 {
		t.Fatalf("unexpected fixture extents %+v", head.data.fork.Extents)
	}
	total := e0.BlockCount
	bs := uint64(v.vh.BlockSize)
	want := []byte(strings.Repeat("0123456789", 1500))
	with := func(size uint64, ext ...extentDescriptor) attrItem {
		h := head
		h.data.fork.LogicalSize = size
		h.data.fork.Extents = [numInlineExtents]extentDescriptor{}
		copy(h.data.fork.Extents[:], ext)
		return h
	}
	more := func(start uint32, ext ...extentDescriptor) attrItem {
		return attrItem{key: attrKey{fileID: id, startBlock: start, name: units}, data: attrData{kind: attrExtents, extent: ext}}
	}
	size := uint64(len(want))
	full := extentDescriptor{StartBlock: e0.StartBlock, BlockCount: total}

	check := func(name string, h attrItem, rest []attrItem, wantErr string) {
		t.Helper()
		var got []byte
		err := mutateNoPanic(func() (err error) { got, err = v.readForkAttr(h, rest); return })
		if wantErr == "" {
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
			if !bytes.Equal(got, want[:min(len(got), len(want))]) {
				t.Errorf("%s: wrong bytes", name)
			}
			return
		}
		if !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), wantErr) {
			t.Errorf("%s: %v, want ErrCorrupt containing %q", name, err, wantErr)
		}
	}
	check("plain", with(size, full), nil, "")
	if got, err := v.readForkAttr(with(size, full), nil); err != nil || !bytes.Equal(got, want) {
		t.Errorf("plain read: %d bytes, %v", len(got), err)
	}
	check("over the cap", with(maxXattrForkBytes+1, full), nil, "fork attribute of")
	check("at the cap, uncovered", with(maxXattrForkBytes, full), nil, "claims")
	check("one byte past its blocks", with(uint64(total)*bs+1, full), nil, "claims")
	if got, err := v.readForkAttr(with(uint64(total)*bs, full), nil); err != nil || uint64(len(got)) != uint64(total)*bs {
		t.Errorf("exactly its blocks: %d bytes, %v", len(got), err)
	}
	split := with(size, extentDescriptor{StartBlock: e0.StartBlock, BlockCount: 1})
	tail := more(1, extentDescriptor{StartBlock: e0.StartBlock + 1, BlockCount: total - 1})
	if got, err := v.readForkAttr(split, []attrItem{tail}); err != nil || !bytes.Equal(got, want) {
		t.Errorf("0x30 continuation: %d bytes, %v", len(got), err)
	}
	check("0x30 at the wrong block", split, []attrItem{more(2, extentDescriptor{StartBlock: e0.StartBlock + 1, BlockCount: total - 1})}, "starts at block 2, expected 1")
	check("0x30 after full coverage is ignored", with(size, full), []attrItem{more(99, extentDescriptor{StartBlock: 1, BlockCount: 1})}, "")
	check("a hole ends the list", with(size,
		extentDescriptor{StartBlock: e0.StartBlock, BlockCount: 1},
		extentDescriptor{},
		extentDescriptor{StartBlock: e0.StartBlock + 1, BlockCount: total - 1}), nil, "claims")
	if got, err := v.readForkAttr(with(0), nil); err != nil || got == nil || len(got) != 0 {
		t.Errorf("empty fork attribute = %#v, %v, want an empty non-nil slice", got, err)
	}
}

func TestXattrRemoveRefusesExtentsOutsideTheVolume(t *testing.T) {
	for _, c := range []struct {
		name  string
		delta int64 // end of the extent relative to the volume's block count
		ok    bool
		// The last block(s) hold the alternate volume header (TN1150): an extent that
		// reaches the end of the volume covers it, so only one that stops a block short
		// (the fixture's blocks are 4096 bytes: the header takes exactly one) is valid.
	}{{"one past the end", 1, false}, {"exactly the end", 0, false}, {"just before the alternate header", -1, true}} {
		t.Run(c.name, func(t *testing.T) {
			img := xaFixtureImage(t)
			g := xaGeometry(t, img)
			var fork *xaRecord
			recs := g.leafRecords(t)
			for i := range recs {
				if binary.BigEndian.Uint32(recs[i].data[0:4]) == attrForkData {
					fork = &recs[i]
				}
			}
			if fork == nil {
				t.Fatal("no fork record in the fixture")
			}
			total := binary.BigEndian.Uint32(img[1024+44:])
			count := binary.BigEndian.Uint32(fork.data[28:32])
			binary.BigEndian.PutUint32(fork.data[24:28], uint32(int64(total)-int64(count)+c.delta))
			v, f := xaOpen(t, img)
			before := bytes.Clone(f.img)
			name := string(make([]rune, 0))
			for _, r := range []struct{ p, n string }{{"/f.txt", "user.big"}} {
				name = r.n
				err := mutateNoPanic(func() error { return v.RemoveXattr(r.p, name) })
				if c.ok && err != nil {
					t.Errorf("RemoveXattr = %v, want it to succeed", err)
				}
				if !c.ok {
					why := "outside the volume"
					if c.delta == 0 {
						why = "overlaps a system file" // the alternate volume header
					}
					if !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), why) {
						t.Errorf("RemoveXattr = %v, want ErrCorrupt (%s)", err, why)
					}
					if !bytes.Equal(before, f.img) {
						t.Error("a refused removal changed the image")
					}
				}
			}
		})
	}
}

// fillVolume writes files until nothing is free.
func fillVolume(t *testing.T, v *Volume) {
	t.Helper()
	n := 0
	for _, size := range []int{256 << 10, 32 << 10, 4 << 10, 1} {
		for {
			if err := v.WriteFile(fmt.Sprintf("/fill%d", n), make([]byte, size), 0o644); err != nil {
				break
			}
			n++
		}
	}
	if v.vh.FreeBlocks != 0 {
		t.Fatalf("%d blocks still free after filling", v.vh.FreeBlocks)
	}
}

func TestXattrNoSpace(t *testing.T) {
	small, err := Mkfs(4<<20, FormatConfig{Label: "XFULL"})
	if err != nil {
		t.Fatal(err)
	}
	t.Run("tree growth with no free block", func(t *testing.T) {
		v, _ := xaOpen(t, bytes.Clone(small))
		if err := v.WriteFile("/f", []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := v.SetXattr("/f", "user.first", []byte("1")); err != nil {
			t.Fatal(err)
		}
		fillVolume(t, v)
		val := bytes.Repeat([]byte("v"), 3000)
		ok := 0
		var last error
		for i := 0; i < 64; i++ {
			if last = v.SetXattr("/f", fmt.Sprintf("user.k%02d", i), val); last != nil {
				break
			}
			ok++
		}
		if ok < 3 {
			t.Errorf("only %d attributes fit the spare nodes (err %v), want at least 3", ok, last)
		}
		if !errors.Is(last, ErrNoSpace) {
			t.Fatalf("after %d attributes: %v, want ErrNoSpace", ok, last)
		}
		for i := 0; i < ok; i++ {
			if got, err := v.GetXattr("/f", fmt.Sprintf("user.k%02d", i)); err != nil || !bytes.Equal(got, val) {
				t.Errorf("attribute %d after the refusal: %d bytes, %v", i, len(got), err)
			}
		}
		if _, err := v.GetXattr("/f", fmt.Sprintf("user.k%02d", ok)); !errors.Is(err, ErrXattrNotFound) {
			t.Errorf("the refused attribute is there: %v", err)
		}
	})
	t.Run("creating the tree with no free block", func(t *testing.T) {
		v, f := xaOpen(t, bytes.Clone(small))
		if err := v.WriteFile("/f", []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		fillVolume(t, v)
		before := bytes.Clone(f.img)
		if err := v.SetXattr("/f", "user.a", []byte("1")); !errors.Is(err, ErrNoSpace) {
			t.Errorf("SetXattr = %v, want ErrNoSpace", err)
		}
		if v.attrsTree != nil || !bytes.Equal(before, f.img) {
			t.Error("a refused creation left a tree or changed the image")
		}
	})
}

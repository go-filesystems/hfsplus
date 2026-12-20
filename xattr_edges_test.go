package hfsplus

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
)

// Edge values of the decoders and of the tree walk, asserted exactly.

func TestXattrCompareUnitsPrefixes(t *testing.T) {
	a, ab := []uint16{'a'}, []uint16{'a', 'b'}
	for _, c := range []struct {
		x, y []uint16
		want int
	}{
		{a, ab, -1}, {ab, a, 1}, {a, a, 0}, {nil, a, -1}, {a, nil, 1},
		{[]uint16{'a', 'c'}, ab, 1}, {ab, []uint16{'a', 'c'}, -1},
	} {
		var got int
		if err := mutateNoPanic(func() error { got = compareUnits(c.x, c.y); return nil }); err != nil || got != c.want {
			t.Errorf("compareUnits(%v, %v) = %d, %v, want %d", c.x, c.y, got, err, c.want)
		}
	}
}

func TestXattrParseAttrDataEdges(t *testing.T) {
	// Exactly four bytes: long enough to name a type, too short for its body.
	for _, c := range []struct {
		kind uint32
		want string
	}{
		{attrInlineData, "inline attribute header"},
		{attrForkData, "fork attribute record"},
		{attrExtents, "extents attribute record"},
		{0x99, "attribute record type"},
	} {
		b := make([]byte, 4)
		binary.BigEndian.PutUint32(b, c.kind)
		err := mutateNoPanic(func() error { _, err := parseAttrData(b); return err })
		if !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("4-byte record of kind %#x: %v, want ErrCorrupt saying %q", c.kind, err, c.want)
		}
	}
	// Three bytes cannot name a type.
	if err := mutateNoPanic(func() error { _, err := parseAttrData(make([]byte, 3)); return err }); !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), "attribute record of 3 bytes") {
		t.Errorf("3-byte record: %v", err)
	}
	// An extents record whose eight descriptors are all in use reads all eight.
	b := make([]byte, attrExtentRecord)
	binary.BigEndian.PutUint32(b, attrExtents)
	for i := 0; i < numInlineExtents; i++ {
		binary.BigEndian.PutUint32(b[8+8*i:], uint32(100+i))
		binary.BigEndian.PutUint32(b[12+8*i:], 1)
	}
	var d attrData
	if err := mutateNoPanic(func() error { var err error; d, err = parseAttrData(b); return err }); err != nil || len(d.extent) != numInlineExtents || d.extent[7].StartBlock != 107 {
		t.Errorf("full extents record = %+v, %v", d.extent, err)
	}
}

// An index node whose child is itself is followed exactly 64 times, then refused.
func TestXattrIndexCycleIsBoundedAt64Nodes(t *testing.T) {
	img := xaBase(t, true)
	g := xaGeometry(t, img)
	root := g.node(g.root)
	root[8] = 0 // an index node
	for i := 0; i < 2; i++ {
		r := g.rec(root, i)
		kl := int(binary.BigEndian.Uint16(r[0:2]))
		binary.BigEndian.PutUint32(r[2+kl:], g.root)
	}
	v, _ := xaOpen(t, img)
	reads := 0
	xattrHook = func(step string) error {
		if step == "readNode" {
			reads++
		}
		return nil
	}
	t.Cleanup(func() { xattrHook = nil })
	err := mutateNoPanic(func() error { _, err := v.GetXattr("/a", "user.a"); return err })
	xattrHook = nil
	if !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), "deeper than 64 levels") {
		t.Fatalf("GetXattr = %v, want ErrCorrupt (deeper than 64 levels)", err)
	}
	if reads != 64 {
		t.Errorf("%d nodes read, want exactly 64", reads)
	}
}

// createAttrTree clears the nodes of its fork and nothing past them.
func TestXattrCreateTreeStaysInsideItsFork(t *testing.T) {
	base := xaBase(t, false)
	v1, f1 := xaOpen(t, bytes.Clone(base))
	if err := v1.SetXattr("/a", "user.a", []byte("1")); err != nil {
		t.Fatal(err)
	}
	e := v1.vh.AttributesFile.Extents[0]
	bs := int(v1.vh.BlockSize)
	after := (int(e.StartBlock) + int(e.BlockCount)) * bs
	const span = attrsNodeSize
	if after+span > len(base) {
		t.Skipf("no room after the fork in this geometry")
	}
	if !bytes.Equal(f1.img[after:after+span], base[after:after+span]) {
		t.Fatal("the bytes after the new fork changed in the reference run; the probe is void")
	}
	probe := bytes.Clone(base)
	for i := after; i < after+span; i++ {
		probe[i] = 0xAA
	}
	v2, f2 := xaOpen(t, probe)
	if err := v2.SetXattr("/a", "user.a", []byte("1")); err != nil {
		t.Fatal(err)
	}
	for i := after; i < after+span; i++ {
		if f2.img[i] != 0xAA {
			t.Fatalf("byte %d past the attributes fork was overwritten", i-after)
		}
	}
}

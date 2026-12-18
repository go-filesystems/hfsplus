package hfsplus

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// attrRoom compares the blocks the tree's growth needs with the free blocks:
// exactly enough is room, one short is ErrNoSpace.
func TestXattrAttrRoomBoundary(t *testing.T) {
	small, err := Mkfs(4<<20, FormatConfig{Label: "XROOM"})
	if err != nil {
		t.Fatal(err)
	}
	v, _ := xaOpen(t, small)
	if err := v.WriteFile("/f", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := v.SetXattr("/f", "user.first", []byte("1")); err != nil {
		t.Fatal(err)
	}
	fillVolume(t, v)
	val := bytes.Repeat([]byte("v"), 3000)
	var last error
	for i := 0; i < 64 && last == nil; i++ {
		last = v.SetXattr("/f", fmt.Sprintf("user.k%02d", i), val)
	}
	if !errors.Is(last, ErrNoSpace) {
		t.Fatalf("setup: %v, want ErrNoSpace", last)
	}
	tx, err := v.begin()
	if err != nil {
		t.Fatal(err)
	}
	bw, err := tx.attrWriter(true)
	if err != nil {
		t.Fatal(err)
	}
	err = tx.attrRoom(bw)
	if !errors.Is(err, ErrNoSpace) {
		t.Fatalf("attrRoom on a full tree = %v, want ErrNoSpace", err)
	}
	var want, free uint64
	msg := err.Error()
	i := strings.Index(msg, "attribute needs ")
	if i < 0 {
		t.Fatalf("unexpected message %q", msg)
	}
	if _, err := fmt.Sscanf(msg[i:], "attribute needs %d blocks of B-tree growth, %d free", &want, &free); err != nil {
		t.Fatalf("message %q: %v", msg, err)
	}
	if want < 2 || free != uint64(tx.alc.free) {
		t.Fatalf("needs %d, reports %d free, allocator has %d", want, free, tx.alc.free)
	}
	tx.alc.free = uint32(want)
	if err := tx.attrRoom(bw); err != nil {
		t.Errorf("exactly %d free blocks: %v, want room", want, err)
	}
	tx.alc.free = uint32(want - 1)
	if err := tx.attrRoom(bw); !errors.Is(err, ErrNoSpace) {
		t.Errorf("%d free blocks, one short: %v, want ErrNoSpace", want-1, err)
	}
	tx.alc.free = uint32(want + 1)
	if err := tx.attrRoom(bw); err != nil {
		t.Errorf("one spare block: %v, want room", err)
	}
}

// A record whose key cannot be parsed compares equal to anything: the engine
// never orders garbage, and must not order it by the zero key either.
func TestXattrCompareRecordsRefusesToOrderGarbage(t *testing.T) {
	good := encodeAttrKey(5, 0, []uint16{'a'})
	bad := []byte{0, 3, 0}
	if c := (attrOps{}).compareRecords(bad, good); c != 0 {
		t.Errorf("compareRecords(bad, good) = %d, want 0", c)
	}
	if c := (attrOps{}).compareRecords(good, bad); c != 0 {
		t.Errorf("compareRecords(good, bad) = %d, want 0", c)
	}
	if c := (attrOps{}).compareRecords(good, good); c != 0 {
		t.Errorf("compareRecords(good, good) = %d", c)
	}
	if c := (attrOps{}).compareRecords(good, encodeAttrKey(6, 0, []uint16{'a'})); c >= 0 {
		t.Errorf("compareRecords(5, 6) = %d, want < 0", c)
	}
}

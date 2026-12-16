// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

package hfsplus

import (
	"encoding/binary"
	"fmt"
	"testing"
)

// btreeStructure returns "" when the B-tree held by the special file fd is
// internally coherent, otherwise what is wrong. The header record (TN1150,
// "Header Record") must agree with what a walk finds: totalNodes fits the fork,
// freeNodes equals the unset bits of the allocation map, leafRecords equals the
// records of the leaf chain; and every allocated node has a valid record-offset
// table (the first record at the end of the descriptor, offsets non-decreasing,
// the table not overlapping the records). A torn in-place write leaves exactly
// these disagreements while the catalog still walks and reads fine.
func btreeStructure(v *Volume, fd forkData) string {
	if fd.LogicalSize == 0 {
		return ""
	}
	data, err := newSpecialFork(v, fd).readAll()
	if err != nil {
		return "read: " + err.Error()
	}
	if len(data) < nodeDescriptorLen+106 {
		return fmt.Sprintf("fork of %d bytes", len(data))
	}
	h := data[nodeDescriptorLen:]
	leafRecords := binary.BigEndian.Uint32(h[6:])
	first := binary.BigEndian.Uint32(h[10:])
	ns := int(binary.BigEndian.Uint16(h[18:]))
	total := binary.BigEndian.Uint32(h[22:])
	free := binary.BigEndian.Uint32(h[26:])
	if ns < 512 || ns&(ns-1) != 0 || len(data)%ns != 0 {
		return fmt.Sprintf("node size %d over a fork of %d bytes", ns, len(data))
	}
	if uint64(total)*uint64(ns) > uint64(len(data)) || total == 0 { // 64-bit: no wrap on 32-bit targets
		return fmt.Sprintf("totalNodes %d, fork holds %d nodes", total, len(data)/ns)
	}
	node := func(n uint32) []byte { return data[int(n)*ns : (int(n)+1)*ns] }
	// offsets returns the offset table of a node, or a reason it is invalid.
	offsets := func(n uint32) ([]int, string) {
		b := node(n)
		nrec := int(binary.BigEndian.Uint16(b[10:12]))
		if nodeDescriptorLen+(nrec+1)*2 > ns {
			return nil, fmt.Sprintf("node %d claims %d records", n, nrec)
		}
		offs := make([]int, nrec+1)
		for i := range offs {
			offs[i] = int(binary.BigEndian.Uint16(b[ns-2*(i+1):]))
		}
		if offs[0] != nodeDescriptorLen {
			return nil, fmt.Sprintf("node %d: first record at %d", n, offs[0])
		}
		for i := 1; i <= nrec; i++ {
			if offs[i] < offs[i-1] {
				return nil, fmt.Sprintf("node %d: record %d starts at %d before record %d at %d", n, i, offs[i], i-1, offs[i-1])
			}
		}
		if offs[nrec] > ns-2*(nrec+1) {
			return nil, fmt.Sprintf("node %d: free space starts at %d inside the offset table", n, offs[nrec])
		}
		return offs, ""
	}
	// Record 2 of the header node is the allocation map: bit i, most significant
	// first, says node i is in use. The map of a larger tree continues in map
	// nodes; the checks that need it are made only when node 0's part covers it.
	offs, why := offsets(0)
	if why != "" {
		return why
	}
	if len(offs) < 4 {
		return fmt.Sprintf("header node has %d records", len(offs)-1)
	}
	m := node(0)[offs[2]:offs[3]]
	if int(total) <= len(m)*8 {
		used := uint32(0)
		for n := uint32(0); n < total; n++ {
			if m[n/8]>>(7-n%8)&1 == 1 {
				used++
				if _, why := offsets(n); why != "" {
					return why
				}
			}
		}
		if free != total-used {
			return fmt.Sprintf("freeNodes %d, the map has %d of %d nodes free", free, total-used, total)
		}
	}
	got := uint32(0)
	for n, steps := first, uint32(0); n != 0; steps++ {
		if steps > total || n >= total {
			return fmt.Sprintf("leaf chain leaves the tree at node %d", n)
		}
		b := node(n)
		if int8(b[8]) != kindLeafNode {
			return fmt.Sprintf("leaf chain reaches node %d of kind %d", n, int8(b[8]))
		}
		if _, why := offsets(n); why != "" {
			return why
		}
		got += uint32(binary.BigEndian.Uint16(b[10:12]))
		n = binary.BigEndian.Uint32(b[0:4])
	}
	if got != leafRecords {
		return fmt.Sprintf("leafRecords %d, the leaf chain holds %d", leafRecords, got)
	}
	return ""
}

// treeBytes is the metadata of v a torn write can leave inconsistent with the
// content: the catalog, extents-overflow and attributes B-trees byte for byte, and
// the volume header counts.
func treeBytes(v *Volume) ([]byte, error) {
	var out []byte
	for _, fd := range []forkData{v.vh.CatalogFile, v.vh.ExtentsFile, v.vh.AttributesFile} {
		if fd.LogicalSize == 0 {
			out = append(out, 0)
			continue
		}
		b, err := newSpecialFork(v, fd).readAll()
		if err != nil {
			return nil, err
		}
		out = binary.BigEndian.AppendUint64(append(out, 1), uint64(len(b)))
		out = append(out, b...)
	}
	raw := make([]byte, volumeHeaderOffset+512)
	if _, err := v.rs.ReadAt(raw[volumeHeaderOffset:], volumeHeaderOffset); err != nil {
		return nil, err
	}
	f, d, next, _ := headerCounts(raw)
	return append(out, byte(f>>24), byte(f>>16), byte(f>>8), byte(f), byte(d>>24), byte(d>>16), byte(d>>8), byte(d),
		byte(next>>24), byte(next>>16), byte(next>>8), byte(next)), nil
}

// replayedTrees is treeBytes of img once its journal is replayed.
func replayedTrees(t *testing.T, img []byte) []byte {
	t.Helper()
	v, err := Open(bytesReaderAt(img), int64(len(img)), WithJournalReplay())
	if err != nil {
		t.Fatal(err)
	}
	b, err := treeBytes(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestBTreeStructureCatchesTornTrees proves the structure check on its own: the
// pristine journaled image passes, and each corruption of the catalog the check
// is for makes it fail (a header count that disagrees with the tree, a free-node
// count, a node whose offset table is torn).
func TestBTreeStructureCatchesTornTrees(t *testing.T) {
	img, _ := journalImage(t, 0x40000, 100, 0x4400)
	open := func(img []byte) *Volume {
		v, err := Open(bytesReaderAt(img), int64(len(img)))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	v := open(img)
	if why := btreeStructure(v, v.vh.CatalogFile); why != "" {
		t.Fatalf("the pristine catalog fails the structure check: %s", why)
	}
	if v.vh.CatalogFile.Extents[0].BlockCount == 0 {
		t.Fatal("no catalog extent")
	}
	base := int64(v.vh.CatalogFile.Extents[0].StartBlock) * int64(v.vh.BlockSize)
	h := base + nodeDescriptorLen
	ns := int64(binary.BigEndian.Uint16(img[h+18:]))
	rootAt := base + int64(binary.BigEndian.Uint32(img[h+2:]))*ns
	cases := []struct {
		name string
		hit  func(b []byte)
	}{
		{"leafRecords + 2", func(b []byte) { b[h+9] += 2 }},
		{"leafRecords - 1", func(b []byte) { b[h+9]-- }},
		{"freeNodes + 1", func(b []byte) { b[h+29]++ }},
		{"totalNodes beyond the fork", func(b []byte) { b[h+23] = 0xFF }},
		{"first record offset", func(b []byte) { b[rootAt+ns-1]++ }},
		{"offset table decreasing", func(b []byte) { b[rootAt+ns-4] = 0; b[rootAt+ns-3] = 0 }},
		{"free space inside the offset table", func(b []byte) { b[rootAt+ns-6] = 0xFF }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := append([]byte(nil), img...)
			c.hit(b)
			v := open(b)
			if why := btreeStructure(v, v.vh.CatalogFile); why == "" {
				t.Fatal("a corrupted catalog passes the structure check")
			}
		})
	}
}

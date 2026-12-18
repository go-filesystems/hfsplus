package hfsplus

import (
	"bytes"
	"errors"
	"fmt"
	"testing"
)

// xattrFaultCases are the xattr mutations whose store calls are failed in turn
// (the pattern of TestMutationStoreFaults): each either returns an error or has
// its effect, and never panics. This holds the error returns of SetXattr and
// RemoveXattr (mutsweep: they survived because no test failed a store call there).
func xattrFaultCases() []mutation {
	want := func(path, name, val string) func(v *Volume) error {
		return func(v *Volume) error {
			got, err := v.GetXattr(path, name)
			if err != nil {
				return err
			}
			if string(got) != val {
				return fmt.Errorf("%s %s = %q, want %q", path, name, got, val)
			}
			return nil
		}
	}
	gone := func(path, name string) func(v *Volume) error {
		return func(v *Volume) error {
			if _, err := v.GetXattr(path, name); !errors.Is(err, ErrXattrNotFound) {
				return fmt.Errorf("%s %s after remove: %v", path, name, err)
			}
			return nil
		}
	}
	file := func(v *Volume) error { return v.WriteFile("/f", []byte("x"), 0o644) }
	withAttr := func(v *Volume) error {
		if err := file(v); err != nil {
			return err
		}
		return v.SetXattr("/f", "user.a", []byte("one"))
	}
	return []mutation{
		{
			name:   "SetCreatesTheTree",
			setup:  file,
			op:     func(v *Volume) error { return v.SetXattr("/f", "user.a", []byte("one")) },
			effect: want("/f", "user.a", "one"),
		},
		{
			name:   "SetReplaces",
			setup:  withAttr,
			op:     func(v *Volume) error { return v.SetXattr("/f", "user.a", []byte("two")) },
			effect: want("/f", "user.a", "two"),
		},
		{
			name:   "SetAddsBeside",
			setup:  withAttr,
			op:     func(v *Volume) error { return v.SetXattr("/f", "user.b", []byte("bee")) },
			effect: want("/f", "user.b", "bee"),
		},
		{
			name:   "RemoveLast",
			setup:  withAttr,
			op:     func(v *Volume) error { return v.RemoveXattr("/f", "user.a") },
			effect: gone("/f", "user.a"),
		},
		{
			name: "RemoveOneOfTwo",
			setup: func(v *Volume) error {
				if err := withAttr(v); err != nil {
					return err
				}
				return v.SetXattr("/f", "user.b", []byte("bee"))
			},
			op: func(v *Volume) error { return v.RemoveXattr("/f", "user.a") },
			effect: func(v *Volume) error {
				if err := gone("/f", "user.a")(v); err != nil {
					return err
				}
				return want("/f", "user.b", "bee")(v)
			},
		},
	}
}

func TestXattrStoreFaults(t *testing.T) {
	for _, m := range xattrFaultCases() {
		t.Run(m.name, func(t *testing.T) {
			base, err := Mkfs(8<<20, FormatConfig{Label: "XFAULT"})
			if err != nil {
				t.Fatal(err)
			}
			run := func(kind string, n int64) (calls map[string]int64, opErr, effErr error) {
				f := &faultRW{img: bytes.Clone(base)}
				v, err := OpenWritableAt(f, int64(len(f.img)))
				if err != nil {
					t.Fatalf("OpenWritableAt: %v", err)
				}
				if err := m.setup(v); err != nil {
					t.Fatalf("setup: %v", err)
				}
				switch kind {
				case "read":
					f.failRead = f.reads.Load() + n
				case "write":
					f.failWrite = f.writes.Load() + n
				case "sync":
					f.failSync = f.syncs.Load() + n
				}
				r0, w0, s0 := f.reads.Load(), f.writes.Load(), f.syncs.Load()
				opErr = mutateNoPanic(func() error { return m.op(v) })
				calls = map[string]int64{
					"read":  f.reads.Load() - r0,
					"write": f.writes.Load() - w0,
					"sync":  f.syncs.Load() - s0,
				}
				f.failRead, f.failWrite, f.failSync = 0, 0, 0
				if opErr == nil {
					effErr = mutateNoPanic(func() error { return m.effect(v) })
				}
				return calls, opErr, effErr
			}
			counts, opErr, effErr := run("", 0)
			if opErr != nil || effErr != nil {
				t.Fatalf("unfaulted: %v, %v", opErr, effErr)
			}
			for kind, total := range counts {
				if total == 0 {
					t.Fatalf("the op made no %s calls: the sweep would be vacuous", kind)
				}
				for n := int64(1); n <= total; n++ {
					_, opErr, effErr := run(kind, n)
					if opErr != nil {
						if len(opErr.Error()) >= 6 && opErr.Error()[:6] == "panic:" {
							t.Errorf("%s %d of %d fails: %v", kind, n, total, opErr)
						}
						continue
					}
					if effErr != nil {
						t.Errorf("%s %d of %d fails: the op returned nil but its effect is missing: %v", kind, n, total, effErr)
					}
				}
			}
		})
	}
}

// isRecoveredPanic reports whether err is a recovered panic.
func isRecoveredPanic(err error) bool {
	return err != nil && len(err.Error()) >= 6 && err.Error()[:6] == "panic:"
}

func TestXattrGuardsAssertTheirValues(t *testing.T) {
	// A read-only volume: refused with ErrReadOnly by every writer, before any
	// work.
	v := xattrVolume(t)
	if err := v.WriteFile("/f", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := v.SetXattr("/f", "user.a", []byte("1")); err != nil {
		t.Fatal(err)
	}
	v.wr = false
	if err := mutateNoPanic(func() error { return v.SetXattr("/f", "user.b", nil) }); !errors.Is(err, ErrReadOnly) {
		t.Errorf("SetXattr on a read-only volume = %v, want ErrReadOnly", err)
	}
	if err := mutateNoPanic(func() error { return v.RemoveXattr("/f", "user.a") }); !errors.Is(err, ErrReadOnly) {
		t.Errorf("RemoveXattr on a read-only volume = %v, want ErrReadOnly", err)
	}

	// No attributes tree: listing is empty and removal is ErrXattrNotFound.
	e := xattrVolume(t)
	if err := e.WriteFile("/f", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	var names []string
	err := mutateNoPanic(func() (err error) { names, err = e.ListXattr("/f"); return })
	if err != nil || len(names) != 0 {
		t.Errorf("ListXattr without a tree = %v, %v", names, err)
	}
	if err := mutateNoPanic(func() error { return e.RemoveXattr("/f", "user.a") }); !errors.Is(err, ErrXattrNotFound) {
		t.Errorf("RemoveXattr without a tree = %v, want ErrXattrNotFound", err)
	}
	if e.attrsTree != nil {
		t.Error("RemoveXattr created a tree")
	}
	// A tree with other attributes: removing an absent name is not found.
	w := xattrVolume(t)
	if err := w.WriteFile("/f", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := w.SetXattr("/f", "user.a", []byte("1")); err != nil {
		t.Fatal(err)
	}
	if err := w.RemoveXattr("/f", "user.zzz"); !errors.Is(err, ErrXattrNotFound) {
		t.Errorf("RemoveXattr of an absent name = %v, want ErrXattrNotFound", err)
	}

	// A nil tree is not walked.
	if _, err := (&Volume{}).scanAttrs(5); err != nil {
		t.Errorf("scanAttrs with no tree = %v", err)
	}
	if err := mutateNoPanic(func() error { _, err := (&Volume{}).scanAttrs(5); return err }); isRecoveredPanic(err) {
		t.Errorf("scanAttrs with no tree panicked: %v", err)
	}

	// An inline record claiming one byte more than it holds is corrupt; claiming
	// exactly what it holds is fine.
	rec := encodeInlineAttr([]byte("abcd")) // 16 + 4, no pad
	if d, err := parseAttrData(rec); err != nil || string(d.value) != "abcd" {
		t.Errorf("exact inline record: %q, %v", d.value, err)
	}
	rec[15] = 5
	if err := mutateNoPanic(func() error { _, err := parseAttrData(rec); return err }); !errors.Is(err, ErrCorrupt) {
		t.Errorf("inline record one byte short = %v, want ErrCorrupt", err)
	}
}

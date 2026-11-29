package hfsplus

import (
	"errors"
	"testing"
)

// plainWriter is a writable backing store with no Sync.
type plainWriter struct{ b []byte }

func (n *plainWriter) WriteAt(p []byte, off int64) (int, error) { return copy(n.b[off:], p), nil }

// flushableWriter is the same with a Sync, which must stay a success.
type flushableWriter struct{ plainWriter }

func (s *flushableWriter) Sync() error { return nil }

// Over a writable store with no Sync, Volume.Sync must not answer nil: nothing
// was made durable. With a Sync, with no store, or read-only, it stays nil.
func TestSyncUnsupportedOverAWriterWithoutSync(t *testing.T) {
	mk := func(t *testing.T) []byte {
		img, err := Mkfs(8<<20, FormatConfig{Label: "SU"})
		if err != nil {
			t.Fatal(err)
		}
		return img
	}
	t.Run("no Sync", func(t *testing.T) {
		img := mk(t)
		v, err := OpenWritable(img, &plainWriter{b: append([]byte(nil), img...)})
		if err != nil {
			t.Fatal(err)
		}
		err = v.Sync()
		if !errors.Is(err, ErrSyncUnsupported) || !errors.Is(err, errors.ErrUnsupported) {
			t.Fatalf("Sync = %v, want ErrSyncUnsupported", err)
		}
		// The supported no-Sync path keeps working: Close is not an error.
		if err := v.Close(); err != nil {
			t.Fatalf("Close = %v", err)
		}
	})
	t.Run("with Sync", func(t *testing.T) {
		img := mk(t)
		v, err := OpenWritable(img, &flushableWriter{plainWriter{b: append([]byte(nil), img...)}})
		if err != nil {
			t.Fatal(err)
		}
		if err := v.Sync(); err != nil {
			t.Fatalf("Sync = %v", err)
		}
		v.Close()
	})
	t.Run("no store", func(t *testing.T) {
		v, err := OpenWritable(mk(t), nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := v.Sync(); err != nil {
			t.Fatalf("Sync = %v", err)
		}
		v.Close()
	})
}

// failingSyncWriter is a store whose Sync starts failing on demand.
type failingSyncWriter struct {
	plainWriter
	fail bool
}

func (s *failingSyncWriter) Sync() error {
	if s.fail {
		return errors.New("injected fsync failure")
	}
	return nil
}

// A failing Sync is never turned into success by the wrapper around it: Sync
// answers the latched failure, and SetDurability keeps the level when settling
// fails.
func TestSyncPropagatesAFailingStore(t *testing.T) {
	img, err := Mkfs(8<<20, FormatConfig{Label: "SF"})
	if err != nil {
		t.Fatal(err)
	}
	open := func(t *testing.T) (*Volume, *failingSyncWriter) {
		w := &failingSyncWriter{plainWriter: plainWriter{b: append([]byte(nil), img...)}}
		v, err := OpenWritable(img, w)
		if err != nil {
			t.Fatal(err)
		}
		return v, w
	}
	t.Run("Sync after a failed write", func(t *testing.T) {
		v, w := open(t)
		w.fail = true
		if err := v.WriteFile("/a", []byte("x"), 0o644); err == nil {
			t.Fatal("WriteFile over a failing Sync succeeded")
		}
		if err := v.Sync(); err == nil || errors.Is(err, ErrSyncUnsupported) {
			t.Fatalf("Sync = %v, want the latched failure", err)
		}
	})
	t.Run("SetDurability settling fails", func(t *testing.T) {
		v, w := open(t)
		if err := v.SetDurability(DurabilityLazy); err != nil {
			t.Fatal(err)
		}
		if err := v.WriteFile("/a", []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		w.fail = true
		if err := v.SetDurability(DurabilityStrict); err == nil {
			t.Fatal("SetDurability settled over a failing Sync")
		}
		if v.Durability() != DurabilityLazy {
			t.Fatalf("level = %v, want unchanged", v.Durability())
		}
	})
}

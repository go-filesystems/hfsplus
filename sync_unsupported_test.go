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

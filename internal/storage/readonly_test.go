package storage_test

import (
	"context"
	"testing"

	"github.com/soltiHQ/control-plane/internal/storage"
)

// TestMarkReadOnly checks that a context is read-only once marked, and so are
// the contexts derived from it, and no other.
func TestMarkReadOnly(t *testing.T) {
	type otherKey struct{}
	marked := storage.MarkReadOnly(context.Background())
	derived, cancel := context.WithCancel(context.WithValue(marked, otherKey{}, "value"))
	defer cancel()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want bool
	}{
		{"an unmarked context", context.Background(), false},
		{"a marked context", marked, true},
		{"a context derived from a marked one", derived, true},
		{"a context with another value", context.WithValue(context.Background(), otherKey{}, true), false},
	} {
		if got := storage.IsReadOnly(tc.ctx); got != tc.want {
			t.Errorf("IsReadOnly of %s = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestReadPrimary checks that ReadPrimary unmarks a read-only context, and the
// contexts derived from it, and leaves an unmarked one unmarked.
func TestReadPrimary(t *testing.T) {
	marked := storage.MarkReadOnly(context.Background())
	derived, cancel := context.WithCancel(storage.ReadPrimary(marked))
	defer cancel()
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{"a marked context", storage.ReadPrimary(marked)},
		{"a context derived from an unmarked one", derived},
		{"an unmarked context", storage.ReadPrimary(context.Background())},
	} {
		if storage.IsReadOnly(tc.ctx) {
			t.Errorf("IsReadOnly of %s after ReadPrimary = true, want false", tc.name)
		}
	}
	if !storage.IsReadOnly(storage.MarkReadOnly(storage.ReadPrimary(marked))) {
		t.Error("IsReadOnly of a context marked again after ReadPrimary = false, want true")
	}
}

package model

import (
	"regexp"
	"strings"
	"testing"
	"time"
)

// A new store meta has a random ID of 32 lowercase hex characters and both
// counters at zero. NextRevision and TakeLogIDs issue what follows the last
// value issued; a take of no ID issues none.
func TestStoreMetaCounters(t *testing.T) {
	at := time.Unix(1000, 7)
	m := NewStoreMeta(at)
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(m.ID()) || !m.CreatedAt().Equal(at) || m.Revision() != 0 || m.NextLogID() != 0 {
		t.Fatalf("new store meta: ID %q, created %v, revision %d, log ID %d", m.ID(), m.CreatedAt(), m.Revision(), m.NextLogID())
	}
	if NewStoreMeta(at).ID() == m.ID() {
		t.Fatal("two new store metas share an ID")
	}
	if first, second := m.NextRevision(), m.NextRevision(); first != 1 || second != 2 || m.Revision() != 2 {
		t.Fatalf("NextRevision gave %d, then %d, and left %d; want 1, 2 and 2", first, second, m.Revision())
	}
	for _, step := range []struct {
		n           int
		first, last uint64
	}{{3, 1, 3}, {0, 4, 3}, {-1, 4, 3}, {2, 4, 5}} {
		if first := m.TakeLogIDs(step.n); first != step.first || m.NextLogID() != step.last {
			t.Fatalf("TakeLogIDs(%d) = %d with %d last issued, want %d with %d", step.n, first, m.NextLogID(), step.first, step.last)
		}
	}
	c := m.Clone()
	c.NextRevision()
	c.TakeLogIDs(1)
	if m.Revision() != 2 || m.NextLogID() != 5 {
		t.Fatal("the clone shares its counters with the store meta")
	}
	if got := ManagedByValue(m.ID()); got != "podium."+m.ID() {
		t.Fatalf("ManagedByValue = %q", got)
	}
}

// RestoreStoreMeta keeps what a store persisted, and refuses an ID that is not
// 32 lowercase hex characters.
func TestRestoreStoreMeta(t *testing.T) {
	id, at := strings.Repeat("0f", 16), time.Unix(1000, 7)
	m, err := RestoreStoreMeta(id, at, 7, 9)
	if err != nil || m.ID() != id || !m.CreatedAt().Equal(at) || m.Revision() != 7 || m.NextLogID() != 9 {
		t.Fatalf("RestoreStoreMeta = %+v, %v", m, err)
	}
	for _, bad := range []string{"", strings.Repeat("a", 31), strings.Repeat("a", 33), strings.Repeat("A", 32), strings.Repeat("g", 32)} {
		if m, err := RestoreStoreMeta(bad, at, 0, 0); err == nil {
			t.Errorf("RestoreStoreMeta(%q) = %+v, want an error", bad, m)
		}
	}
}

// AdvanceRevision moves the revision up to one the store issued before it was
// restored from a backup, never down, and never past MaxRevision, so that the
// next revision follows it; it reports whether it moved.
func TestStoreMetaAdvanceRevision(t *testing.T) {
	m, err := RestoreStoreMeta(strings.Repeat("0f", 16), time.Unix(1000, 7), 7, 9)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		to    uint64
		moved bool
		want  uint64
	}{{7, false, 7}, {3, false, 7}, {40, true, 40}, {MaxRevision + 1, false, 40}, {MaxRevision, true, MaxRevision}} {
		if moved := m.AdvanceRevision(step.to); moved != step.moved || m.Revision() != step.want {
			t.Fatalf("AdvanceRevision(%d) = %v at revision %d, want %v at %d", step.to, moved, m.Revision(), step.moved, step.want)
		}
	}
	if next := m.NextRevision(); next != MaxRevision+1 {
		t.Fatalf("NextRevision after the advance = %d, want %d", next, uint64(MaxRevision+1))
	}
}

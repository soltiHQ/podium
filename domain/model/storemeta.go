package model

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"
	"time"

	"github.com/soltiHQ/control-plane/domain"
)

// ManagedByLabel is the label of the tasks podium deploys. Its value,
// ManagedByValue of a store's ID, names the store that deployed the task; an
// agent never touches a task without the label.
const ManagedByLabel = "solti.io/managed-by"

// ManagedByValue returns the value of ManagedByLabel on the tasks of the store
// storeID.
func ManagedByValue(storeID string) string { return "podium." + storeID }

// storeMetaID is the form of a store's ID: 32 lowercase hex characters.
var storeMetaID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// ValidStoreID reports whether id has the form of a store's ID: 32 lowercase
// hex characters.
func ValidStoreID(id string) bool { return storeMetaID.MatchString(id) }

// StoreMeta is the identity of a store and its store-wide counters, one record
// per store. The ID, 128 random bits as 32 lowercase hex characters, is created
// once and never changes. Revision is the last agent revision the store issued
// and NextLogID the last log record ID; neither goes down.
type StoreMeta struct {
	id        string
	createdAt time.Time
	revision  uint64
	nextLogID uint64
}

var _ domain.Entity[*StoreMeta] = (*StoreMeta)(nil)

// NewStoreMeta returns the identity of a new store, created at now: a random ID
// and both counters at zero.
func NewStoreMeta(now time.Time) *StoreMeta {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return &StoreMeta{id: hex.EncodeToString(b[:]), createdAt: now}
}

// RestoreStoreMeta returns the store meta a store persisted. The ID must be 32
// lowercase hex characters.
func RestoreStoreMeta(id string, createdAt time.Time, revision, nextLogID uint64) (*StoreMeta, error) {
	if !ValidStoreID(id) {
		return nil, fmt.Errorf("%w: store meta: the ID is not 32 lowercase hex characters", domain.ErrInvalidArgument)
	}
	return &StoreMeta{id: id, createdAt: createdAt, revision: revision, nextLogID: nextLogID}, nil
}

// ID returns the store's ID.
func (m *StoreMeta) ID() string { return m.id }

// CreatedAt returns when the store was created.
func (m *StoreMeta) CreatedAt() time.Time { return m.createdAt }

// UpdatedAt returns when the store was created: the record keeps no time of
// change.
func (m *StoreMeta) UpdatedAt() time.Time { return m.createdAt }

// Revision returns the last agent revision the store issued, 0 before the
// first.
func (m *StoreMeta) Revision() uint64 { return m.revision }

// NextLogID returns the last log record ID the store issued, 0 before the
// first.
func (m *StoreMeta) NextLogID() uint64 { return m.nextLogID }

// NextRevision issues the next agent revision and returns it.
func (m *StoreMeta) NextRevision() uint64 {
	m.revision++
	return m.revision
}

// MaxRevision is the highest revision AdvanceRevision moves a store meta to:
// 2^53, above any revision a store issues (one a microsecond for 285 years),
// and the highest integer the REST API's JSON numbers carry exactly. An agent
// that says it applied more moves nothing, so that no agent brings the counter
// near its wrap.
const MaxRevision = 1 << 53

// AdvanceRevision makes the revisions the store meta issues from now on come
// after revision, one the store issued before it was restored from a backup:
// the revision becomes revision when it is below it and revision is at most
// MaxRevision. It reports whether the revision moved.
func (m *StoreMeta) AdvanceRevision(revision uint64) bool {
	if revision <= m.revision || revision > MaxRevision {
		return false
	}
	m.revision = revision
	return true
}

// TakeLogIDs issues the next n log record IDs and returns the first of them.
// With n of zero or less it issues none and returns the ID the next take
// starts at.
func (m *StoreMeta) TakeLogIDs(n int) uint64 {
	first := m.nextLogID + 1
	if n > 0 {
		m.nextLogID += uint64(n)
	}
	return first
}

// Clone returns a copy.
func (m *StoreMeta) Clone() *StoreMeta {
	if m == nil {
		return nil
	}
	c := *m
	return &c
}

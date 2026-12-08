package model

import (
	"maps"
	"slices"
	"time"

	"github.com/soltiHQ/control-plane/domain"
	"github.com/soltiHQ/control-plane/domain/enum"
)

var _ domain.Entity[*Agent] = (*Agent)(nil)

// Agent is a core domain entity that represents an Agent connected to the control-plane.
type Agent struct {
	createdAt  time.Time
	updatedAt  time.Time
	lastSeenAt time.Time
	staleAt    time.Time

	uptimeSeconds int64

	id   string
	name string

	os       string
	arch     string
	platform string

	status enum.AgentStatus

	metadata     map[string]string
	labels       map[string]string
	capabilities []RunnerCapability

	revision        uint64
	appliedRevision uint64
	appliedStoreID  string
	appliedAt       time.Time
	purgeOrphans    bool
}

// NewAgent creates a new agent domain entity.
func NewAgent(id, name string) (*Agent, error) {
	if id == "" {
		return nil, domain.ErrEmptyID
	}
	now := time.Now()
	return &Agent{
		createdAt:  now,
		updatedAt:  now,
		lastSeenAt: now,

		id:   id,
		name: name,

		metadata: make(map[string]string),
		labels:   make(map[string]string),

		status: enum.AgentStatusActive,
	}, nil
}

// AgentParams is set of fields for constructing an Agent from an agent-supplied payload.
type AgentParams struct {
	ID   string
	Name string

	UptimeSeconds int64

	OS       string
	Arch     string
	Platform string

	Metadata     map[string]string
	Capabilities []RunnerCapability
}

// NewAgentFrom constructs an Agent from AgentParams. The ID, name, metadata and
// capabilities must pass the agent validation rules (see ValidateAgentID). OS,
// Arch and Platform are not refused when they are long: they are cut to 256
// bytes, on a rune boundary.
func NewAgentFrom(p AgentParams) (*Agent, error) {
	if err := ValidateAgentID(p.ID); err != nil {
		return nil, err
	}
	if err := validateAgentParams(p); err != nil {
		return nil, err
	}

	var (
		now  = time.Now()
		caps = cloneCapabilities(p.Capabilities)
		md   = make(map[string]string, len(p.Metadata))
	)
	for k, v := range p.Metadata {
		md[k] = v
	}

	return &Agent{
		createdAt: now,
		updatedAt: now,

		metadata:     md,
		labels:       make(map[string]string),
		capabilities: caps,

		id:       p.ID,
		name:     p.Name,
		os:       cutUTF8(p.OS, agentPlatformMaxBytes),
		arch:     cutUTF8(p.Arch, agentPlatformMaxBytes),
		platform: cutUTF8(p.Platform, agentPlatformMaxBytes),

		uptimeSeconds: p.UptimeSeconds,

		status:     enum.AgentStatusActive,
		lastSeenAt: now,
	}, nil
}

// ID returns the agent's unique identifier.
func (a *Agent) ID() string { return a.id }

// Name returns the agent's name.
func (a *Agent) Name() string { return a.name }

// UptimeSeconds returns the agent-reported uptime in seconds.
func (a *Agent) UptimeSeconds() int64 { return a.uptimeSeconds }

// OS returns the agent's operating system.
func (a *Agent) OS() string { return a.os }

// Arch returns the agent's architecture.
func (a *Agent) Arch() string { return a.arch }

// Platform returns the agent's platform.
func (a *Agent) Platform() string { return a.platform }

// GroupVersionKind identifies an executable workload contract. SchemaFingerprint
// is the fingerprint of the schema the agent runs this workload against; it is
// empty when the agent declares none.
type GroupVersionKind struct{ Group, Version, Kind, SchemaFingerprint string }

// RunnerCapability advertises workload support and runner-routing labels.
type RunnerCapability struct {
	Name      string
	Labels    map[string]string
	Workloads []GroupVersionKind
}

// Capabilities returns a defensive copy of the structured runner inventory.
func (a *Agent) Capabilities() []RunnerCapability { return cloneCapabilities(a.capabilities) }

func cloneCapabilities(c []RunnerCapability) []RunnerCapability {
	out := make([]RunnerCapability, len(c))
	for i, v := range c {
		out[i].Name = v.Name
		out[i].Labels = make(map[string]string, len(v.Labels))
		for k, val := range v.Labels {
			out[i].Labels[k] = val
		}
		out[i].Workloads = append([]GroupVersionKind(nil), v.Workloads...)
	}
	return out
}

// Status returns the agent's lifecycle status.
func (a *Agent) Status() enum.AgentStatus { return a.status }

// LastSeenAt returns the timestamp of the agent's last successful sync.
func (a *Agent) LastSeenAt() time.Time { return a.lastSeenAt }

// MarkStatus transitions the agent's lifecycle status.
func (a *Agent) MarkStatus(s enum.AgentStatus) {
	if a.status == s {
		return
	}
	a.status = s
	a.updatedAt = time.Now()
}

// ReconnectedSince reports whether this row of the agent shows a reconnect
// since an earlier row that had status and uptimeSeconds: the agent is active
// after that row was not, or its uptime went down because it restarted. Only a
// sync makes an agent active, so the first clause means it synced again.
func (a *Agent) ReconnectedSince(status enum.AgentStatus, uptimeSeconds int64) bool {
	return (status != enum.AgentStatusActive && a.status == enum.AgentStatusActive) || a.uptimeSeconds < uptimeSeconds
}

// ChangedVisiblySince reports whether this row of the agent differs from an
// earlier row in a field operators watch and a sync can change: status, name,
// labels or capabilities. The sync time and the uptime move with every sync, so
// they are no change. With no earlier row, the agent is new, which is a change.
func (a *Agent) ChangedVisiblySince(earlier *Agent) bool {
	return earlier == nil ||
		a.status != earlier.status ||
		a.name != earlier.name ||
		!maps.Equal(a.labels, earlier.labels) ||
		!slices.EqualFunc(a.capabilities, earlier.capabilities, RunnerCapability.equal)
}

// equal reports whether two runners advertise the same name, labels and
// workloads, in the same order.
func (c RunnerCapability) equal(o RunnerCapability) bool {
	return c.Name == o.Name && maps.Equal(c.Labels, o.Labels) && slices.Equal(c.Workloads, o.Workloads)
}

// SetStatus restores the agent's status WITHOUT bumping UpdatedAt.
func (a *Agent) SetStatus(s enum.AgentStatus) {
	a.status = s
}

// StaleAt returns the time by which the next heartbeat is expected.
func (a *Agent) StaleAt() time.Time { return a.staleAt }

// SetStaleAt sets the staleness deadline for the agent.
func (a *Agent) SetStaleAt(t time.Time) { a.staleAt = t }

// Revision returns the revision of the agent's desired state: a revision of
// the store's sequence (StoreMeta), which a change of that state takes.
func (a *Agent) Revision() uint64 { return a.revision }

// SetRevision sets the revision of the agent's desired state.
func (a *Agent) SetRevision(r uint64) { a.revision = r }

// AppliedRevision returns the revision the agent last reported applied.
func (a *Agent) AppliedRevision() uint64 { return a.appliedRevision }

// SetAppliedRevision sets the revision the agent reported applied.
func (a *Agent) SetAppliedRevision(r uint64) { a.appliedRevision = r }

// AppliedStoreID returns the ID of the store whose revision the agent last
// reported applied.
func (a *Agent) AppliedStoreID() string { return a.appliedStoreID }

// SetAppliedStoreID sets the ID of the store whose revision the agent reported
// applied.
func (a *Agent) SetAppliedStoreID(id string) { a.appliedStoreID = id }

// AppliedAt returns when the agent last reported an applied revision.
func (a *Agent) AppliedAt() time.Time { return a.appliedAt }

// SetAppliedAt sets when the agent reported an applied revision.
func (a *Agent) SetAppliedAt(t time.Time) { a.appliedAt = t }

// PurgeOrphans reports whether the agent's desired state asks it to delete the
// tasks that the label of another store marks.
func (a *Agent) PurgeOrphans() bool { return a.purgeOrphans }

// SetPurgeOrphans sets whether the agent's desired state asks for that purge.
func (a *Agent) SetPurgeOrphans(v bool) { a.purgeOrphans = v }

// CreatedAt returns the creation timestamp.
func (a *Agent) CreatedAt() time.Time { return a.createdAt }

// UpdatedAt returns the last modification timestamp.
func (a *Agent) UpdatedAt() time.Time { return a.updatedAt }

// SetCreatedAt restores the creation timestamp (persistence hook).
func (a *Agent) SetCreatedAt(t time.Time) { a.createdAt = t }

// SetUpdatedAt restores the modification timestamp (persistence hook).
func (a *Agent) SetUpdatedAt(t time.Time) { a.updatedAt = t }

// SetLastSeenAt restores the last-seen timestamp (persistence hook).
func (a *Agent) SetLastSeenAt(t time.Time) { a.lastSeenAt = t }

// SetOS restores the operating system (persistence hook).
func (a *Agent) SetOS(s string) { a.os = s }

// SetArch restores the architecture (persistence hook).
func (a *Agent) SetArch(s string) { a.arch = s }

// SetPlatform restores the platform (persistence hook).
func (a *Agent) SetPlatform(s string) { a.platform = s }

// SetUptimeSeconds restores the reported uptime (persistence hook).
func (a *Agent) SetUptimeSeconds(v int64) { a.uptimeSeconds = v }

// SetMetadata replaces the full metadata map with a defensive copy.
func (a *Agent) SetMetadata(m map[string]string) {
	cp := make(map[string]string, len(m))
	for k, v := range m {
		cp[k] = v
	}
	a.metadata = cp
}

// SetLabels replaces the full label map with a defensive copy.
func (a *Agent) SetLabels(m map[string]string) {
	cp := make(map[string]string, len(m))
	for k, v := range m {
		cp[k] = v
	}
	a.labels = cp
}

// SetCapabilities replaces the capability list with a defensive copy.
func (a *Agent) SetCapabilities(c []RunnerCapability) {
	a.capabilities = cloneCapabilities(c)
}

// Metadata returns the metadata value for the given key.
func (a *Agent) Metadata(key string) (string, bool) {
	v, ok := a.metadata[key]
	return v, ok
}

// MetadataAll returns a copy of the agent's metadata.
func (a *Agent) MetadataAll() map[string]string {
	out := make(map[string]string, len(a.metadata))
	for k, v := range a.metadata {
		out[k] = v
	}
	return out
}

// Label returns a label value for the given key.
func (a *Agent) Label(key string) (string, bool) {
	v, ok := a.labels[key]
	return v, ok
}

// LabelsAll returns a copy of the agent's labels.
func (a *Agent) LabelsAll() map[string]string {
	out := make(map[string]string, len(a.labels))
	for k, v := range a.labels {
		out[k] = v
	}
	return out
}

// LabelAdd sets a control-plane owned label on the agent.
func (a *Agent) LabelAdd(key, value string) {
	if existing, ok := a.labels[key]; ok && existing == value {
		return
	}
	a.labels[key] = value
	a.updatedAt = time.Now()
}

// LabelDelete removes a control-plane owned label from the agent.
func (a *Agent) LabelDelete(key string) {
	if _, ok := a.labels[key]; !ok {
		return
	}
	delete(a.labels, key)
	a.updatedAt = time.Now()
}

// Clone creates a deep copy of the agent model.
func (a *Agent) Clone() *Agent {
	var (
		md     = make(map[string]string, len(a.metadata))
		labels = make(map[string]string, len(a.labels))
		caps   = cloneCapabilities(a.capabilities)
	)
	for k, v := range a.metadata {
		md[k] = v
	}
	for k, v := range a.labels {
		labels[k] = v
	}

	return &Agent{
		createdAt: a.createdAt,
		updatedAt: a.updatedAt,

		metadata:     md,
		labels:       labels,
		capabilities: caps,

		id:       a.id,
		name:     a.name,
		os:       a.os,
		arch:     a.arch,
		platform: a.platform,

		uptimeSeconds: a.uptimeSeconds,

		status:     a.status,
		lastSeenAt: a.lastSeenAt,
		staleAt:    a.staleAt,

		revision:        a.revision,
		appliedRevision: a.appliedRevision,
		appliedStoreID:  a.appliedStoreID,
		appliedAt:       a.appliedAt,
		purgeOrphans:    a.purgeOrphans,
	}
}

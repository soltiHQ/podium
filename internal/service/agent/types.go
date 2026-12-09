package agent

import (
	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/storage"
)

const defaultListLimit = 30

// ListQuery describes a paginated agents listing request.
type ListQuery struct {
	// Criteria is turned into the backend's filter by the store.
	Criteria storage.AgentQueryCriteria

	Cursor string
	Limit  int
}

// Page is a paginated agents listing result.
type Page struct {
	Items      []*model.Agent
	NextCursor string
}

// PatchLabels updates control-plane owned labels for an agent.
//
// Semantics:
//   - ID is required.
//   - Labels replace the entire label set (no merge).
type PatchLabels struct {
	Labels map[string]string
	ID     string
}

// HeartbeatInput is what a poll tells of its agent.
type HeartbeatInput struct {
	// Agent is the agent as the poll describes it, built by model.NewAgentFrom,
	// which sets its last-seen time.
	Agent *model.Agent

	// AppliedStoreID and AppliedRevision are the store and the revision of the
	// desired state the poll says the agent applied: empty and 0 before its
	// first. The row keeps what Report records; the heartbeat only compares
	// them with the revision the store holds for the agent (Heartbeat).
	AppliedStoreID  string
	AppliedRevision uint64
}

// UpsertResult says what a heartbeat changed in the agent's row.
type UpsertResult struct {
	// Visible is true when the agent is new, or its status, name, labels or
	// capabilities differ from the stored row: what operators watch and a poll
	// can change (model.Agent.ChangedVisiblySince). The time of the poll and the
	// uptime move with every poll and are not visible, so a heartbeat that
	// changes nothing else reports false.
	Visible bool

	// Reconnected is true when the agent polls again after being away: it is
	// new to the store, its row was not active (inactive or disconnected, so it
	// came back), or it reports less uptime than the row (it restarted between
	// two polls). It is model.Agent.ReconnectedSince; the agent views are told
	// of it as of a visible change.
	Reconnected bool
}

// IssuedCredential is the credential ResetCredential issued, with its token.
type IssuedCredential struct {
	AgentID string
	// Token is the new token of the agent: the only place podium returns it,
	// apart from the calls it makes with it.
	Token string
	// Derived says whether the credential is derived from the enrollment secret,
	// which is so while one is set. Then Generation is its generation, at least 1,
	// and `podium agent-token --generation <Generation> <AgentID>` prints Token
	// again. A stored credential has a random token and no generation, 0 here.
	Derived    bool
	Generation uint32
}

package wire

import (
	"encoding/json"
	"strings"
	"time"

	taskv1 "github.com/soltiHQ/control-plane/api/gen/solti/task/v1"
	restv1 "github.com/soltiHQ/control-plane/api/rest/v1"
	"github.com/soltiHQ/control-plane/domain/enum"
	"github.com/soltiHQ/control-plane/domain/model"
)

// AgentToREST maps a domain Agent to its REST DTO. storeID is the ID of this
// store, empty before it has one: the agent is in sync when the revision it
// applied is its current one, of this store.
func AgentToREST(a *model.Agent, storeID string) restv1.Agent {
	if a == nil {
		return restv1.Agent{}
	}
	caps := make([]restv1.RunnerCapability, 0, len(a.Capabilities()))
	for _, c := range a.Capabilities() {
		workloads := make([]restv1.WorkloadGVK, 0, len(c.Workloads))
		for _, gvk := range c.Workloads {
			workloads = append(workloads, restv1.WorkloadGVK{Group: gvk.Group, Version: gvk.Version, Kind: gvk.Kind, SchemaFingerprint: gvk.SchemaFingerprint})
		}
		caps = append(caps, restv1.RunnerCapability{Name: c.Name, Labels: c.Labels, Workloads: workloads})
	}
	return restv1.Agent{
		Capabilities: caps,
		ID:           a.ID(),
		Name:         a.Name(),

		OS:            a.OS(),
		Arch:          a.Arch(),
		Platform:      a.Platform(),
		UptimeSeconds: a.UptimeSeconds(),

		Metadata: a.MetadataAll(),
		Labels:   a.LabelsAll(),

		Status:     a.Status().String(),
		LastSeenAt: a.LastSeenAt().Format(time.RFC3339),

		Revision:        a.Revision(),
		AppliedRevision: a.AppliedRevision(),
		InSync:          storeID != "" && a.AppliedStoreID() == storeID && a.AppliedRevision() == a.Revision(),
	}
}

// AgentTaskToREST maps a task an agent reported to its REST DTO, with r, the
// rollout of the task's spec on the agent, nil for a task podium does not
// manage: the slot is the one of the manifest the rollout deployed.
func AgentTaskToREST(t *model.AgentTask, r *model.Rollout) restv1.AgentTask {
	if t == nil {
		return restv1.AgentTask{}
	}
	st := t.Status()
	out := restv1.AgentTask{
		CreatedAt: t.CreatedAt().UnixMilli(),
		UpdatedAt: t.ReportedAt().UnixMilli(),
		Attempt:   int(st.GetAttempt()),

		UID:                t.UID(),
		Generation:         t.Generation(),
		ObservedGeneration: st.GetObservedGeneration(),
		ID:                 t.Name(),
		Status:             taskPhaseString(st.GetPhase()),
		Error:              st.GetError(),
		StoreID:            t.StoreID(),

		ExitCode:   st.ExitCode,
		Conditions: make([]restv1.AgentTaskCondition, 0, len(st.GetConditions())),
	}
	for _, c := range st.GetConditions() {
		at := c.GetLastTransitionTime()
		out.Conditions = append(out.Conditions, restv1.AgentTaskCondition{
			Type: c.GetType(), Status: conditionStatusString(c.GetStatus()), ObservedGeneration: c.GetObservedGeneration(),
			LastTransitionTime: &at, Reason: c.GetReason(), Message: c.GetMessage(),
		})
	}
	setRollout(&out, r)
	return out
}

// RolloutTaskToREST maps r, a rollout of a spec on an agent whose task the
// agent has not reported, to the REST DTO of that task: its name, the slot of
// the manifest r deployed, and r.
func RolloutTaskToREST(r *model.Rollout) restv1.AgentTask {
	out := restv1.AgentTask{Conditions: []restv1.AgentTaskCondition{}}
	if r != nil {
		out.ID = TaskNameForSpec(r.SpecID())
		setRollout(&out, r)
	}
	return out
}

// setRollout gives t the rollout r that manages it, if any, and the slot of
// the manifest r deployed.
func setRollout(t *restv1.AgentTask, r *model.Rollout) {
	if r == nil {
		return
	}
	t.Slot = r.Manifest().GetSpec().GetSlot()
	entry := RolloutEntryToREST(r)
	t.Rollout = &entry
}

// taskPhaseString is the lowercase name of a task phase: TASK_PHASE_RUNNING is
// "running".
func taskPhaseString(p taskv1.TaskPhase) string {
	return strings.ToLower(strings.TrimPrefix(p.String(), "TASK_PHASE_"))
}

// conditionStatusString is a condition status as the SDK names it: True, False
// or Unknown, empty for none, and the number of a status this version does not
// know.
func conditionStatusString(s taskv1.ConditionStatus) string {
	switch s {
	case taskv1.ConditionStatus_CONDITION_STATUS_UNKNOWN:
		return "Unknown"
	case taskv1.ConditionStatus_CONDITION_STATUS_TRUE:
		return "True"
	case taskv1.ConditionStatus_CONDITION_STATUS_FALSE:
		return "False"
	case taskv1.ConditionStatus_CONDITION_STATUS_UNSPECIFIED:
		return ""
	default:
		return s.String()
	}
}

// UserToREST maps a domain User to its REST DTO. Role-ID → Role-name lookup
// uses the built-in role catalogue (enum.BuiltinRoles); unknown IDs fall
// through as themselves.
func UserToREST(u *model.User) restv1.User {
	if u == nil {
		return restv1.User{}
	}
	perms := u.PermissionsAll()
	permStr := make([]string, 0, len(perms))
	for _, p := range perms {
		permStr = append(permStr, string(p))
	}
	roleIDs := u.RoleIDsAll()
	roleNames := make([]string, 0, len(roleIDs))
	for _, id := range roleIDs {
		if name, ok := roleNameByID[id]; ok {
			roleNames = append(roleNames, name)
		} else {
			roleNames = append(roleNames, id)
		}
	}
	return restv1.User{
		RoleIDs:     roleIDs,
		RoleNames:   roleNames,
		Disabled:    u.Disabled(),
		Subject:     u.Subject(),
		Email:       u.Email(),
		Name:        u.Name(),
		ID:          u.ID(),
		Permissions: permStr,
	}
}

// RoleToREST maps a domain Role to its REST DTO.
func RoleToREST(r *model.Role) restv1.Role {
	if r == nil {
		return restv1.Role{}
	}
	return restv1.Role{
		ID:   r.ID(),
		Name: r.Name(),
	}
}

// PermissionToREST returns the string form of a domain permission.
func PermissionToREST(p enum.Permission) string {
	return string(p)
}

// SessionToREST maps a domain Session to its REST DTO.
func SessionToREST(s *model.Session) restv1.Session {
	if s == nil {
		return restv1.Session{}
	}
	return restv1.Session{
		CreatedAt: s.CreatedAt(),
		UpdatedAt: s.UpdatedAt(),
		ExpiresAt: s.ExpiresAt(),
		RevokedAt: s.RevokedAt(),

		ID:           s.ID(),
		UserID:       s.UserID(),
		CredentialID: s.CredentialID(),
		AuthKind:     string(s.AuthKind()),

		Revoked: s.Revoked(),
	}
}

// SpecToREST maps a domain Spec to its REST DTO. Attaches the manifest
// preview — used by the UI to show what the agent will actually receive,
// without the store's label, which a deploy adds (SpecManifest).
func SpecToREST(ts *model.Spec) restv1.Spec {
	if ts == nil {
		return restv1.Spec{}
	}
	out := restv1.Spec{
		ID:                ts.ID(),
		Name:              ts.Name(),
		Slot:              ts.Slot(),
		Version:           ts.Version(),
		Generation:        ts.Generation(),
		DeletionRequested: ts.DeletionRequested(),

		TimeoutMs:      ts.TimeoutMs(),
		IntervalMs:     ts.IntervalMs(),
		BackoffFirstMs: ts.Backoff().FirstMs,
		BackoffMaxMs:   ts.Backoff().MaxMs,
		BackoffFactor:  ts.Backoff().Factor,

		Jitter:      string(ts.Backoff().Jitter),
		RestartType: string(ts.RestartType()),

		Targets:      ts.Targets(),
		TargetLabels: ts.TargetLabels(),
		RunnerLabels: ts.RunnerLabels(),

		CreatedAt: ts.CreatedAt().Format(time.RFC3339),
		UpdatedAt: ts.UpdatedAt().Format(time.RFC3339),
	}
	if w := ts.Workload(); !w.IsZero() {
		out.Workload = &restv1.Workload{APIVersion: w.APIVersion, Kind: w.Kind, SchemaFingerprint: w.SchemaFingerprint, Body: w.Body}
	}
	if p, err := specManifest(ts); err == nil {
		if preview, perr := CreateSpecWirePreview(p); perr == nil && len(preview) > 0 {
			out.CreateSpec = json.RawMessage(preview)
		}
	}
	return out
}

// RolloutSpecToREST builds the composite spec+rollouts REST DTO, flipping
// the `DirtyForRollout` flag when any rollout lags behind the spec generation.
func RolloutSpecToREST(ts *model.Spec, states []*model.Rollout) restv1.RolloutSpec {
	out := restv1.RolloutSpec{Spec: SpecToREST(ts)}
	if ts != nil {
		gen := ts.Generation()
		for _, ss := range states {
			if ss.IsStaleFor(gen) {
				out.DirtyForRollout = true
				break
			}
		}
	}
	if len(states) > 0 {
		out.Entries = make([]restv1.RolloutEntry, 0, len(states))
		for _, ss := range states {
			out.Entries = append(out.Entries, RolloutEntryToREST(ss))
		}
	}
	return out
}

// RolloutEntryToREST maps a domain Rollout to a REST rollout entry.
func RolloutEntryToREST(ss *model.Rollout) restv1.RolloutEntry {
	if ss == nil {
		return restv1.RolloutEntry{}
	}
	out := restv1.RolloutEntry{
		Status:             ss.Status().String(),
		DesiredGeneration:  ss.DesiredGeneration(),
		ObservedGeneration: ss.ObservedGeneration(),
		AgentID:            ss.AgentID(),
	}
	if !ss.LastSyncedAt().IsZero() {
		out.LastSyncedAt = ss.LastSyncedAt().Format(time.RFC3339)
	}
	if ss.Status() == enum.SyncStatusPending && !ss.UpdatedAt().IsZero() {
		out.PendingSince = ss.UpdatedAt().Format(time.RFC3339)
	}
	if ss.Error() != "" {
		out.Error = ss.Error()
	}
	return out
}

// roleNameByID maps built-in role IDs to display names. Unknown IDs are
// surfaced as themselves by UserToREST.
var roleNameByID = func() map[string]string {
	m := make(map[string]string, len(enum.BuiltinRoles))
	for _, r := range enum.BuiltinRoles {
		m[r.ID] = r.Name
	}
	return m
}()

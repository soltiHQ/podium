package upgrade_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	raftv1 "github.com/soltiHQ/control-plane/api/gen/solti/raft/v1"
	taskv1 "github.com/soltiHQ/control-plane/api/gen/solti/task/v1"
	"github.com/soltiHQ/control-plane/domain/enum"
	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/domain/wire"
	"github.com/soltiHQ/control-plane/internal/service/desired"
	"github.com/soltiHQ/control-plane/internal/service/spec"
	"github.com/soltiHQ/control-plane/internal/service/upgrade"
	"github.com/soltiHQ/control-plane/internal/storage"
	"github.com/soltiHQ/control-plane/internal/storage/inmemory"
	"github.com/soltiHQ/control-plane/internal/storage/snapshot"
)

// undeployedEdits is the error of a rollout deployed before the upgrade whose
// spec has edits that no deploy took.
const undeployedEdits = "deployed before the agent pull upgrade with undeployed edits; deploy the spec to resume"

// fingerprint is the schema fingerprint of the specs' workload and of the
// agents' runner.
const fingerprint = "8d4c1a0b2e3f40516273849506a7b8c9d0e1f2031425364758697a8b9c0d1e2f"

// The intents of the push path's rollouts, which version 4 wrote in field 10.
const (
	intentNoop uint64 = iota
	intentInstall
	intentUpdate
	intentUninstall
)

// created is the creation time of the entities of a legacy snapshot.
var created = time.Unix(1_700_000_000, 0)

// legacy is a snapshot as a podium before agent pull wrote it, in version 4: its
// agents carry an endpoint, its rollouts a task ID, attempts, an intent and a
// last push, and neither carries a revision or a manifest.
type legacy struct{ data []byte }

// pushField is a field of the push path that version 4 wrote and the schema now
// reserves: a string or a uint64.
type pushField struct {
	num   protowire.Number
	value any
}

// newLegacy starts a version-4 snapshot with its header.
func newLegacy(t *testing.T) *legacy {
	t.Helper()
	l := &legacy{}
	l.add(t, 1, &raftv1.SnapshotHeader{Magic: snapshot.Magic, Version: 4})
	return l
}

// add appends m to field num of the snapshot, with push, the push path's
// fields of m.
func (l *legacy) add(t *testing.T, num protowire.Number, m proto.Message, push ...pushField) {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range push {
		switch v := f.value.(type) {
		case string:
			b = protowire.AppendTag(b, f.num, protowire.BytesType)
			b = protowire.AppendString(b, v)
		case uint64:
			b = protowire.AppendTag(b, f.num, protowire.VarintType)
			b = protowire.AppendVarint(b, v)
		default:
			t.Fatalf("push field %d: a %T", f.num, v)
		}
	}
	l.data = protowire.AppendTag(l.data, num, protowire.BytesType)
	l.data = protowire.AppendBytes(l.data, b)
}

// agent adds the agent id, whose runner runs the specs' workload, with its
// endpoint.
func (l *legacy) agent(t *testing.T, id string) {
	t.Helper()
	a, err := model.NewAgent(id, "Agent "+id)
	if err != nil {
		t.Fatal(err)
	}
	a.SetCreatedAt(created)
	a.SetCapabilities([]model.RunnerCapability{{Name: "runner", Workloads: []model.GroupVersionKind{
		{Group: "solti.io", Version: "v1", Kind: "Container", SchemaFingerprint: fingerprint},
	}}})
	l.add(t, 2, wire.AgentToProto(a),
		pushField{3, id + ".example.net:50051"}, pushField{4, "grpc"}, pushField{5, uint64(1)}, pushField{10, uint64(30 * time.Second)})
}

// spec adds the spec id at generation, soft-deleted when deleting, which
// targets the agents targets.
func (l *legacy) spec(t *testing.T, id string, generation int, deleting bool, targets ...string) {
	t.Helper()
	ts := legacySpec(t, id, generation, targets...)
	ts.SetDeletionRequested(deleting)
	l.addSpec(t, ts)
}

// addSpec adds the spec ts.
func (l *legacy) addSpec(t *testing.T, ts *model.Spec) {
	t.Helper()
	m, err := wire.SpecToProto(ts)
	if err != nil {
		t.Fatal(err)
	}
	l.add(t, 8, m)
}

// legacySpec is the spec id at generation, which runs the agents' workload and
// targets the agents targets.
func legacySpec(t *testing.T, id string, generation int, targets ...string) *model.Spec {
	t.Helper()
	ts, err := model.NewSpec(id, "Spec "+id, "slot-"+id)
	if err != nil {
		t.Fatal(err)
	}
	ts.SetWorkload(model.Workload{APIVersion: "solti.io/v1", Kind: "Container", SchemaFingerprint: fingerprint, Body: map[string]any{"image": "busybox"}})
	ts.SetTargets(targets)
	ts.SetVersion(generation)
	ts.SetGeneration(generation)
	ts.SetCreatedAt(created)
	return ts
}

// rollout adds the rollout of the spec specID on the agent agentID, deployed at
// generation desired, with its status, observed generation and error, and the
// push path's intent.
func (l *legacy) rollout(t *testing.T, specID, agentID string, desired int, status enum.SyncStatus, observed int, errMsg string, intent uint64) {
	t.Helper()
	r, err := model.NewRollout(specID, agentID, desired)
	if err != nil {
		t.Fatal(err)
	}
	r.RestoreState(status, observed, errMsg, created)
	r.SetCreatedAt(created)
	r.SetUpdatedAt(created)
	l.add(t, 9, wire.RolloutToProto(r),
		pushField{4, "task-" + specID}, pushField{8, uint64(2)}, pushField{10, intent}, pushField{13, uint64(created.UnixNano())})
}

// restore decodes the snapshot and restores it into a new in-memory store, as a
// raft node restores a snapshot of its data directory.
func (l *legacy) restore(t *testing.T) *inmemory.Store {
	t.Helper()
	content, err := snapshot.Unmarshal(l.data)
	if err != nil {
		t.Fatalf("decode the version-4 snapshot: %v", err)
	}
	store := inmemory.New()
	store.RestoreFromSnapshot(content)
	return store
}

// manifestOf is the manifest of the stored spec id for the store storeID.
func manifestOf(t *testing.T, store storage.Storage, id, storeID string) *taskv1.TaskManifest {
	t.Helper()
	ts, err := store.GetSpec(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	m, err := wire.SpecManifest(ts, storeID)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// rolloutsOf returns every rollout of store, as raft's messages, by ID.
func rolloutsOf(t *testing.T, store storage.Storage) map[string]*raftv1.RolloutMsg {
	t.Helper()
	rollouts, err := storage.AllRollouts(context.Background(), store, store.BuildRolloutFilter(storage.RolloutQueryCriteria{}))
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string]*raftv1.RolloutMsg, len(rollouts))
	for _, r := range rollouts {
		out[r.ID()] = wire.RolloutToProto(r)
	}
	return out
}

// A version-4 snapshot restored, its store meta created, the upgrade gives each
// rollout deployed at its spec's generation the spec's manifest, and the
// revision its agent then takes, and marks it pending at that generation,
// whatever it was, an error of the push path dropped: its agent has not applied
// the manifest yet. A rollout of a spec edited since its deploy gets no
// manifest and fails with the hint to deploy, out of its agent's desired state;
// a spec soft-deleted before the upgrade is gone with its rollouts. Each agent whose rollouts got a manifest
// or were deleted takes one revision, however many it has: agent-2 one for two
// manifests, agent-3 one for the deleted rollout, and an agent without a row,
// deleted by the lifecycle, one for its rollout, which records it. agent-4,
// whose only rollout failed, takes none. A second run, as at the next
// leadership term, changes nothing.
func TestRestoreV4SnapshotThenUpgrade(t *testing.T) {
	ctx := context.Background()
	l := newLegacy(t)
	for _, id := range []string{"agent-1", "agent-2", "agent-3", "agent-4"} {
		l.agent(t, id)
	}
	l.spec(t, "spec-deployed", 2, false)
	l.spec(t, "spec-other", 1, false)
	l.spec(t, "spec-edited", 3, false)
	l.spec(t, "spec-deleted", 1, true)
	l.rollout(t, "spec-deployed", "agent-1", 2, enum.SyncStatusSynced, 2, "", intentNoop)
	l.rollout(t, "spec-deployed", "agent-2", 2, enum.SyncStatusPending, 1, "", intentUpdate)
	l.rollout(t, "spec-deployed", "agent-gone", 2, enum.SyncStatusSynced, 2, "", intentNoop)
	l.rollout(t, "spec-other", "agent-2", 1, enum.SyncStatusFailed, 0, "push failed", intentInstall)
	l.rollout(t, "spec-edited", "agent-1", 2, enum.SyncStatusSynced, 2, "", intentNoop)
	l.rollout(t, "spec-edited", "agent-4", 2, enum.SyncStatusFailed, 2, "boom", intentUpdate)
	l.rollout(t, "spec-deleted", "agent-3", 1, enum.SyncStatusPending, 1, "", intentUninstall)
	store := l.restore(t)
	meta, err := storage.EnsureStoreMeta(ctx, store, time.Now())
	if err != nil {
		t.Fatal(err)
	}

	now := time.Unix(1_800_000_000, 0)
	if err := upgrade.Run(ctx, store, now, zerolog.Nop()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	revisions := map[string]uint64{}
	for _, id := range []string{"agent-1", "agent-2", "agent-3", "agent-4"} {
		a, err := store.GetAgent(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		revisions[id] = a.Revision()
	}
	after, err := store.GetStoreMeta(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if after.ID() != meta.ID() || after.Revision() != 4 {
		t.Fatalf("store meta %s at revision %d, want %s at 4: one revision for each of agent-1, agent-2, agent-3 and agent-gone", after.ID(), after.Revision(), meta.ID())
	}
	if revisions["agent-4"] != 0 {
		t.Fatalf("agent-4, whose only rollout failed, took revision %d, want none", revisions["agent-4"])
	}
	taken := []uint64{revisions["agent-1"], revisions["agent-2"], revisions["agent-3"]}

	for _, tc := range []struct {
		spec, agent string
		manifest    bool
		status      enum.SyncStatus
		err         string
	}{
		{"spec-deployed", "agent-1", true, enum.SyncStatusPending, ""},
		{"spec-deployed", "agent-2", true, enum.SyncStatusPending, ""},
		{"spec-deployed", "agent-gone", true, enum.SyncStatusPending, ""},
		{"spec-other", "agent-2", true, enum.SyncStatusPending, ""},
		{"spec-edited", "agent-1", false, enum.SyncStatusFailed, undeployedEdits},
		{"spec-edited", "agent-4", false, enum.SyncStatusFailed, undeployedEdits},
	} {
		r, err := store.GetRollout(ctx, model.RolloutID(tc.spec, tc.agent))
		if err != nil {
			t.Fatalf("the rollout of %s on %s: %v", tc.spec, tc.agent, err)
		}
		if r.Status() != tc.status || r.Error() != tc.err || !r.UpdatedAt().Equal(now) {
			t.Errorf("the rollout of %s on %s is %s %q, updated at %v; want %s %q, updated at %v", tc.spec, tc.agent, r.Status(), r.Error(), r.UpdatedAt(), tc.status, tc.err, now)
		}
		if !tc.manifest {
			if r.Manifest() != nil || r.Revision() != 0 {
				t.Errorf("the rollout of %s on %s holds a manifest %v at revision %d, want none", tc.spec, tc.agent, r.Manifest(), r.Revision())
			}
			continue
		}
		if want := manifestOf(t, store, tc.spec, meta.ID()); !proto.Equal(r.Manifest(), want) {
			t.Errorf("the rollout of %s on %s holds manifest %v, want %v", tc.spec, tc.agent, r.Manifest(), want)
		}
		ts, err := store.GetSpec(ctx, tc.spec)
		if err != nil {
			t.Fatal(err)
		}
		if r.DesiredGeneration() != ts.Generation() {
			t.Errorf("the rollout of %s on %s is pending at generation %d, want its spec's %d", tc.spec, tc.agent, r.DesiredGeneration(), ts.Generation())
		}
		want, known := revisions[tc.agent]
		if !known {
			if r.Revision() == 0 || r.Revision() > after.Revision() || slices.Contains(taken, r.Revision()) {
				t.Errorf("the rollout of %s on %s, an agent without a row, records revision %d, want one of its own", tc.spec, tc.agent, r.Revision())
			}
			continue
		}
		if r.Revision() != want || want == 0 {
			t.Errorf("the rollout of %s on %s records revision %d, want its agent's %d", tc.spec, tc.agent, r.Revision(), want)
		}
	}
	if revisions["agent-3"] == 0 || revisions["agent-1"] == revisions["agent-2"] || revisions["agent-2"] == revisions["agent-3"] {
		t.Errorf("agents took revisions %v, want one each for agent-1, agent-2 and agent-3", revisions)
	}
	if _, err := store.GetSpec(ctx, "spec-deleted"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("the spec soft-deleted before the upgrade: %v, want it deleted", err)
	}
	if _, err := store.GetRollout(ctx, model.RolloutID("spec-deleted", "agent-3")); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("the rollout of the spec soft-deleted before the upgrade: %v, want it deleted", err)
	}

	states := desired.New(store, zerolog.Nop())
	for agentID, specs := range map[string][]string{"agent-1": {"spec-deployed"}, "agent-2": {"spec-deployed", "spec-other"}, "agent-4": nil} {
		st, err := states.Read(ctx, agentID)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, task := range st.Tasks {
			names = append(names, task.GetManifest().GetMetadata().GetName())
		}
		var want []string
		for _, id := range specs {
			want = append(want, wire.TaskNameForSpec(id))
		}
		slices.Sort(want)
		if st.StoreID != meta.ID() || st.Revision != revisions[agentID] || !slices.Equal(names, want) {
			t.Errorf("the desired state of %s: store %s, revision %d, tasks %v; want %s, %d, %v", agentID, st.StoreID, st.Revision, names, meta.ID(), revisions[agentID], want)
		}
	}

	rollouts := rolloutsOf(t, store)
	if err := upgrade.Run(ctx, store, now.Add(time.Hour), zerolog.Nop()); err != nil {
		t.Fatalf("the second Run: %v", err)
	}
	again, err := store.GetStoreMeta(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if again.Revision() != after.Revision() {
		t.Fatalf("the second Run took the store meta from revision %d to %d, want no revision", after.Revision(), again.Revision())
	}
	for id, was := range rolloutsOf(t, store) {
		if !proto.Equal(was, rollouts[id]) {
			t.Errorf("the second Run changed the rollout %s: %v, was %v", id, was, rollouts[id])
		}
	}
}

// Without a store meta, which the leader creates before the upgrade, the
// upgrade changes nothing and returns nil: the term goes on, and the next run
// upgrades.
func TestRunWithoutStoreMetaChangesNothing(t *testing.T) {
	ctx := context.Background()
	l := newLegacy(t)
	l.agent(t, "agent-1")
	l.spec(t, "spec-deployed", 1, false)
	l.spec(t, "spec-deleted", 1, true)
	l.rollout(t, "spec-deployed", "agent-1", 1, enum.SyncStatusSynced, 1, "", intentNoop)
	l.rollout(t, "spec-deleted", "agent-1", 1, enum.SyncStatusPending, 1, "", intentUninstall)
	store := l.restore(t)
	before := rolloutsOf(t, store)

	if err := upgrade.Run(ctx, store, time.Now(), zerolog.Nop()); err != nil {
		t.Fatalf("Run without a store meta: %v, want nil", err)
	}
	if _, err := store.GetStoreMeta(ctx); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("GetStoreMeta after the run: %v, want ErrNotFound", err)
	}
	if _, err := store.GetSpec(ctx, "spec-deleted"); err != nil {
		t.Fatalf("the soft-deleted spec after the run: %v, want it kept", err)
	}
	after := rolloutsOf(t, store)
	if len(after) != len(before) {
		t.Fatalf("%d rollouts after the run, want the %d before", len(after), len(before))
	}
	for id, r := range after {
		if !proto.Equal(r, before[id]) {
			t.Errorf("the run changed the rollout %s: %v, was %v", id, r, before[id])
		}
	}
}

// A rollout synced at its spec's generation without a manifest, as every
// rollout an earlier podium deployed, is deployed again by Deploy, without the
// upgrade: it gets the spec's manifest and goes pending, and its agent takes
// one revision, which it records.
func TestDeployGivesAPreUpgradeRolloutItsManifest(t *testing.T) {
	ctx := context.Background()
	l := newLegacy(t)
	l.agent(t, "agent-1")
	l.spec(t, "spec-1", 2, false, "agent-1")
	l.rollout(t, "spec-1", "agent-1", 2, enum.SyncStatusSynced, 2, "", intentNoop)
	store := l.restore(t)
	meta, err := storage.EnsureStoreMeta(ctx, store, time.Now())
	if err != nil {
		t.Fatal(err)
	}

	if err := spec.New(store, zerolog.Nop()).Deploy(ctx, "spec-1", nil); err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	r, err := store.GetRollout(ctx, model.RolloutID("spec-1", "agent-1"))
	if err != nil {
		t.Fatal(err)
	}
	if want := manifestOf(t, store, "spec-1", meta.ID()); !proto.Equal(r.Manifest(), want) {
		t.Fatalf("the rollout holds manifest %v after Deploy, want %v", r.Manifest(), want)
	}
	a, err := store.GetAgent(ctx, "agent-1")
	if err != nil {
		t.Fatal(err)
	}
	after, err := store.GetStoreMeta(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if r.Status() != enum.SyncStatusPending || r.DesiredGeneration() != 2 || a.Revision() != 1 || r.Revision() != 1 || after.Revision() != 1 {
		t.Fatalf("after Deploy: rollout %s at generation %d recording revision %d, agent at revision %d, store meta at %d; want pending at 2, and one revision, 1, everywhere",
			r.Status(), r.DesiredGeneration(), r.Revision(), a.Revision(), after.Revision())
	}
}

// A target that a deploy dropped before the upgrade, whose task the earlier
// version had not uninstalled yet, as on an agent that was offline, left a
// rollout pending with the push path's intent to uninstall, which the decoders
// drop. When its spec is at the generation of that deploy, the rollout gets the
// spec's manifest like any other, pending at that generation and at the
// revision its agent then takes, so that the agent takes the task over under
// podium's label; the next deploy of the spec deletes the rollout, and its agent
// takes another revision. When the spec changed what it runs since, the
// rollout fails like the others and its agent takes no revision; adding the
// target back and deploying gives the rollout the manifest, and removing the
// target and deploying again deletes it.
func TestUnfinishedRemovalComesBackUnderTheLabel(t *testing.T) {
	ctx := context.Background()
	l := newLegacy(t)
	for _, id := range []string{"agent-1", "agent-2", "agent-3"} {
		l.agent(t, id)
	}
	l.spec(t, "spec-current", 2, false, "agent-1")
	l.spec(t, "spec-edited", 3, false, "agent-1")
	l.rollout(t, "spec-current", "agent-1", 2, enum.SyncStatusSynced, 2, "", intentNoop)
	l.rollout(t, "spec-current", "agent-2", 2, enum.SyncStatusPending, 2, "", intentUninstall)
	l.rollout(t, "spec-edited", "agent-1", 2, enum.SyncStatusSynced, 2, "", intentNoop)
	l.rollout(t, "spec-edited", "agent-3", 2, enum.SyncStatusPending, 2, "", intentUninstall)
	store := l.restore(t)
	meta, err := storage.EnsureStoreMeta(ctx, store, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := upgrade.Run(ctx, store, time.Now(), zerolog.Nop()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	revision := func(agentID string) uint64 {
		t.Helper()
		a, err := store.GetAgent(ctx, agentID)
		if err != nil {
			t.Fatal(err)
		}
		return a.Revision()
	}
	rollout := func(specID, agentID string) *model.Rollout {
		t.Helper()
		r, err := store.GetRollout(ctx, model.RolloutID(specID, agentID))
		if err != nil {
			t.Fatalf("the rollout of %s on %s: %v", specID, agentID, err)
		}
		return r
	}
	gone := func(what, specID, agentID string) {
		t.Helper()
		if _, err := store.GetRollout(ctx, model.RolloutID(specID, agentID)); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("the rollout of %s on %s %s: %v, want it deleted", specID, agentID, what, err)
		}
	}
	specs := spec.New(store, zerolog.Nop())
	retarget := func(specID string, targets ...string) {
		t.Helper()
		ts, err := store.GetSpec(ctx, specID)
		if err != nil {
			t.Fatal(err)
		}
		ts.SetTargets(targets)
		if err := store.UpsertSpec(ctx, ts); err != nil {
			t.Fatal(err)
		}
		if err := specs.Deploy(ctx, specID, nil); err != nil {
			t.Fatalf("Deploy %s to %v: %v", specID, targets, err)
		}
	}

	r := rollout("spec-current", "agent-2")
	if want := manifestOf(t, store, "spec-current", meta.ID()); !proto.Equal(r.Manifest(), want) || r.Status() != enum.SyncStatusPending ||
		r.DesiredGeneration() != 2 || r.Revision() == 0 || r.Revision() != revision("agent-2") {
		t.Fatalf("the unfinished removal after the upgrade: %s at generation %d, revision %d (agent-2 at %d), manifest %v; want pending at 2 with the spec's manifest, at agent-2's new revision",
			r.Status(), r.DesiredGeneration(), r.Revision(), revision("agent-2"), r.Manifest())
	}
	r = rollout("spec-edited", "agent-3")
	if r.Manifest() != nil || r.Status() != enum.SyncStatusFailed || r.Error() != undeployedEdits || revision("agent-3") != 0 {
		t.Fatalf("the unfinished removal of an edited spec after the upgrade: %s %q with manifest %v, agent-3 at revision %d; want failed with the hint to deploy, no manifest and no revision",
			r.Status(), r.Error(), r.Manifest(), revision("agent-3"))
	}

	took := revision("agent-2")
	if err := specs.Deploy(ctx, "spec-current", nil); err != nil {
		t.Fatalf("Deploy spec-current: %v", err)
	}
	gone("after the next deploy of its spec", "spec-current", "agent-2")
	if revision("agent-2") <= took {
		t.Fatalf("agent-2 at revision %d after the deploy that deleted its rollout, want above %d", revision("agent-2"), took)
	}

	retarget("spec-edited", "agent-1", "agent-3")
	r = rollout("spec-edited", "agent-3")
	if want := manifestOf(t, store, "spec-edited", meta.ID()); !proto.Equal(r.Manifest(), want) || r.Status() != enum.SyncStatusPending || r.DesiredGeneration() != 3 {
		t.Fatalf("the failed removal once its target is added back and deployed: %s at generation %d with manifest %v; want pending at 3 with the spec's manifest",
			r.Status(), r.DesiredGeneration(), r.Manifest())
	}
	retarget("spec-edited", "agent-1")
	gone("once its target is removed and deployed again", "spec-edited", "agent-3")
}

// A spec whose manifest cannot be built, as one with a runner label that no
// manifest takes, fails its rollouts deployed before the upgrade with the
// build's error, which Run logs once, at WARN, and the upgrade goes on: the
// rollout of another spec gets its manifest at its agent's new revision, and
// Run returns nil. A second run, as at the next leadership term, changes
// nothing and logs nothing.
func TestUnbuildableManifestFailsItsRollouts(t *testing.T) {
	ctx := context.Background()
	l := newLegacy(t)
	l.agent(t, "agent-1")
	l.spec(t, "spec-good", 1, false, "agent-1")
	bad := legacySpec(t, "spec-bad", 1, "agent-1")
	bad.SetRunnerLabels(map[string]string{"not a label!": "x"})
	l.addSpec(t, bad)
	l.rollout(t, "spec-good", "agent-1", 1, enum.SyncStatusSynced, 1, "", intentNoop)
	l.rollout(t, "spec-bad", "agent-1", 1, enum.SyncStatusSynced, 1, "", intentNoop)
	store := l.restore(t)
	meta, err := storage.EnsureStoreMeta(ctx, store, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	_, buildErr := wire.SpecManifest(bad, meta.ID())
	if buildErr == nil {
		t.Fatal("the manifest of spec-bad builds, want it refused")
	}
	var logs bytes.Buffer
	logger := zerolog.New(&logs)

	if err := upgrade.Run(ctx, store, time.Now(), logger); err != nil {
		t.Fatalf("Run with a spec whose manifest cannot be built: %v, want nil", err)
	}
	a, err := store.GetAgent(ctx, "agent-1")
	if err != nil {
		t.Fatal(err)
	}
	good, err := store.GetRollout(ctx, model.RolloutID("spec-good", "agent-1"))
	if err != nil {
		t.Fatal(err)
	}
	if want := manifestOf(t, store, "spec-good", meta.ID()); !proto.Equal(good.Manifest(), want) || good.Status() != enum.SyncStatusPending ||
		good.Revision() != 1 || a.Revision() != 1 {
		t.Fatalf("the rollout of spec-good: %s at revision %d (agent-1 at %d) with manifest %v; want pending at revision 1 with the spec's manifest",
			good.Status(), good.Revision(), a.Revision(), good.Manifest())
	}
	failed, err := store.GetRollout(ctx, model.RolloutID("spec-bad", "agent-1"))
	if err != nil {
		t.Fatal(err)
	}
	want := "deployed before the agent pull upgrade, and its spec's manifest cannot be built: " + buildErr.Error()
	if failed.Status() != enum.SyncStatusFailed || failed.Error() != want || failed.Manifest() != nil || failed.Revision() != 0 {
		t.Fatalf("the rollout of spec-bad: %s %q at revision %d with manifest %v; want failed with %q, no manifest and no revision",
			failed.Status(), failed.Error(), failed.Revision(), failed.Manifest(), want)
	}
	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	var line map[string]any
	if len(lines) != 1 || json.Unmarshal([]byte(lines[0]), &line) != nil {
		t.Fatalf("Run logged %q, want one line", logs.String())
	}
	if line["level"] != "warn" || line["spec_id"] != "spec-bad" || line["rollouts"] != float64(1) || line["error"] != buildErr.Error() {
		t.Fatalf("Run logged %v, want a WARN naming spec-bad, its one rollout and the build's error", line)
	}

	rollouts := rolloutsOf(t, store)
	logs.Reset()
	if err := upgrade.Run(ctx, store, time.Now(), logger); err != nil {
		t.Fatalf("the second Run: %v", err)
	}
	again, err := store.GetStoreMeta(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if again.Revision() != 1 || logs.Len() != 0 {
		t.Fatalf("the second Run left the store meta at revision %d and logged %q, want revision 1 and nothing", again.Revision(), logs.String())
	}
	for id, was := range rolloutsOf(t, store) {
		if !proto.Equal(was, rollouts[id]) {
			t.Errorf("the second Run changed the rollout %s: %v, was %v", id, was, rollouts[id])
		}
	}
}

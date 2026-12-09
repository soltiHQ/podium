package spec

import (
	"context"
	"errors"
	"io"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"google.golang.org/protobuf/proto"

	"github.com/soltiHQ/control-plane/domain/enum"
	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/domain/wire"
	"github.com/soltiHQ/control-plane/internal/storage"
	"github.com/soltiHQ/control-plane/internal/storage/inmemory"
)

func mkService(t *testing.T) (*Service, *inmemory.Store) {
	t.Helper()
	store := inmemory.New()
	if _, err := storage.EnsureStoreMeta(context.Background(), store, time.Now()); err != nil {
		t.Fatal(err)
	}
	log := zerolog.New(io.Discard)
	seedTestSchema(t, store)
	return New(store, log), store
}

// revisions returns the store meta's revision and the revision of each agent
// of ids.
func revisions(t *testing.T, store *inmemory.Store, ids ...string) (uint64, map[string]uint64) {
	t.Helper()
	ctx := context.Background()
	meta, err := store.GetStoreMeta(ctx)
	if err != nil {
		t.Fatal(err)
	}
	agents := make(map[string]uint64, len(ids))
	for _, id := range ids {
		a, err := store.GetAgent(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		agents[id] = a.Revision()
	}
	return meta.Revision(), agents
}

func mkSpec(t *testing.T, svc *Service, store *inmemory.Store, id string, targets []string) *model.Spec {
	t.Helper()
	ts, err := model.NewSpec(id, "n-"+id, "slot-"+id)
	if err != nil {
		t.Fatalf("NewSpec: %v", err)
	}
	ts.SetTargets(targets)
	ts.SetWorkload(testWorkload(t))
	if err = store.UpsertSpec(context.Background(), ts); err != nil {
		t.Fatalf("UpsertSpec: %v", err)
	}
	for _, agentID := range targets {
		ag, err := model.NewAgentFrom(model.AgentParams{ID: agentID, Name: "a-" + agentID})
		if err != nil {
			t.Fatalf("NewAgentFrom: %v", err)
		}
		ag.SetCapabilities([]model.RunnerCapability{containerRunner("runner", testFingerprint(t))})
		if err = store.UpsertAgent(context.Background(), ag); err != nil {
			t.Fatalf("UpsertAgent: %v", err)
		}
	}
	return ts
}

func TestUpsertBumpsVersionAlwaysGenerationOnRuntimeChange(t *testing.T) {
	svc, store := mkService(t)
	ts := mkSpec(t, svc, store, "sp-1", nil)

	renamed := ts.Clone()
	renamed.SetName("new-name")
	if _, err := svc.Upsert(context.Background(), renamed, 0); err != nil {
		t.Fatalf("Upsert rename: %v", err)
	}
	afterRename, _ := store.GetSpec(context.Background(), ts.ID())
	if afterRename.Version() != 2 {
		t.Errorf("rename: version should bump to 2, got %d", afterRename.Version())
	}
	if afterRename.Generation() != 1 {
		t.Errorf("rename: generation must NOT bump, got %d", afterRename.Generation())
	}

	changed := afterRename.Clone()
	changed.SetTimeoutMs(60_000)
	if _, err := svc.Upsert(context.Background(), changed, 0); err != nil {
		t.Fatalf("Upsert runtime: %v", err)
	}
	afterRuntime, _ := store.GetSpec(context.Background(), ts.ID())
	if afterRuntime.Version() != 3 {
		t.Errorf("runtime: version should bump to 3, got %d", afterRuntime.Version())
	}
	if afterRuntime.Generation() != 2 {
		t.Errorf("runtime: generation should bump to 2, got %d", afterRuntime.Generation())
	}
}

func TestDeployFreshTargetsInstall(t *testing.T) {
	svc, store := mkService(t)
	mkSpec(t, svc, store, "sp-1", []string{"agent-a", "agent-b"})

	if err := svc.Deploy(context.Background(), "sp-1", nil); err != nil {
		t.Fatalf("Deploy: %v", err)
	}

	rs := listRollouts(t, store, "sp-1")
	if len(rs) != 2 {
		t.Fatalf("expected 2 rollouts, got %d", len(rs))
	}
	for _, r := range rs {
		if r.Status() != enum.SyncStatusPending || r.DesiredGeneration() != 1 {
			t.Errorf("agent %s: status=%s gen %d, want pending gen 1", r.AgentID(), r.Status(), r.DesiredGeneration())
		}
	}
}

// Deploy leaves a rollout synced at the spec generation with its manifest, and
// gives its agent no revision; a rollout still pending is deployed again, with a
// new revision of its agent.
func TestDeploySkipsAlreadySyncedAtSameGeneration(t *testing.T) {
	svc, store := mkService(t)
	mkSpec(t, svc, store, "sp-1", []string{"agent-a", "agent-b"})

	_ = svc.Deploy(context.Background(), "sp-1", nil)

	rA, _ := store.GetRollout(context.Background(), model.RolloutID("sp-1", "agent-a"))
	rA.MarkSynced(1)
	_ = store.UpsertRollout(context.Background(), rA)
	synced, _ := store.GetRollout(context.Background(), rA.ID())
	metaBefore, before := revisions(t, store, "agent-a", "agent-b")

	if err := svc.Deploy(context.Background(), "sp-1", nil); err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	rA2, _ := store.GetRollout(context.Background(), model.RolloutID("sp-1", "agent-a"))
	if rA2.Status() != enum.SyncStatusSynced || !rA2.UpdatedAt().Equal(synced.UpdatedAt()) {
		t.Errorf("synced agent-a: status %s, rewritten %v, want synced and untouched", rA2.Status(), !rA2.UpdatedAt().Equal(synced.UpdatedAt()))
	}

	rB, _ := store.GetRollout(context.Background(), model.RolloutID("sp-1", "agent-b"))
	if rB.Status() != enum.SyncStatusPending {
		t.Errorf("never-synced agent-b status: got %s, want pending", rB.Status())
	}
	metaAfter, after := revisions(t, store, "agent-a", "agent-b")
	if metaAfter != metaBefore+1 || after["agent-a"] != before["agent-a"] || after["agent-b"] <= before["agent-b"] || rB.Revision() != after["agent-b"] {
		t.Errorf("revisions: store %d → %d, agent-a %d → %d, agent-b %d → %d, agent-b's rollout %d; want one new revision, agent-b's, in its rollout",
			metaBefore, metaAfter, before["agent-a"], after["agent-a"], before["agent-b"], after["agent-b"], rB.Revision())
	}
}

// Deploy deploys a failed rollout of the spec generation again: pending, with a
// new revision of its agent, which the rollout records, so that the agent
// applies it again.
func TestDeployRetriesFailedRollout(t *testing.T) {
	svc, store := mkService(t)
	ctx := context.Background()
	mkSpec(t, svc, store, "sp-1", []string{"agent-a"})
	if err := svc.Deploy(ctx, "sp-1", nil); err != nil {
		t.Fatal(err)
	}
	r, err := store.GetRollout(ctx, model.RolloutID("sp-1", "agent-a"))
	if err != nil {
		t.Fatal(err)
	}
	r.MarkFailed("the agent refused the manifest")
	if err := store.UpsertRollout(ctx, r); err != nil {
		t.Fatal(err)
	}
	metaBefore, before := revisions(t, store, "agent-a")

	if err := svc.Deploy(ctx, "sp-1", nil); err != nil {
		t.Fatalf("Deploy: %v", err)
	}

	r, err = store.GetRollout(ctx, model.RolloutID("sp-1", "agent-a"))
	if err != nil {
		t.Fatal(err)
	}
	if r.Status() != enum.SyncStatusPending || r.Error() != "" || r.DesiredGeneration() != 1 {
		t.Fatalf("the failed rollout is %s at generation %d with error %q, want pending at 1 without an error", r.Status(), r.DesiredGeneration(), r.Error())
	}
	metaAfter, after := revisions(t, store, "agent-a")
	if metaAfter != metaBefore+1 || after["agent-a"] <= before["agent-a"] || r.Revision() != after["agent-a"] {
		t.Fatalf("revisions: store %d → %d, agent %d → %d, rollout %d; want a new revision of the agent in the rollout",
			metaBefore, metaAfter, before["agent-a"], after["agent-a"], r.Revision())
	}
}

// A deploy of an edit of what the spec runs replaces the manifest of a rollout
// synced at the earlier generation with the edited spec's, and records the
// agent's new revision in the rollout, which is pending at the new generation
// until the agent applies it.
func TestDeployQueuesUpdateForStaleRollout(t *testing.T) {
	svc, store := mkService(t)
	ctx := context.Background()
	ts := mkSpec(t, svc, store, "sp-1", []string{"agent-a"})

	if err := svc.Deploy(ctx, "sp-1", nil); err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	rA, err := store.GetRollout(ctx, model.RolloutID("sp-1", "agent-a"))
	if err != nil {
		t.Fatal(err)
	}
	first := rA.Manifest()
	rA.MarkSynced(1)
	if err := store.UpsertRollout(ctx, rA); err != nil {
		t.Fatal(err)
	}

	ts.SetTimeoutMs(60_000)
	if _, err := svc.Upsert(ctx, ts, 0); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	edited, err := store.GetSpec(ctx, "sp-1")
	if err != nil {
		t.Fatal(err)
	}
	_, before := revisions(t, store, "agent-a")

	if err := svc.Deploy(ctx, "sp-1", nil); err != nil {
		t.Fatalf("Deploy of the edit: %v", err)
	}

	rA2, err := store.GetRollout(ctx, model.RolloutID("sp-1", "agent-a"))
	if err != nil {
		t.Fatal(err)
	}
	if rA2.Status() != enum.SyncStatusPending || rA2.DesiredGeneration() != 2 || rA2.ObservedGeneration() != 1 {
		t.Errorf("stale rollout: status %s desired %d observed %d, want pending at 2, observed 1",
			rA2.Status(), rA2.DesiredGeneration(), rA2.ObservedGeneration())
	}
	meta, err := store.GetStoreMeta(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want, err := wire.SpecManifest(edited, meta.ID())
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(rA2.Manifest(), want) {
		t.Errorf("rollout manifest %v, want the edited spec's %v", rA2.Manifest(), want)
	}
	if proto.Equal(want, first) {
		t.Fatalf("the edited spec's manifest is the first deploy's: the edit changed nothing the test can see")
	}
	_, after := revisions(t, store, "agent-a")
	if after["agent-a"] <= before["agent-a"] || rA2.Revision() != after["agent-a"] {
		t.Errorf("revisions: agent %d → %d, rollout %d; want a new revision of the agent recorded in the rollout",
			before["agent-a"], after["agent-a"], rA2.Revision())
	}
}

func TestDeployDeletesRolloutOfRemovedTarget(t *testing.T) {
	svc, store := mkService(t)
	ts := mkSpec(t, svc, store, "sp-1", []string{"agent-a", "agent-b"})

	_ = svc.Deploy(context.Background(), "sp-1", nil)
	for _, ag := range []string{"agent-a", "agent-b"} {
		r, _ := store.GetRollout(context.Background(), model.RolloutID("sp-1", ag))
		r.MarkSynced(1)
		_ = store.UpsertRollout(context.Background(), r)
	}

	ts.SetTargets([]string{"agent-a"})
	_, _ = svc.Upsert(context.Background(), ts, 0)
	_ = svc.Deploy(context.Background(), "sp-1", nil)

	if _, err := store.GetRollout(context.Background(), model.RolloutID("sp-1", "agent-b")); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("dropped agent-b rollout: %v, want it deleted", err)
	}
	rA, _ := store.GetRollout(context.Background(), model.RolloutID("sp-1", "agent-a"))
	if rA.Status() != enum.SyncStatusSynced {
		t.Errorf("kept agent-a status: got %s, want synced", rA.Status())
	}
}

// Deploy stores with each rollout the spec's manifest labelled with the store,
// issues each agent it deploys to one revision, and records that revision in
// the rollout.
func TestDeployStoresLabeledManifestAndBumpsRevision(t *testing.T) {
	svc, store := mkService(t)
	ctx := context.Background()
	agents := []string{"agent-a", "agent-b"}
	ts := mkSpec(t, svc, store, "sp-1", agents)
	metaBefore, before := revisions(t, store, agents...)

	if err := svc.Deploy(ctx, "sp-1", nil); err != nil {
		t.Fatalf("Deploy: %v", err)
	}

	meta, err := store.GetStoreMeta(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want, err := wire.SpecManifest(ts, meta.ID())
	if err != nil {
		t.Fatal(err)
	}
	if got := want.GetMetadata().GetLabels()[model.ManagedByLabel]; got != "podium."+meta.ID() {
		t.Fatalf("the manifest's %s label is %q, want podium.%s", model.ManagedByLabel, got, meta.ID())
	}
	metaAfter, after := revisions(t, store, agents...)
	if metaAfter != metaBefore+2 {
		t.Fatalf("the deploy issued %d revisions, want one per agent, 2", metaAfter-metaBefore)
	}
	for _, id := range agents {
		r, err := store.GetRollout(ctx, model.RolloutID("sp-1", id))
		if err != nil {
			t.Fatal(err)
		}
		if !proto.Equal(r.Manifest(), want) {
			t.Errorf("%s: rollout manifest %v, want %v", id, r.Manifest(), want)
		}
		if after[id] <= before[id] || r.Revision() != after[id] {
			t.Errorf("%s: agent revision %d → %d, rollout revision %d, want a new revision recorded in the rollout", id, before[id], after[id], r.Revision())
		}
	}
}

// A target that left the spec loses its rollout at the next deploy and gets a
// revision; the target that stays, whose rollout is synced at the generation,
// does not.
func TestRetargetRemovesRolloutAndBumps(t *testing.T) {
	svc, store := mkService(t)
	ctx := context.Background()
	ts := mkSpec(t, svc, store, "sp-1", []string{"agent-a", "agent-b"})
	if err := svc.Deploy(ctx, "sp-1", nil); err != nil {
		t.Fatal(err)
	}
	kept, err := store.GetRollout(ctx, model.RolloutID("sp-1", "agent-a"))
	if err != nil {
		t.Fatal(err)
	}
	kept.MarkSynced(1)
	if err := store.UpsertRollout(ctx, kept); err != nil {
		t.Fatal(err)
	}
	metaBefore, before := revisions(t, store, "agent-a", "agent-b")

	ts.SetTargets([]string{"agent-a"})
	if _, err := svc.Upsert(ctx, ts, 0); err != nil {
		t.Fatal(err)
	}
	if err := svc.Deploy(ctx, "sp-1", nil); err != nil {
		t.Fatal(err)
	}

	if _, err := store.GetRollout(ctx, model.RolloutID("sp-1", "agent-b")); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("rollout of the removed target: %v, want it deleted", err)
	}
	metaAfter, after := revisions(t, store, "agent-a", "agent-b")
	if metaAfter != metaBefore+1 || after["agent-b"] <= before["agent-b"] || after["agent-a"] != before["agent-a"] {
		t.Fatalf("revisions: store %d → %d, agent-a %d → %d, agent-b %d → %d; want one new revision, agent-b's",
			metaBefore, metaAfter, before["agent-a"], after["agent-a"], before["agent-b"], after["agent-b"])
	}
}

// Delete removes the spec and its rollouts at once, with no soft delete, and
// issues every agent that had one of them a revision.
func TestSpecDeleteRemovesAtOnce(t *testing.T) {
	svc, store := mkService(t)
	ctx := context.Background()
	agents := []string{"agent-a", "agent-b"}
	mkSpec(t, svc, store, "sp-1", agents)
	if err := svc.Deploy(ctx, "sp-1", nil); err != nil {
		t.Fatal(err)
	}
	metaBefore, before := revisions(t, store, agents...)

	if err := svc.Delete(ctx, "sp-1"); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	if _, err := store.GetSpec(ctx, "sp-1"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("spec after delete: %v, want it gone", err)
	}
	if rs := listRollouts(t, store, "sp-1"); len(rs) != 0 {
		t.Fatalf("delete left %d rollouts", len(rs))
	}
	metaAfter, after := revisions(t, store, agents...)
	if metaAfter != metaBefore+2 {
		t.Fatalf("the delete issued %d revisions, want one per agent, 2", metaAfter-metaBefore)
	}
	for _, id := range agents {
		if after[id] <= before[id] {
			t.Errorf("%s: revision %d → %d, want a new one", id, before[id], after[id])
		}
	}
}

// A store has no store meta until its leader creates one: until then a deploy
// or a delete that would change an agent's desired state is refused with
// storage.ErrNoStoreMeta, an ErrUnavailable, and writes nothing.
func TestDeployAndDeleteWithoutStoreMetaAreUnavailable(t *testing.T) {
	ctx := context.Background()
	store := inmemory.New()
	seedTestSchema(t, store)
	svc := New(store, zerolog.New(io.Discard))
	mkSpec(t, svc, store, "sp-1", []string{"agent-a"})

	if err := svc.Deploy(ctx, "sp-1", nil); !errors.Is(err, storage.ErrNoStoreMeta) || !errors.Is(err, storage.ErrUnavailable) {
		t.Fatalf("Deploy without a store meta: %v, want ErrNoStoreMeta, an ErrUnavailable", err)
	}
	if rs := listRollouts(t, store, "sp-1"); len(rs) != 0 {
		t.Fatalf("the refused deploy wrote %d rollouts", len(rs))
	}

	r, err := model.NewRollout("sp-1", "agent-a", 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertRollout(ctx, r); err != nil {
		t.Fatal(err)
	}
	if err := svc.Delete(ctx, "sp-1"); !errors.Is(err, storage.ErrNoStoreMeta) || !errors.Is(err, storage.ErrUnavailable) {
		t.Fatalf("Delete without a store meta: %v, want ErrNoStoreMeta, an ErrUnavailable", err)
	}
	if _, err := store.GetSpec(ctx, "sp-1"); err != nil {
		t.Fatalf("the refused delete removed the spec: %v", err)
	}
	if rs := listRollouts(t, store, "sp-1"); len(rs) != 1 {
		t.Fatalf("the refused delete left %d rollouts, want 1", len(rs))
	}
}

func TestDeleteFastPathWithoutRollouts(t *testing.T) {
	svc, store := mkService(t)
	mkSpec(t, svc, store, "sp-1", nil)

	if err := svc.Delete(context.Background(), "sp-1"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := store.GetSpec(context.Background(), "sp-1"); err == nil {
		t.Fatal("spec should be gone")
	}
}

func TestDeleteDropsSpecAndRollouts(t *testing.T) {
	svc, store := mkService(t)
	mkSpec(t, svc, store, "sp-1", []string{"agent-a"})
	_ = svc.Deploy(context.Background(), "sp-1", nil)

	r, _ := store.GetRollout(context.Background(), model.RolloutID("sp-1", "agent-a"))
	r.MarkSynced(1)
	_ = store.UpsertRollout(context.Background(), r)

	if err := svc.Delete(context.Background(), "sp-1"); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	if _, err := store.GetSpec(context.Background(), "sp-1"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("spec after delete: %v, want it gone", err)
	}
	if _, err := store.GetRollout(context.Background(), model.RolloutID("sp-1", "agent-a")); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("rollout after delete: %v, want it gone", err)
	}
	if err := svc.Delete(context.Background(), "sp-1"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("second delete: %v, want ErrNotFound", err)
	}
}

func TestDeployRejectsUnknownTargets(t *testing.T) {
	svc, store := mkService(t)

	ts, err := model.NewSpec("sp-1", "n-sp-1", "slot-sp-1")
	if err != nil {
		t.Fatalf("NewSpec: %v", err)
	}
	ts.SetTargets([]string{"agent-ghost", "agent-exists"})
	if err := store.UpsertSpec(context.Background(), ts); err != nil {
		t.Fatalf("UpsertSpec: %v", err)
	}

	real, err := model.NewAgentFrom(model.AgentParams{ID: "agent-exists", Name: "n"})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}
	_ = store.UpsertAgent(context.Background(), real)

	err = svc.Deploy(context.Background(), "sp-1", nil)
	if err == nil {
		t.Fatal("Deploy must fail when a target agent is missing")
	}
	var unknown *UnknownTargetsError
	if !errors.As(err, &unknown) {
		t.Fatalf("expected UnknownTargetsError, got %T: %v", err, err)
	}
	if len(unknown.Agents) != 1 || unknown.Agents[0] != "agent-ghost" {
		t.Errorf("unknown.Agents = %v, want [agent-ghost]", unknown.Agents)
	}

	rs := listRollouts(t, store, "sp-1")
	if len(rs) != 0 {
		t.Errorf("no rollouts should exist after rejected deploy, got %d", len(rs))
	}
}

func TestDeployAndDeleteAreSerialisedPerSpec(t *testing.T) {
	svc, store := mkService(t)
	mkSpec(t, svc, store, "sp-1", []string{"agent-a"})
	_ = svc.Deploy(context.Background(), "sp-1", nil)

	r, _ := store.GetRollout(context.Background(), model.RolloutID("sp-1", "agent-a"))
	r.MarkSynced(1)
	_ = store.UpsertRollout(context.Background(), r)

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); _ = svc.Deploy(context.Background(), "sp-1", nil) }()
		go func() { defer wg.Done(); _ = svc.Delete(context.Background(), "sp-1") }()
	}
	wg.Wait()

	// One delete removed the spec and its rollouts, and no deploy after it
	// finds the spec to write a rollout for.
	if _, err := store.GetSpec(context.Background(), "sp-1"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("spec after concurrent Deploy+Delete: %v, want it gone", err)
	}
	if rs := listRollouts(t, store, "sp-1"); len(rs) != 0 {
		t.Errorf("after concurrent Deploy+Delete, the deleted spec has %d rollouts", len(rs))
	}
}

func TestUpsertRejectsStaleVersion(t *testing.T) {
	svc, store := mkService(t)
	ts := mkSpec(t, svc, store, "sp-1", nil)

	first := ts.Clone()
	first.SetName("first-save")
	if _, err := svc.Upsert(context.Background(), first, 1); err != nil {
		t.Fatalf("first Upsert: %v", err)
	}
	afterFirst, _ := store.GetSpec(context.Background(), "sp-1")
	if afterFirst.Version() != 2 {
		t.Fatalf("version after first save: got %d, want 2", afterFirst.Version())
	}

	stale := ts.Clone()
	stale.SetName("stale-save")
	_, err := svc.Upsert(context.Background(), stale, 1)
	if err == nil {
		t.Fatal("stale Upsert must fail")
	}
	var conflict *ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("expected ConflictError, got %T: %v", err, err)
	}
	if conflict.Expected != 1 || conflict.Actual != 2 {
		t.Errorf("ConflictError: got (expected=%d, actual=%d), want (1, 2)",
			conflict.Expected, conflict.Actual)
	}

	final, _ := store.GetSpec(context.Background(), "sp-1")
	if final.Name() != "first-save" {
		t.Errorf("stale write leaked through: stored name is %q, want first-save", final.Name())
	}
	if final.Version() != 2 {
		t.Errorf("stale write bumped version: got %d, want 2", final.Version())
	}
}

func TestUpsertRejectsTombstonedSpec(t *testing.T) {
	svc, store := mkService(t)
	ts := mkSpec(t, svc, store, "sp-1", []string{"agent-a"})

	ts.SetDeletionRequested(true)
	if err := store.UpsertSpec(context.Background(), ts); err != nil {
		t.Fatalf("seed: %v", err)
	}

	mutated := ts.Clone()
	mutated.SetName("trying to resurrect")
	if _, err := svc.Upsert(context.Background(), mutated, 0); err == nil {
		t.Fatal("Upsert on tombstoned spec must return an error")
	}

	stored, _ := store.GetSpec(context.Background(), "sp-1")
	if stored.Name() != "n-sp-1" {
		t.Errorf("tombstoned spec name changed: got %q, want %q", stored.Name(), "n-sp-1")
	}
}

// mkTokenFixture stores a spec that targets the agents labelled env=prod and
// one such agent, agent-a, with a compatible runner.
func mkTokenFixture(t *testing.T) (*Service, *inmemory.Store, *model.Spec) {
	t.Helper()
	svc, store := mkService(t)
	ts := mkSpec(t, svc, store, "sp-token", nil)
	ts.SetTargetLabels(map[string]string{"env": "prod"})
	if _, err := svc.Upsert(context.Background(), ts, ts.Version()); err != nil {
		t.Fatal(err)
	}
	addMatchingAgent(t, store, "agent-a")
	return svc, store, ts
}

// addMatchingAgent stores an agent labelled env=prod whose runner "sub" runs
// the fixture's Container workload.
func addMatchingAgent(t *testing.T, store *inmemory.Store, id string) {
	t.Helper()
	a, err := model.NewAgent(id, "name-"+id)
	if err != nil {
		t.Fatal(err)
	}
	a.LabelAdd("env", "prod")
	a.SetCapabilities([]model.RunnerCapability{{Name: "sub", Workloads: []model.GroupVersionKind{{Group: "solti.io", Version: "v1", Kind: "Container", SchemaFingerprint: testFingerprint(t)}}}})
	if err = store.UpsertAgent(context.Background(), a); err != nil {
		t.Fatal(err)
	}
}

// changeAgent stores agent id after change edits it.
func changeAgent(t *testing.T, store *inmemory.Store, id string, change func(*model.Agent)) {
	t.Helper()
	a, err := store.GetAgent(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	change(a)
	if err = store.UpsertAgent(context.Background(), a); err != nil {
		t.Fatal(err)
	}
}

func previewToken(t *testing.T, svc *Service, specID string) string {
	t.Helper()
	plan, err := svc.PreviewPlacement(context.Background(), specID)
	if err != nil {
		t.Fatal(err)
	}
	return plan.Token
}

func TestPlanTokenIgnoresObservationTimes(t *testing.T) {
	_, store, ts := mkTokenFixture(t)
	ctx := context.Background()
	now := time.Now()
	changeAgent(t, store, "agent-a", func(a *model.Agent) {
		a.SetStatus(enum.AgentStatusActive)
		a.SetLastSeenAt(now)
		a.SetStaleAt(now.Add(30 * time.Second))
	})
	before, _, err := loadPlacement(ctx, store, ts, now)
	if err != nil {
		t.Fatal(err)
	}

	// A later heartbeat, after the agent went overdue and inactive, observed an hour later.
	changeAgent(t, store, "agent-a", func(a *model.Agent) {
		a.SetStatus(enum.AgentStatusInactive)
		a.SetLastSeenAt(now.Add(time.Minute))
		a.SetStaleAt(now.Add(90 * time.Second))
		a.SetUptimeSeconds(3600)
	})
	after, _, err := loadPlacement(ctx, store, ts, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}

	b, a := before.Targets[0], after.Targets[0]
	if before.CheckedAt.Equal(after.CheckedAt) || b.LastSeenAt.Equal(a.LastSeenAt) || b.HeartbeatDueAt.Equal(a.HeartbeatDueAt) ||
		b.HeartbeatFreshness == a.HeartbeatFreshness || b.Status == a.Status {
		t.Fatalf("fixture did not move the observations: %+v / %+v", b, a)
	}
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(before.Token) {
		t.Fatalf("token %q is not 16 bytes of lowercase hex", before.Token)
	}
	if after.Token != before.Token {
		t.Fatalf("observations changed the token: %s → %s", before.Token, after.Token)
	}
}

// A rollout's sync state may move between a preview and Deploy. The action of
// a target with a rollout stays "update" whatever its sync state, so a change of
// that state never asks for a new review.
func TestPlanTokenIgnoresSyncProgress(t *testing.T) {
	svc, store, ts := mkTokenFixture(t)
	ctx := context.Background()
	if err := svc.Deploy(ctx, ts.ID(), nil); err != nil {
		t.Fatal(err)
	}
	pending := previewToken(t, svc, ts.ID())
	for _, progress := range []func(*model.Rollout){
		func(r *model.Rollout) { r.MarkSynced(ts.Generation()) },
		func(r *model.Rollout) { r.MarkFailed("agent unreachable") },
		func(r *model.Rollout) { r.MarkPending(ts.Generation()) },
	} {
		r, _ := store.GetRollout(ctx, model.RolloutID(ts.ID(), "agent-a"))
		progress(r)
		if err := store.UpsertRollout(ctx, r); err != nil {
			t.Fatal(err)
		}
		if got := previewToken(t, svc, ts.ID()); got != pending {
			t.Fatalf("rollout at status %s changed the token", r.Status())
		}
	}
}

// The rollout of an agent that left the plan may be deleted between a preview
// and Deploy, as deleting the agent deletes it. Only targets enter the token, so
// that deletion never asks for a new review.
func TestPlanTokenIgnoresRemovedNonTargetRollout(t *testing.T) {
	svc, store, ts := mkTokenFixture(t)
	ctx := context.Background()
	addMatchingAgent(t, store, "agent-c")
	if err := svc.Deploy(ctx, ts.ID(), nil); err != nil {
		t.Fatal(err)
	}
	changeAgent(t, store, "agent-c", func(a *model.Agent) { a.LabelAdd("env", "dev") })
	r, err := store.GetRollout(ctx, model.RolloutID(ts.ID(), "agent-c"))
	if err != nil {
		t.Fatalf("fixture: agent-c rollout: %v", err)
	}

	token := previewToken(t, svc, ts.ID())
	if err = store.DeleteRollout(ctx, r.ID()); err != nil {
		t.Fatal(err)
	}
	if got := previewToken(t, svc, ts.ID()); got != token {
		t.Fatalf("a removed non-target rollout changed the token: %s → %s", token, got)
	}
	if err = svc.Deploy(ctx, ts.ID(), []string{token}); err != nil {
		t.Fatalf("Deploy after a removed non-target rollout: %v", err)
	}
}

func TestPlanTokenChangesWithTargets(t *testing.T) {
	svc, store, ts := mkTokenFixture(t)
	first := previewToken(t, svc, ts.ID())

	addMatchingAgent(t, store, "agent-b")
	joined := previewToken(t, svc, ts.ID())
	if joined == first {
		t.Fatal("a matching agent joined without changing the token")
	}

	// A rename bumps the version only: generation stays, so it alone cannot tell.
	ts.SetName("renamed")
	if _, err := svc.Upsert(context.Background(), ts, ts.Version()); err != nil {
		t.Fatal(err)
	}
	if ts.Generation() != 1 {
		t.Fatalf("fixture: rename bumped generation to %d", ts.Generation())
	}
	if edited := previewToken(t, svc, ts.ID()); edited == joined {
		t.Fatal("a spec edit did not change the token")
	}
}

// wasmOnly is runner inventory that cannot run the fixture's Container workload.
var wasmOnly = []model.RunnerCapability{{Name: "wasm", Workloads: []model.GroupVersionKind{{Group: "solti.io", Version: "v1", Kind: "Wasm"}}}}

// addMissingTarget adds an explicit target that is no registered agent.
func addMissingTarget(t *testing.T, svc *Service, _ *inmemory.Store, ts *model.Spec) {
	t.Helper()
	ts.SetTargets([]string{"agent-x"})
	if _, err := svc.Upsert(context.Background(), ts, ts.Version()); err != nil {
		t.Fatal(err)
	}
}

// Each change moves one input of the token and leaves the others alone, so only
// that input can change the token.
func TestPlanTokenCoversEveryInput(t *testing.T) {
	for _, tc := range []struct {
		name           string
		before, change func(t *testing.T, svc *Service, store *inmemory.Store, ts *model.Spec)
	}{
		{name: "another agent matches instead", change: func(t *testing.T, _ *Service, store *inmemory.Store, _ *model.Spec) {
			changeAgent(t, store, "agent-a", func(a *model.Agent) { a.LabelAdd("env", "dev") })
			addMatchingAgent(t, store, "agent-b")
		}},
		{name: "the agent advertises another first runner", change: func(t *testing.T, _ *Service, store *inmemory.Store, _ *model.Spec) {
			changeAgent(t, store, "agent-a", func(a *model.Agent) {
				a.SetCapabilities(append([]model.RunnerCapability{{Name: "first", Workloads: a.Capabilities()[0].Workloads}}, a.Capabilities()...))
			})
		}},
		{name: "another deploy created the rollout", change: func(t *testing.T, svc *Service, _ *inmemory.Store, ts *model.Spec) {
			if err := svc.Deploy(context.Background(), ts.ID(), nil); err != nil {
				t.Fatal(err)
			}
		}},
		// Missing and then registered without a compatible runner: only Exists moves.
		{name: "a missing target registers", before: addMissingTarget, change: func(t *testing.T, _ *Service, store *inmemory.Store, _ *model.Spec) {
			a, err := model.NewAgent("agent-x", "name-agent-x")
			if err != nil {
				t.Fatal(err)
			}
			a.SetCapabilities(wasmOnly)
			if err = store.UpsertAgent(context.Background(), a); err != nil {
				t.Fatal(err)
			}
		}},
		// No inventory, then a runner for the workload: only Eligible moves.
		{name: "a target starts supporting the workload", before: func(t *testing.T, _ *Service, store *inmemory.Store, _ *model.Spec) {
			changeAgent(t, store, "agent-a", func(a *model.Agent) { a.SetCapabilities(nil) })
		}, change: func(t *testing.T, _ *Service, store *inmemory.Store, _ *model.Spec) {
			changeAgent(t, store, "agent-a", func(a *model.Agent) {
				a.SetCapabilities([]model.RunnerCapability{containerRunner("runner", testFingerprint(t))})
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, store, ts := mkTokenFixture(t)
			if tc.before != nil {
				tc.before(t, svc, store, ts)
			}
			before := previewToken(t, svc, ts.ID())
			tc.change(t, svc, store, ts)
			if after := previewToken(t, svc, ts.ID()); after == before {
				t.Fatalf("token stayed %s", before)
			}
		})
	}

	t.Run("another spec with the same plan", func(t *testing.T) {
		svc, store, ts := mkTokenFixture(t)
		twin := mkSpec(t, svc, store, "sp-twin", nil)
		twin.SetTargetLabels(ts.TargetLabels())
		if _, err := svc.Upsert(context.Background(), twin, twin.Version()); err != nil {
			t.Fatal(err)
		}
		if previewToken(t, svc, twin.ID()) == previewToken(t, svc, ts.ID()) {
			t.Fatal("two specs share a token")
		}
	})
}

func TestDeployRefusesChangedPlacement(t *testing.T) {
	for _, tc := range []struct {
		name           string
		before, change func(t *testing.T, svc *Service, store *inmemory.Store, ts *model.Spec)
	}{
		{name: "a matching agent joins", change: func(t *testing.T, _ *Service, store *inmemory.Store, _ *model.Spec) {
			addMatchingAgent(t, store, "agent-b")
		}},
		{name: "the spec is edited", change: func(t *testing.T, svc *Service, _ *inmemory.Store, ts *model.Spec) {
			ts.SetTimeoutMs(60_000)
			if _, err := svc.Upsert(context.Background(), ts, ts.Version()); err != nil {
				t.Fatal(err)
			}
		}},
		// The preview showed the deployment blocked by a missing target.
		{name: "a missing target registers", before: addMissingTarget, change: func(t *testing.T, _ *Service, store *inmemory.Store, _ *model.Spec) {
			a, err := model.NewAgent("agent-x", "name-agent-x")
			if err != nil {
				t.Fatal(err)
			}
			if err = store.UpsertAgent(context.Background(), a); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, store, ts := mkTokenFixture(t)
			ctx := context.Background()
			// agent-a already runs the spec, so a refused Deploy also must not queue its update.
			if err := svc.Deploy(ctx, ts.ID(), nil); err != nil {
				t.Fatal(err)
			}
			r, _ := store.GetRollout(ctx, model.RolloutID(ts.ID(), "agent-a"))
			r.MarkSynced(ts.Generation())
			if err := store.UpsertRollout(ctx, r); err != nil {
				t.Fatal(err)
			}
			synced, _ := store.GetRollout(ctx, r.ID())
			if tc.before != nil {
				tc.before(t, svc, store, ts)
			}

			token := previewToken(t, svc, ts.ID())
			tc.change(t, svc, store, ts)
			if err := svc.Deploy(ctx, ts.ID(), []string{token}); !errors.Is(err, ErrPlacementChanged) {
				t.Fatalf("Deploy of a changed placement: %v, want ErrPlacementChanged", err)
			}

			rs := listRollouts(t, store, ts.ID())
			if len(rs) != 1 {
				t.Fatalf("refused deploy created rollouts: %d rows", len(rs))
			}
			if rs[0].Status() != enum.SyncStatusSynced || !rs[0].UpdatedAt().Equal(synced.UpdatedAt()) {
				t.Fatalf("refused deploy changed the existing rollout: status %s", rs[0].Status())
			}
		})
	}
}

func TestDeployAcceptsUnchangedPlacement(t *testing.T) {
	svc, store, ts := mkTokenFixture(t)
	ctx := context.Background()
	// One plan with every action: agent-a runs an older generation (update),
	// agent-b is new (install) and agent-c left the selector but keeps its
	// rollout (uninstall).
	addMatchingAgent(t, store, "agent-c")
	if err := svc.Deploy(ctx, ts.ID(), nil); err != nil {
		t.Fatal(err)
	}
	r, _ := store.GetRollout(ctx, model.RolloutID(ts.ID(), "agent-a"))
	r.MarkSynced(ts.Generation())
	if err := store.UpsertRollout(ctx, r); err != nil {
		t.Fatal(err)
	}
	ts.SetTimeoutMs(60_000)
	if _, err := svc.Upsert(ctx, ts, ts.Version()); err != nil {
		t.Fatal(err)
	}
	changeAgent(t, store, "agent-c", func(a *model.Agent) { a.LabelAdd("env", "dev") })
	addMatchingAgent(t, store, "agent-b")

	token := previewToken(t, svc, ts.ID())
	// A heartbeat between preview and Deploy changes no decision.
	changeAgent(t, store, "agent-a", func(a *model.Agent) {
		a.SetStatus(enum.AgentStatusInactive)
		a.SetLastSeenAt(time.Now())
		a.SetStaleAt(time.Now().Add(-time.Second))
	})
	if err := svc.Deploy(ctx, ts.ID(), []string{token}); err != nil {
		t.Fatalf("Deploy of the previewed placement: %v", err)
	}

	// agent-a is updated, agent-b installed and agent-c's rollout deleted.
	rs := listRollouts(t, store, ts.ID())
	if len(rs) != 2 {
		t.Fatalf("got %d rollouts, want agent-a and agent-b", len(rs))
	}
	for _, r := range rs {
		if (r.AgentID() != "agent-a" && r.AgentID() != "agent-b") || r.Status() != enum.SyncStatusPending || r.DesiredGeneration() != ts.Generation() {
			t.Errorf("%s: status %s gen %d, want agent-a or agent-b pending gen %d",
				r.AgentID(), r.Status(), r.DesiredGeneration(), ts.Generation())
		}
	}
}

func listRollouts(t *testing.T, store *inmemory.Store, specID string) []*model.Rollout {
	t.Helper()
	res, err := store.ListRollouts(
		context.Background(),
		inmemory.NewRolloutFilter().BySpecID(specID),
		storage.ListOptions{Limit: storage.MaxListLimit},
	)
	if err != nil {
		t.Fatalf("ListRollouts: %v", err)
	}
	out := make([]*model.Rollout, 0, len(res.Items))
	for _, r := range res.Items {
		if r != nil {
			out = append(out, r)
		}
	}
	return out
}

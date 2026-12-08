package desired

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/soltiHQ/control-plane/api/gen/solti/agent/v1"
	taskv1 "github.com/soltiHQ/control-plane/api/gen/solti/task/v1"
	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/domain/wire"
	"github.com/soltiHQ/control-plane/internal/service/spec"
	"github.com/soltiHQ/control-plane/internal/storage"
	"github.com/soltiHQ/control-plane/internal/storage/inmemory"
)

const testAgent = "agent-1"

var (
	// testFingerprint is the schema the fixture's specs and runner share.
	testFingerprint = strings.Repeat("a", 64)
	// otherFingerprint is a schema the fixture's specs do not have.
	otherFingerprint = strings.Repeat("b", 64)
)

// fixture is a store with its store meta and one agent, labelled env=prod,
// whose runner takes the fixture's workload, with the spec and desired-state
// services over it. The agent's row starts at revision 0.
type fixture struct {
	store   *inmemory.Store
	specs   *spec.Service
	desired *Service
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	store := inmemory.New()
	if _, err := storage.EnsureStoreMeta(ctx, store, time.Now()); err != nil {
		t.Fatal(err)
	}
	a, err := model.NewAgent(testAgent, testAgent)
	if err != nil {
		t.Fatal(err)
	}
	a.LabelAdd("env", "prod")
	a.SetCapabilities([]model.RunnerCapability{containerRunner(testFingerprint)})
	if err := store.UpsertAgent(ctx, a); err != nil {
		t.Fatal(err)
	}
	return &fixture{store: store, specs: spec.New(store, zerolog.Nop()), desired: New(store, zerolog.Nop())}
}

func containerRunner(fingerprint string) model.RunnerCapability {
	return model.RunnerCapability{Name: "runner", Workloads: []model.GroupVersionKind{{Group: "solti.io", Version: "v1", Kind: "Container", SchemaFingerprint: fingerprint}}}
}

// spec stores a spec that selects the agents labelled env=prod.
func (f *fixture) spec(t *testing.T, id string) *model.Spec {
	t.Helper()
	ts, err := model.NewSpec(id, "Spec "+id, "slot-"+id)
	if err != nil {
		t.Fatal(err)
	}
	ts.SetTargetLabels(map[string]string{"env": "prod"})
	ts.SetWorkload(model.Workload{APIVersion: "solti.io/v1", Kind: "Container", SchemaFingerprint: testFingerprint, Body: map[string]any{"image": "busybox"}})
	if err := f.store.UpsertSpec(context.Background(), ts); err != nil {
		t.Fatal(err)
	}
	return ts
}

func (f *fixture) deploy(t *testing.T, specID string) {
	t.Helper()
	if err := f.specs.Deploy(context.Background(), specID, nil); err != nil {
		t.Fatalf("Deploy %s: %v", specID, err)
	}
}

func (f *fixture) read(t *testing.T) *State {
	t.Helper()
	st, err := f.desired.Read(context.Background(), testAgent)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	return st
}

func (f *fixture) agent(t *testing.T) *model.Agent {
	t.Helper()
	a, err := f.store.GetAgent(context.Background(), testAgent)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func (f *fixture) metaRevision(t *testing.T) uint64 {
	t.Helper()
	meta, err := f.store.GetStoreMeta(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return meta.Revision()
}

func sameTasks(a, b []*agentv1.DesiredTask) bool {
	return slices.EqualFunc(a, b, func(x, y *agentv1.DesiredTask) bool { return proto.Equal(x, y) })
}

// A spec edit and a change of the agent's labels reach the agent only through
// a deploy: until one, Read returns the deployed set at the same revision.
func TestEditWithoutDeployDoesNotChangeDesired(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	ts := f.spec(t, "spec-1")
	f.deploy(t, ts.ID())
	before := f.read(t)
	if len(before.Tasks) != 1 {
		t.Fatalf("fixture: %d desired tasks after the deploy, want 1", len(before.Tasks))
	}

	ts.SetTimeoutMs(60_000)
	if _, err := f.specs.Upsert(ctx, ts, 0); err != nil {
		t.Fatal(err)
	}
	if stored, _ := f.store.GetSpec(ctx, ts.ID()); stored.Generation() != 2 {
		t.Fatalf("fixture: the edit left generation %d, want 2", stored.Generation())
	}
	a := f.agent(t)
	a.LabelAdd("env", "dev")
	if err := f.store.UpsertAgent(ctx, a); err != nil {
		t.Fatal(err)
	}

	after := f.read(t)
	if after.Revision != before.Revision || !sameTasks(after.Tasks, before.Tasks) {
		t.Fatalf("without a deploy the desired state moved from revision %d to %d (tasks equal: %v)",
			before.Revision, after.Revision, sameTasks(after.Tasks, before.Tasks))
	}
}

// A task that became incompatible after its deploy, as the agent's runner now
// publishes another schema, stays in the desired set.
func TestIncompatibleAfterDeployStaysInSet(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	ts := f.spec(t, "spec-1")
	f.deploy(t, ts.ID())
	before := f.read(t)

	a := f.agent(t)
	a.SetCapabilities([]model.RunnerCapability{containerRunner(otherFingerprint)})
	if err := f.store.UpsertAgent(ctx, a); err != nil {
		t.Fatal(err)
	}
	plan, err := f.specs.PreviewPlacement(ctx, ts.ID())
	if err != nil {
		t.Fatal(err)
	}
	if plan.DeployAllowed {
		t.Fatal("fixture: the placement still finds the agent compatible")
	}

	after := f.read(t)
	if len(after.Tasks) != 1 || after.Revision != before.Revision || !sameTasks(after.Tasks, before.Tasks) {
		t.Fatalf("after the schema change Read has %d tasks at revision %d, want the deployed task at %d", len(after.Tasks), after.Revision, before.Revision)
	}
}

// Every deploy of a new spec gives the agent one more task and one more
// revision, in one transaction: a Read that runs alongside the deploys returns
// as many tasks as the revision it returns, sorted by name. A Read whose every
// attempt saw the revision move is refused with ErrInconsistent.
func TestReadIsConsistentUnderConcurrentDeploy(t *testing.T) {
	const deploys = 100
	ctx := context.Background()
	f := newFixture(t)
	ids := make([]string, deploys)
	for i := range ids {
		ids[i] = f.spec(t, fmt.Sprintf("spec-%03d", i)).ID()
	}

	var (
		done     = make(chan struct{})
		readers  sync.WaitGroup
		mu       sync.Mutex
		failures []string
	)
	for range 4 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-done:
					return
				default:
				}
				st, err := f.desired.Read(ctx, testAgent)
				if errors.Is(err, ErrInconsistent) {
					continue
				}
				mu.Lock()
				switch {
				case err != nil:
					failures = append(failures, err.Error())
				case uint64(len(st.Tasks)) != st.Revision:
					failures = append(failures, fmt.Sprintf("%d tasks at revision %d", len(st.Tasks), st.Revision))
				}
				mu.Unlock()
			}
		}()
	}
	var deployers sync.WaitGroup
	for _, id := range ids {
		deployers.Add(1)
		go func() {
			defer deployers.Done()
			if err := f.specs.Deploy(ctx, id, nil); err != nil {
				mu.Lock()
				failures = append(failures, fmt.Sprintf("Deploy %s: %v", id, err))
				mu.Unlock()
			}
		}()
	}
	deployers.Wait()
	close(done)
	readers.Wait()
	if len(failures) > 0 {
		t.Fatalf("%d inconsistent results, the first: %s", len(failures), failures[0])
	}

	st := f.read(t)
	if st.Revision != deploys || len(st.Tasks) != deploys {
		t.Fatalf("after the deploys: %d tasks at revision %d, want %d at %d", len(st.Tasks), st.Revision, deploys, deploys)
	}
	if !slices.IsSortedFunc(st.Tasks, func(a, b *agentv1.DesiredTask) int {
		return strings.Compare(a.GetManifest().GetMetadata().GetName(), b.GetManifest().GetMetadata().GetName())
	}) {
		t.Fatal("the desired tasks are not sorted by name")
	}
}

// churningAgents is a store whose agent row reads at revision n on the n-th
// read, up to churn reads, and at churn after them.
type churningAgents struct {
	storage.Storage
	reads, churn uint64
}

func (s *churningAgents) GetAgent(ctx context.Context, id string) (*model.Agent, error) {
	a, err := s.Storage.GetAgent(ctx, id)
	if err != nil {
		return nil, err
	}
	s.reads++
	a.SetRevision(min(s.reads, s.churn))
	return a, nil
}

// Read reads the agent before and after its rollouts and tries again when the
// revision moved in between, two reads of the agent per attempt: it gives up
// after five attempts.
func TestReadGivesUpAfterFiveInconsistentAttempts(t *testing.T) {
	f := newFixture(t)

	moved := &churningAgents{Storage: f.store, churn: 10}
	if _, err := New(moved, zerolog.Nop()).Read(context.Background(), testAgent); !errors.Is(err, ErrInconsistent) || !errors.Is(err, storage.ErrUnavailable) {
		t.Fatalf("Read of a revision that moved on every attempt: %v, want ErrInconsistent, an ErrUnavailable", err)
	}
	if moved.reads != 10 {
		t.Fatalf("Read read the agent %d times, want 10", moved.reads)
	}

	settled := &churningAgents{Storage: f.store, churn: 8}
	st, err := New(settled, zerolog.Nop()).Read(context.Background(), testAgent)
	if err != nil || st.Revision != 8 {
		t.Fatalf("Read of a revision that settled before the fifth attempt: %+v, %v, want revision 8", st, err)
	}
}

// storeWithoutMeta is an in-memory store whose leader has yet to create its
// store meta, with the agent testAgent and its rollout of spec-1, which holds a
// manifest.
func storeWithoutMeta(t *testing.T) *inmemory.Store {
	t.Helper()
	ctx := context.Background()
	store := inmemory.New()
	a, err := model.NewAgent(testAgent, testAgent)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertAgent(ctx, a); err != nil {
		t.Fatal(err)
	}
	r, err := model.NewRollout("spec-1", testAgent, 1)
	if err != nil {
		t.Fatal(err)
	}
	r.SetManifest(&taskv1.TaskManifest{Metadata: &taskv1.TaskManifestMeta{Name: wire.TaskNameForSpec("spec-1")}})
	if err := store.UpsertRollout(ctx, r); err != nil {
		t.Fatal(err)
	}
	return store
}

// Read of an agent without a row is storage.ErrNotFound. Read of a store
// without its store meta is storage.ErrNoStoreMeta, an ErrUnavailable, and not
// ErrNotFound.
func TestReadWithoutAgentOrStoreMeta(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	if _, err := f.desired.Read(ctx, "agent-unknown"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Read of an unknown agent: %v, want ErrNotFound", err)
	}

	_, err := New(storeWithoutMeta(t), zerolog.Nop()).Read(ctx, testAgent)
	if !errors.Is(err, storage.ErrNoStoreMeta) || !errors.Is(err, storage.ErrUnavailable) || errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Read without a store meta: %v, want ErrNoStoreMeta, an ErrUnavailable and no ErrNotFound", err)
	}
}

// Until the store has its store meta, CancelTask of a managed task and
// PurgeOrphans are refused with storage.ErrNoStoreMeta, an ErrUnavailable, and
// change nothing; an unknown agent or task is storage.ErrNotFound still.
func TestCancelAndPurgeWithoutStoreMetaAreUnavailable(t *testing.T) {
	ctx := context.Background()
	store := storeWithoutMeta(t)
	svc := New(store, zerolog.Nop())

	for name, err := range map[string]error{
		"CancelTask":   svc.CancelTask(ctx, testAgent, wire.TaskNameForSpec("spec-1")),
		"PurgeOrphans": svc.PurgeOrphans(ctx, testAgent),
	} {
		if !errors.Is(err, storage.ErrNoStoreMeta) || !errors.Is(err, storage.ErrUnavailable) || errors.Is(err, storage.ErrNotFound) {
			t.Errorf("%s without a store meta: %v, want ErrNoStoreMeta, an ErrUnavailable and no ErrNotFound", name, err)
		}
	}
	for name, err := range map[string]error{
		"CancelTask of an unknown task":    svc.CancelTask(ctx, testAgent, "unmanaged-task"),
		"CancelTask of an unknown agent":   svc.CancelTask(ctx, "agent-unknown", wire.TaskNameForSpec("spec-1")),
		"PurgeOrphans of an unknown agent": svc.PurgeOrphans(ctx, "agent-unknown"),
	} {
		if !errors.Is(err, storage.ErrNotFound) {
			t.Errorf("%s: %v, want ErrNotFound", name, err)
		}
	}

	a, err := store.GetAgent(ctx, testAgent)
	if err != nil {
		t.Fatal(err)
	}
	r, err := store.GetRollout(ctx, model.RolloutID("spec-1", testAgent))
	if err != nil {
		t.Fatal(err)
	}
	if a.PurgeOrphans() || a.Revision() != 0 || r.CancelEpoch() != 0 || r.Revision() != 0 {
		t.Fatalf("the refused calls changed the state: purge %v, agent revision %d, cancel epoch %d, rollout revision %d",
			a.PurgeOrphans(), a.Revision(), r.CancelEpoch(), r.Revision())
	}
}

// CancelTask raises the cancel epoch of the agent's rollout of the task and
// issues the agent the next revision, which the rollout records. A task without
// a deployed manifest of the agent is not found and changes nothing.
func TestCancelBumpsEpochAndRevision(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	ts := f.spec(t, "spec-1")
	f.deploy(t, ts.ID())
	before := f.read(t)
	name := wire.TaskNameForSpec(ts.ID())

	for epoch := uint64(1); epoch <= 2; epoch++ {
		revision := f.metaRevision(t)
		if err := f.desired.CancelTask(ctx, testAgent, name); err != nil {
			t.Fatalf("CancelTask: %v", err)
		}
		st := f.read(t)
		if st.Revision != revision+1 || f.metaRevision(t) != revision+1 {
			t.Fatalf("cancel %d: revision %d, store revision %d, want both %d", epoch, st.Revision, f.metaRevision(t), revision+1)
		}
		if len(st.Tasks) != 1 || st.Tasks[0].GetCancelEpoch() != epoch || !proto.Equal(st.Tasks[0].GetManifest(), before.Tasks[0].GetManifest()) {
			t.Fatalf("cancel %d: desired tasks %v, want the deployed manifest at cancel epoch %d", epoch, st.Tasks, epoch)
		}
		r, err := f.store.GetRollout(ctx, model.RolloutID(ts.ID(), testAgent))
		if err != nil {
			t.Fatal(err)
		}
		if r.CancelEpoch() != epoch || r.Revision() != st.Revision {
			t.Fatalf("cancel %d: the rollout has epoch %d at revision %d, want %d at %d", epoch, r.CancelEpoch(), r.Revision(), epoch, st.Revision)
		}
	}

	// A rollout without a manifest, as one written before deploys stored
	// manifests, is not part of the desired state.
	old, err := model.NewRollout("spec-old", testAgent, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertRollout(ctx, old); err != nil {
		t.Fatal(err)
	}
	revision := f.metaRevision(t)
	for _, tc := range []struct{ agent, task string }{
		{testAgent, "unmanaged-task"},
		{testAgent, wire.TaskNameForSpec("spec-old")},
		{"agent-unknown", name},
	} {
		if err := f.desired.CancelTask(ctx, tc.agent, tc.task); !errors.Is(err, storage.ErrNotFound) {
			t.Errorf("CancelTask(%s, %s): %v, want ErrNotFound", tc.agent, tc.task, err)
		}
	}
	if got := f.metaRevision(t); got != revision {
		t.Fatalf("refused cancels moved the store revision from %d to %d", revision, got)
	}
	if st := f.read(t); len(st.Tasks) != 1 {
		t.Fatalf("Read lists %d tasks, want the one with a manifest", len(st.Tasks))
	}
}

// PurgeOrphans asks the agent to delete the tasks of other stores and issues
// it the next revision. An unknown agent is not found.
func TestPurgeOrphansSetsFlag(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	before := f.read(t)
	if before.PurgeOrphans {
		t.Fatal("fixture: the agent already asks for a purge")
	}

	if err := f.desired.PurgeOrphans(ctx, testAgent); err != nil {
		t.Fatalf("PurgeOrphans: %v", err)
	}
	after := f.read(t)
	if !after.PurgeOrphans || after.Revision != before.Revision+1 || !f.agent(t).PurgeOrphans() {
		t.Fatalf("after PurgeOrphans: purge %v at revision %d, row purge %v, want a purge at %d",
			after.PurgeOrphans, after.Revision, f.agent(t).PurgeOrphans(), before.Revision+1)
	}

	revision := f.metaRevision(t)
	if err := f.desired.PurgeOrphans(ctx, "agent-unknown"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("PurgeOrphans of an unknown agent: %v, want ErrNotFound", err)
	}
	if got := f.metaRevision(t); got != revision {
		t.Fatalf("a refused purge moved the store revision from %d to %d", revision, got)
	}
}

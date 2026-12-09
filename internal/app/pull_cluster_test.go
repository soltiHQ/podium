package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	hraft "github.com/hashicorp/raft"
	"github.com/rs/zerolog"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	grpcstatus "google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/soltiHQ/control-plane/api/gen/solti/agent/v1"
	raftv1 "github.com/soltiHQ/control-plane/api/gen/solti/raft/v1"
	taskv1 "github.com/soltiHQ/control-plane/api/gen/solti/task/v1"
	"github.com/soltiHQ/control-plane/domain/enum"
	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/domain/wire"
	"github.com/soltiHQ/control-plane/internal/service/spec"
	"github.com/soltiHQ/control-plane/internal/storage"
	"github.com/soltiHQ/control-plane/internal/storage/snapshot"
	"github.com/soltiHQ/control-plane/internal/storage/sqlstore"
	"github.com/soltiHQ/control-plane/internal/storage/sqlstore/pgtest"
	"github.com/soltiHQ/control-plane/migrations"
)

// The checks of agent pull across nodes: the upgrade of the state an earlier
// podium wrote, raft's from its snapshot and the database's from schema 2, and
// polls, deploys and agents' writes that cross a follower and a leader.

// pullFingerprint is the schema fingerprint of the workload of the specs these
// tests deploy, which the runner of capablePoll declares.
const pullFingerprint = "5c1f0e2d3b4a59687766554433221100ffeeddccbbaa99887766554433221100"

// legacyCreated is the creation time of the entities an earlier podium wrote.
var legacyCreated = time.Unix(1_700_000_000, 0)

// capablePoll is agentPoll with a runner of the workload of pullSpec, which a
// deploy needs of its targets.
func capablePoll(id, storeID string, revision uint64) *agentv1.PollRequest {
	p := agentPoll(id, storeID, revision)
	p.Capabilities = &agentv1.AgentCapabilities{Runners: []*agentv1.RunnerCapability{{
		Name:      "runner",
		Workloads: []*agentv1.WorkloadType{{ApiVersion: "solti.io/v1", Kind: "Container", SchemaFingerprint: pullFingerprint}},
	}}}
	return p
}

// pullSpec is the spec id at generation, which targets the agents targets.
func pullSpec(t *testing.T, id string, generation int, targets ...string) *model.Spec {
	t.Helper()
	ts, err := model.NewSpec(id, "Spec "+id, "slot-"+id)
	if err != nil {
		t.Fatal(err)
	}
	ts.SetWorkload(model.Workload{APIVersion: "solti.io/v1", Kind: "Container", SchemaFingerprint: pullFingerprint, Body: map[string]any{"image": "busybox"}})
	ts.SetTargets(targets)
	ts.SetVersion(generation)
	ts.SetGeneration(generation)
	ts.SetCreatedAt(legacyCreated)
	return ts
}

// deployOn saves the spec id, which targets agents, through store, a leader's,
// deploys it, and returns the name of its task.
func deployOn(t *testing.T, store storage.Storage, id string, agents ...string) string {
	t.Helper()
	ctx := context.Background()
	if err := store.UpsertSpec(ctx, pullSpec(t, id, 1, agents...)); err != nil {
		t.Fatal(err)
	}
	if err := spec.New(store, zerolog.Nop()).Deploy(ctx, id, nil); err != nil {
		t.Fatalf("Deploy %s: %v", id, err)
	}
	return wire.TaskNameForSpec(id)
}

// pollAnswer is what a poll answered.
type pollAnswer struct {
	resp *agentv1.PollResponse
	err  error
}

// waitingPoll starts a poll of the agent id through client, which applied the
// store and the revision of first, and returns the channel of its answer once
// the poll has waited half a second.
func waitingPoll(t *testing.T, client agentv1.AgentServiceClient, id string, first *agentv1.PollResponse) <-chan pollAnswer {
	t.Helper()
	answered := make(chan pollAnswer, 1)
	go func() {
		resp, err := client.Poll(asAgent(context.Background(), id), capablePoll(id, first.GetStoreId(), first.GetRevision()))
		answered <- pollAnswer{resp, err}
	}()
	select {
	case a := <-answered:
		t.Fatalf("the poll of %s answered before any change: %v, %v", id, a.resp, a.err)
	case <-time.After(500 * time.Millisecond):
	}
	return answered
}

// deployedThrough fails the test unless the waiting poll answered gets, within
// 10 s, the desired state of one task, name, labelled with the store of first,
// at a revision above first's.
func deployedThrough(t *testing.T, answered <-chan pollAnswer, first *agentv1.PollResponse, name string) {
	t.Helper()
	var a pollAnswer
	select {
	case a = <-answered:
	case <-time.After(10 * time.Second):
		t.Fatal("the waiting poll did not answer within 10s of the deploy")
	}
	if a.err != nil {
		t.Fatalf("the waiting poll: %v", a.err)
	}
	tasks := a.resp.GetDesired().GetTasks()
	if a.resp.GetStoreId() != first.GetStoreId() || a.resp.GetRevision() <= first.GetRevision() || len(tasks) != 1 {
		t.Fatalf("the waiting poll answered %v, want one task of store %s at a revision above %d", a.resp, first.GetStoreId(), first.GetRevision())
	}
	meta := tasks[0].GetManifest().GetMetadata()
	if meta.GetName() != name || meta.GetLabels()[model.ManagedByLabel] != model.ManagedByValue(first.GetStoreId()) {
		t.Fatalf("the waiting poll's task is %s labelled %v, want %s of store %s", meta.GetName(), meta.GetLabels(), name, first.GetStoreId())
	}
}

// unavailableWithRetry fails the test unless err is Unavailable with a
// RetryInfo of two seconds.
func unavailableWithRetry(t *testing.T, what string, err error) {
	t.Helper()
	st := grpcstatus.Convert(err)
	if st.Code() != codes.Unavailable {
		t.Fatalf("%s: %v, want Unavailable", what, err)
	}
	for _, detail := range st.Details() {
		if info, ok := detail.(*errdetails.RetryInfo); ok && info.GetRetryDelay().AsDuration() == 2*time.Second {
			return
		}
	}
	t.Fatalf("%s: %v, want a RetryInfo of 2s", what, err)
}

// clientFrom dials the agents' gRPC listener at addr from the loopback IP
// source, in plaintext, and closes the connection when the test ends: the
// client of a host that is not a member, unlike agentClient's, which the
// kernel gives 127.0.0.1, the first member's host.
func clientFrom(t *testing.T, source, addr string) agentv1.AgentServiceClient {
	t.Helper()
	dialer := &net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(source)}}
	conn, err := grpc.NewClient("passthrough:///"+addr, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, target string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp", target)
		}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return agentv1.NewAgentServiceClient(conn)
}

// termsDone is how many leadership terms of n its bootstrap runner finished
// the work of: the store meta, the upgrade and the seed.
func termsDone(t *testing.T, n *clusterNode) int {
	t.Helper()
	return len(n.logged(t, map[string]any{"runner": "bootstrap", "message": termTaskDone}))
}

// legacyField appends field num of value to b, as protobuf encodes it: a
// string or a nested message as length-delimited, a uint64 as a varint.
func legacyField(b []byte, num protowire.Number, value any) []byte {
	switch v := value.(type) {
	case string:
		b = protowire.AppendTag(b, num, protowire.BytesType)
		return protowire.AppendString(b, v)
	case []byte:
		b = protowire.AppendTag(b, num, protowire.BytesType)
		return protowire.AppendBytes(b, v)
	case uint64:
		b = protowire.AppendTag(b, num, protowire.VarintType)
		return protowire.AppendVarint(b, v)
	}
	panic(fmt.Sprintf("legacyField: a %T", value))
}

// marshalled is m in protobuf.
func marshalled(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// legacySnapshot is the raft snapshot of an earlier podium, in version 4: the
// agent agent-1 with the endpoint its push path dialled and its stored
// credential, for the token asAgent sends; the spec spec-1 at generation 1; and
// the rollout of spec-1 on agent-1, synced at generation 1, with the push
// path's task ID and intent, and no manifest. It holds no store identity.
func legacySnapshot(t *testing.T) []byte {
	t.Helper()
	a, err := model.NewAgent("agent-1", "Agent agent-1")
	if err != nil {
		t.Fatal(err)
	}
	a.SetCreatedAt(legacyCreated)
	cred, err := model.NewStoredAgentCredential("agent-1", "token-agent-1")
	if err != nil {
		t.Fatal(err)
	}
	specMsg, err := wire.SpecToProto(pullSpec(t, "spec-1", 1, "agent-1"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := model.NewRollout("spec-1", "agent-1", 1)
	if err != nil {
		t.Fatal(err)
	}
	r.RestoreState(enum.SyncStatusSynced, 1, "", legacyCreated)
	r.SetCreatedAt(legacyCreated)
	r.SetUpdatedAt(legacyCreated)

	agent := marshalled(t, wire.AgentToProto(a))
	agent = legacyField(agent, 3, "agent-1.example.net:50051") // endpoint
	agent = legacyField(agent, 4, "grpc")                      // endpoint_type
	rollout := marshalled(t, wire.RolloutToProto(r))
	rollout = legacyField(rollout, 4, "task-spec-1") // actual_task_id
	rollout = legacyField(rollout, 10, uint64(1))    // intent: install

	var data []byte
	data = legacyField(data, 1, marshalled(t, &raftv1.SnapshotHeader{Magic: snapshot.Magic, Version: 4}))
	data = legacyField(data, 2, agent)
	data = legacyField(data, 8, marshalled(t, specMsg))
	data = legacyField(data, 9, rollout)
	data = legacyField(data, 10, marshalled(t, wire.AgentCredentialToProto(cred)))
	return data
}

// writeLegacySnapshot leaves data in dataDir, the empty data directory of a
// raft node, as the snapshot at index 10 of term 1 whose configuration holds
// servers: what the node finds at its first start of this version.
func writeLegacySnapshot(t *testing.T, dataDir string, servers []hraft.Server, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dataDir, "snapshots"), 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := hraft.NewFileSnapshotStore(dataDir, 2, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	// The snapshot's metadata lists the servers as legacy peers too, which a
	// transport encodes: any transport's encoding is the address.
	_, peers := hraft.NewInmemTransport("")
	defer func() { _ = peers.Close() }()
	sink, err := store.Create(hraft.SnapshotVersionMax, 10, 1, hraft.Configuration{Servers: servers}, 1, peers)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sink.Write(data); err != nil {
		_ = sink.Cancel()
		t.Fatal(err)
	}
	if err := sink.Close(); err != nil {
		t.Fatal(err)
	}
}

// heldUntil is a hook of the leader-only work (withLeaderWork) that holds the
// work of each term until gate closes, or the term ends first.
func heldUntil(gate <-chan struct{}) func(func(context.Context) error) func(context.Context) error {
	return func(work func(context.Context) error) func(context.Context) error {
		return func(ctx context.Context) error {
			select {
			case <-gate:
				return work(ctx)
			case <-ctx.Done():
				return nil
			}
		}
	}
}

// Three raft nodes start on the data directories of an earlier podium, each
// holding its version-4 snapshot, which has no store identity. While the work
// of the leader's first term is held, the agent's polls answer Unavailable with
// a RetryInfo of two seconds, on the leader and through a follower, never with
// an empty store ID, and no node holds a store identity. Once the work runs,
// the leader creates the identity once: every node holds the same one and the
// synced rollout pending with the manifest the upgrade gave it, and the agent's
// poll gets the identity with that manifest, at the revision the upgrade
// issued. The next leader, once the first stops and
// its own term's work is done, holds the identity as it was, created at the
// same time, and the upgrade it ran again issued no revision.
func TestRestoreV4SetsStoreIdentityOnce(t *testing.T) {
	data := legacySnapshot(t)
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	nodes := startWholeNodes(t, loopbackIPs(t, 3), 3, func(nodes []*clusterNode) {
		servers := make([]hraft.Server, 0, len(nodes))
		for _, n := range nodes {
			servers = append(servers, hraft.Server{Suffrage: hraft.Voter, ID: hraft.ServerID(n.id), Address: hraft.ServerAddress(n.cfg.Cluster.Raft.BindAddr)})
		}
		for _, n := range nodes {
			writeLegacySnapshot(t, n.cfg.Cluster.Raft.DataDir, servers, data)
			n.opts = append(n.opts, withLeaderWork(heldUntil(gate)))
		}
	}, "n1", "n2", "n3")
	leader, followers := readyNodes(t, nodes)
	ctx := context.Background()

	for _, via := range []*clusterNode{leader, followers[0]} {
		resp, err := agentClient(t, via.cfg.GRPC.Addr).Poll(asAgent(ctx, "agent-1"), agentPoll("agent-1", "", 0))
		if err == nil {
			t.Fatalf("a poll through %s before the store identity answered %v, want Unavailable", via.id, resp)
		}
		unavailableWithRetry(t, "a poll through "+via.id+" before the store identity", err)
		if msg := grpcstatus.Convert(err).Message(); !strings.Contains(msg, "store identity not created yet") {
			t.Fatalf("a poll through %s before the store identity: %q, want it to say the identity is not created yet", via.id, msg)
		}
	}
	for _, n := range nodes {
		if _, err := n.app.store.GetStoreMeta(ctx); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("%s holds a store meta before the first term's work: %v", n.id, err)
		}
	}

	release()
	var first *clusterNode
	waitFor(t, 10*time.Second, "the work of the first term", func() bool {
		for _, n := range nodes {
			if termsDone(t, n) > 0 {
				first = n
				return true
			}
		}
		return false
	})
	meta, err := first.app.store.GetStoreMeta(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(meta.ID()) != 32 || meta.Revision() != 1 {
		t.Fatalf("store meta %q at revision %d after the first term, want 32 hex characters at revision 1, the upgrade's", meta.ID(), meta.Revision())
	}
	nodesHold(t, nodes, "the store identity "+meta.ID()+" and the upgraded rollout, pending at revision 1", func(s storage.Storage) bool {
		m, err := s.GetStoreMeta(ctx)
		if err != nil || m.ID() != meta.ID() || !m.CreatedAt().Equal(meta.CreatedAt()) {
			return false
		}
		r, err := s.GetRollout(ctx, model.RolloutID("spec-1", "agent-1"))
		return err == nil && r.Manifest() != nil && r.Status() == enum.SyncStatusPending && r.DesiredGeneration() == 1 && r.Revision() == meta.Revision()
	})
	resp, err := agentClient(t, followers[0].cfg.GRPC.Addr).Poll(asAgent(ctx, "agent-1"), agentPoll("agent-1", "", 0))
	if err != nil {
		t.Fatalf("a poll through %s after the first term: %v", followers[0].id, err)
	}
	tasks := resp.GetDesired().GetTasks()
	if resp.GetStoreId() != meta.ID() || resp.GetRevision() != meta.Revision() || len(tasks) != 1 ||
		tasks[0].GetManifest().GetMetadata().GetName() != wire.TaskNameForSpec("spec-1") {
		t.Fatalf("a poll after the first term answered %v, want the task of spec-1 from store %s at revision %d", resp, meta.ID(), meta.Revision())
	}

	var rest []*clusterNode
	done := map[*clusterNode]int{}
	for _, n := range nodes {
		if n != first {
			rest = append(rest, n)
			done[n] = termsDone(t, n)
		}
	}
	first.stop()
	next, _ := readyNodes(t, rest)
	waitFor(t, 10*time.Second, "the work of "+next.id+"'s term", func() bool { return termsDone(t, next) > done[next] })
	for _, n := range rest {
		m, err := n.app.store.GetStoreMeta(ctx)
		if err != nil || m.ID() != meta.ID() || !m.CreatedAt().Equal(meta.CreatedAt()) || m.Revision() != meta.Revision() {
			t.Fatalf("%s holds store meta %v (%v) after the next term, want %s created at %v at revision %d", n.id, m, err, meta.ID(), meta.CreatedAt(), meta.Revision())
		}
	}
}

// schema2Columns are the columns of the tables of schema 2 that hold the
// entities, in the order schema2Row takes their values: the ID, the creation
// time, the columns the lookups read, and the body.
var schema2Columns = map[string]string{
	"podium_agents":            "id, created_at, status, stale_at, body",
	"podium_agent_credentials": "id, created_at, body",
	"podium_users":             "id, created_at, subject, body",
	"podium_roles":             "id, created_at, name, body",
	"podium_credentials":       "id, created_at, user_id, auth, body",
	"podium_verifiers":         "id, created_at, credential_id, body",
	"podium_sessions":          "id, created_at, user_id, body",
	"podium_specs":             "id, created_at, body",
	"podium_rollouts":          "id, created_at, spec_id, agent_id, status, body",
}

// schema2Row inserts into table the row of values, in the order of
// schema2Columns: a string binds as bytea, as podium binds them.
func schema2Row(t *testing.T, db *sql.DB, table string, values ...any) {
	t.Helper()
	marks := make([]string, len(values))
	for i, v := range values {
		marks[i] = fmt.Sprintf("$%d", i+1)
		if s, ok := v.(string); ok {
			values[i] = []byte(s)
		}
	}
	exec(t, db, "INSERT INTO "+table+" ("+schema2Columns[table]+") VALUES ("+strings.Join(marks, ", ")+")", values...)
}

// keptAs fails the test unless got, which a read returned with err, encodes as
// want does.
func keptAs[T any, M proto.Message](t *testing.T, what string, got T, err error, encode func(T) M, want T) {
	t.Helper()
	if err != nil {
		t.Errorf("%s after the upgrade: %v", what, err)
		return
	}
	if g, w := encode(got), encode(want); !proto.Equal(g, w) {
		t.Errorf("%s after the upgrade: %v, want %v", what, g, w)
	}
}

// schema2Body is the body podium on schema 2 wrote for an entity whose body is
// body now: the fields the two messages share encode alike, and push adds the
// fields of the push path, which schema 2's messages had and the schema now
// reserves.
func schema2Body(t *testing.T, body []byte, err error, push map[string]any) []byte {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var fields map[string]any
	if err := dec.Decode(&fields); err != nil {
		t.Fatal(err)
	}
	maps.Copy(fields, push)
	out, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A database written by podium on schema 2, before agent pull, moves to schema
// 3 and to agent pull: a replica of this version migrates it at its start, and
// its first leadership term creates the store identity and runs the upgrade.
// The user, the role, the credential and its verifier, the session, the specs
// that remain and the agent's credential are as written, and the agent keeps
// its row without the endpoint. The rollout synced at its spec's generation
// holds the spec's manifest, pending at that generation, at the revision its
// agent took; the rollout of a spec edited since fails with the hint to
// deploy; the spec soft-deleted before the upgrade is gone with its rollout.
func TestPostgres0002To0003KeepsData(t *testing.T) {
	databaseURL := pgtest.NewDatabase(t)
	db := pgtest.Open(t, databaseURL)
	ctx := context.Background()
	for _, name := range []string{"0001_init.sql", "0002_workload_schemas.sql"} {
		body, err := fs.ReadFile(migrations.Postgres(), name)
		if err != nil {
			t.Fatal(err)
		}
		exec(t, db, string(body))
	}
	at := legacyCreated.UnixNano()

	role, err := model.NewRole("role-ops", "Ops")
	if err != nil {
		t.Fatal(err)
	}
	if err := role.PermissionAdd(enum.AgentsGet); err != nil {
		t.Fatal(err)
	}
	u, err := model.NewUser("user-alice", "alice")
	if err != nil {
		t.Fatal(err)
	}
	u.SetRoleIDs([]string{role.ID()})
	cred, err := model.NewCredential("cred-alice", u.ID(), enum.Password)
	if err != nil {
		t.Fatal(err)
	}
	ver, err := model.NewVerifier("ver-alice", cred.ID(), enum.Password)
	if err != nil {
		t.Fatal(err)
	}
	if err := ver.DataSet("hash", "$2a$04$schema2"); err != nil {
		t.Fatal(err)
	}
	sess, err := model.NewSession("session-alice", u.ID(), cred.ID(), enum.Password, []byte("refresh-hash"), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	a, err := model.NewAgent("agent-1", "Agent agent-1")
	if err != nil {
		t.Fatal(err)
	}
	a.SetCapabilities([]model.RunnerCapability{{Name: "runner", Workloads: []model.GroupVersionKind{{Group: "solti.io", Version: "v1", Kind: "Container", SchemaFingerprint: pullFingerprint}}}})
	agentCred, err := model.NewStoredAgentCredential("agent-1", "token-agent-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range []interface{ SetCreatedAt(time.Time) }{role, u, cred, ver, sess, a, agentCred} {
		e.SetCreatedAt(legacyCreated)
	}
	deployed, edited, deleted := pullSpec(t, "spec-deployed", 2, "agent-1"), pullSpec(t, "spec-edited", 3, "agent-1"), pullSpec(t, "spec-deleted", 1, "agent-1")
	deleted.SetDeletionRequested(true)

	body, err := snapshot.MarshalRoleJSON(role)
	schema2Row(t, db, "podium_roles", role.ID(), at, role.Name(), schema2Body(t, body, err, nil))
	body, err = snapshot.MarshalUserJSON(u)
	schema2Row(t, db, "podium_users", u.ID(), at, u.Subject(), schema2Body(t, body, err, nil))
	body, err = snapshot.MarshalCredentialJSON(cred)
	schema2Row(t, db, "podium_credentials", cred.ID(), at, u.ID(), string(enum.Password), schema2Body(t, body, err, nil))
	body, err = snapshot.MarshalVerifierJSON(ver)
	schema2Row(t, db, "podium_verifiers", ver.ID(), at, cred.ID(), schema2Body(t, body, err, nil))
	body, err = snapshot.MarshalSessionJSON(sess)
	schema2Row(t, db, "podium_sessions", sess.ID(), at, u.ID(), schema2Body(t, body, err, nil))
	body, err = snapshot.MarshalAgentJSON(a)
	schema2Row(t, db, "podium_agents", a.ID(), at, int16(a.Status()), int64(0), schema2Body(t, body, err, map[string]any{
		"endpoint": "agent-1.example.net:50051", "endpointType": "grpc", "apiVersion": 1, "heartbeatIntervalNs": "30000000000",
	}))
	body, err = snapshot.MarshalAgentCredentialJSON(agentCred)
	schema2Row(t, db, "podium_agent_credentials", agentCred.ID(), at, schema2Body(t, body, err, nil))
	for _, ts := range []*model.Spec{deployed, edited, deleted} {
		body, err = snapshot.MarshalSpecJSON(ts)
		schema2Row(t, db, "podium_specs", ts.ID(), at, schema2Body(t, body, err, nil))
	}
	for _, tc := range []struct {
		spec    *model.Spec
		desired int
		intent  int
	}{{deployed, 2, 0}, {edited, 2, 0}, {deleted, 1, 3}} {
		r, err := model.NewRollout(tc.spec.ID(), a.ID(), tc.desired)
		if err != nil {
			t.Fatal(err)
		}
		r.RestoreState(enum.SyncStatusSynced, tc.desired, "", legacyCreated)
		r.SetCreatedAt(legacyCreated)
		r.SetUpdatedAt(legacyCreated)
		body, err = snapshot.MarshalRolloutJSON(r)
		schema2Row(t, db, "podium_rollouts", r.ID(), at, r.SpecID(), r.AgentID(), int16(r.Status()), schema2Body(t, body, err, map[string]any{
			"actualTaskId": "task-" + r.SpecID(), "attempts": 1, "intent": tc.intent, "lastPushedAtNs": fmt.Sprint(at),
		}))
	}

	n := databaseNodes(t, databaseURL, "127.0.0.1")[0]
	n.start(t)
	waitFor(t, 20*time.Second, "the work of the first leadership term", func() bool { return termsDone(t, n) > 0 })
	if v, err := sqlstore.SchemaVersion(ctx, db); err != nil || v != 3 {
		t.Fatalf("schema version %d (%v) after the start, want 3", v, err)
	}
	store := n.app.store

	gotRole, err := store.GetRole(ctx, role.ID())
	keptAs(t, "the role", gotRole, err, wire.RoleToProto, role)
	gotUser, err := store.GetUser(ctx, u.ID())
	keptAs(t, "the user", gotUser, err, wire.UserToProto, u)
	gotCred, err := store.GetCredential(ctx, cred.ID())
	keptAs(t, "the credential", gotCred, err, wire.CredentialToProto, cred)
	gotVer, err := store.GetVerifierByCredential(ctx, cred.ID())
	keptAs(t, "the verifier", gotVer, err, wire.VerifierToProto, ver)
	gotSess, err := store.GetSession(ctx, sess.ID())
	keptAs(t, "the session", gotSess, err, wire.SessionToProto, sess)
	gotAgentCred, err := store.GetAgentCredential(ctx, a.ID())
	keptAs(t, "the agent's credential", gotAgentCred, err, wire.AgentCredentialToProto, agentCred)
	for _, ts := range []*model.Spec{deployed, edited} {
		got, err := store.GetSpec(ctx, ts.ID())
		keptAs(t, "the spec "+ts.ID(), got, err, func(s *model.Spec) *raftv1.SpecMsg {
			m, err := wire.SpecToProto(s)
			if err != nil {
				t.Fatal(err)
			}
			return m
		}, ts)
	}

	meta, err := store.GetStoreMeta(ctx)
	if err != nil {
		t.Fatal(err)
	}
	row, err := store.GetAgent(ctx, a.ID())
	if err != nil {
		t.Fatal(err)
	}
	if row.Name() != a.Name() || !row.CreatedAt().Equal(legacyCreated) || row.Revision() == 0 || row.Revision() != meta.Revision() {
		t.Errorf("the agent after the upgrade: %q created at %v at revision %d, want %q created at %v at the store's revision %d",
			row.Name(), row.CreatedAt(), row.Revision(), a.Name(), legacyCreated, meta.Revision())
	}
	r, err := store.GetRollout(ctx, model.RolloutID(deployed.ID(), a.ID()))
	if err != nil {
		t.Fatal(err)
	}
	stored, err := store.GetSpec(ctx, deployed.ID())
	if err != nil {
		t.Fatal(err)
	}
	want, err := wire.SpecManifest(stored, meta.ID())
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(r.Manifest(), want) || r.Revision() != row.Revision() || r.Status() != enum.SyncStatusPending || r.DesiredGeneration() != stored.Generation() {
		t.Errorf("the deployed rollout after the upgrade: %s at generation %d, revision %d, with manifest %v; want pending at %d, revision %d, with %v",
			r.Status(), r.DesiredGeneration(), r.Revision(), r.Manifest(), stored.Generation(), row.Revision(), want)
	}
	r, err = store.GetRollout(ctx, model.RolloutID(edited.ID(), a.ID()))
	if err != nil {
		t.Fatal(err)
	}
	if r.Manifest() != nil || r.Status() != enum.SyncStatusFailed || r.Error() != "deployed before the agent pull upgrade with undeployed edits; deploy the spec to resume" {
		t.Errorf("the rollout of the edited spec after the upgrade: %s %q with manifest %v, want failed with the hint to deploy and no manifest", r.Status(), r.Error(), r.Manifest())
	}
	if _, err := store.GetSpec(ctx, deleted.ID()); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("the spec soft-deleted before the upgrade: %v, want it deleted", err)
	}
	if _, err := store.GetRollout(ctx, model.RolloutID(deleted.ID(), a.ID())); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("the rollout of the spec soft-deleted before the upgrade: %v, want it deleted", err)
	}
}

// Three raft nodes. An agent's poll waits on a follower when the leader stops.
// The poll goes on waiting there, and once the others elected a new leader, a
// deploy through it reaches the agent through that very poll: the task of the
// spec, labelled with the store identity, which the failover kept, at a later
// revision.
func TestRaftLeaderKillDuringPoll(t *testing.T) {
	nodes := startWholeNodes(t, loopbackIPs(t, 3), 3, nil, "n1", "n2", "n3")
	leader, followers := readyNodes(t, nodes)
	ctx := context.Background()
	waitFor(t, 10*time.Second, "the leader's store meta", func() bool {
		_, err := leader.app.store.GetStoreMeta(ctx)
		return err == nil
	})
	via := followers[0]
	client := agentClient(t, via.cfg.GRPC.Addr)
	first := registeredWith(t, client, capablePoll("agent-1", "", 0))
	answered := waitingPoll(t, client, "agent-1", first)

	leader.stop()
	next, _ := readyNodes(t, followers)
	t.Logf("%s stopped while the poll waited on %s; %s leads", leader.id, via.id, next.id)
	name := deployOn(t, next.app.store, "spec-1", "agent-1")
	deployedThrough(t, answered, first, name)
}

// Two replicas of the database mode. An agent's poll waits on the follower,
// and a deploy on the leader reaches the agent through that poll: the task of
// the spec, labelled with the store identity, at a later revision.
func TestDatabaseTwoReplicasPollFollowerDeployLeader(t *testing.T) {
	leader, follower := pollNodes(t, "database")
	client := agentClient(t, follower.cfg.GRPC.Addr)
	first := registeredWith(t, client, capablePoll("agent-1", "", 0))
	answered := waitingPoll(t, client, "agent-1", first)
	name := deployOn(t, leader.app.store, "spec-1", "agent-1")
	deployedThrough(t, answered, first, name)
}

// A report and a log upload of an authenticated agent without a row, sent to a
// follower, come back as the leader answered them: Unavailable, with the hint
// to poll again and its RetryInfo of two seconds. The leader served both and
// answered Unavailable, the follower forwarded both, and no row was written.
func TestUnregisteredAgentWritesThroughFollower(t *testing.T) {
	for _, mode := range []string{"raft", "database"} {
		t.Run(mode, func(t *testing.T) {
			leader, follower := pollNodes(t, mode)
			ctx := context.Background()
			meta, err := leader.app.store.GetStoreMeta(ctx)
			if err != nil {
				t.Fatal(err)
			}
			client := agentClient(t, follower.cfg.GRPC.Addr)
			report := &agentv1.ReportRequest{
				AgentId: "agent-1", StoreId: meta.ID(), AppliedRevision: 1,
				Tasks: []*agentv1.TaskReport{{Name: "task-1", Uid: "uid-1", Generation: 1}},
			}
			line := &agentv1.LogRecord{TaskName: "task-1", TaskUid: "uid-1", Kind: &agentv1.LogRecord_Chunk{Chunk: &taskv1.OutputChunk{
				Generation: 1, Attempt: 1, Stream: taskv1.OutputStreamKind_OUTPUT_STREAM_KIND_STDOUT, Line: []byte("hello"),
			}}}
			_, reportErr := client.Report(asAgent(ctx, "agent-1"), report)
			_, uploadErr := client.UploadLogs(asAgent(ctx, "agent-1"), &agentv1.UploadLogsRequest{AgentId: "agent-1", Records: []*agentv1.LogRecord{line}})
			for what, err := range map[string]error{"Report": reportErr, "UploadLogs": uploadErr} {
				unavailableWithRetry(t, what+" through "+follower.id, err)
				if msg := grpcstatus.Convert(err).Message(); msg != "agent not registered: poll again" {
					t.Fatalf("%s through %s: %q, want the leader's hint to poll again", what, follower.id, msg)
				}
				served := leader.logged(t, map[string]any{"message": "grpc request", "method": "/solti.agent.v1.AgentService/" + what, "code": codes.Unavailable.String()})
				if len(served) != 1 {
					t.Fatalf("the leader logged %d %s calls it answered Unavailable, want 1", len(served), what)
				}
			}
			if v, ok := series(scrapeOps(t, follower.app.ops.Addr()), `podium_forwarded_writes_total{server="grpc"}`); !ok || v != 2 {
				t.Fatalf("%s's forwarded gRPC writes: %v, %v; want 2", follower.id, v, ok)
			}
			if _, err := leader.app.store.GetAgent(ctx, "agent-1"); !errors.Is(err, storage.ErrNotFound) {
				t.Fatalf("a refused write wrote the agent's row: %v", err)
			}
		})
	}
}

// A store ID that is neither empty nor 32 lowercase hex characters is refused
// on every path. A report with one that reaches a follower is forwarded, and
// the leader answers it InvalidArgument, which the follower passes on: the
// leader's row of the agent keeps the store it applied. A poll with one is
// refused by the follower itself, which sends the leader no heartbeat for it.
func TestMalformedStoreIDsThroughFollowerAreInvalid(t *testing.T) {
	for _, mode := range []string{"raft", "database"} {
		t.Run(mode, func(t *testing.T) {
			leader, follower := pollNodes(t, mode)
			ctx := context.Background()
			client := agentClient(t, follower.cfg.GRPC.Addr)
			resp := registered(t, client, "agent-1")
			polls := len(grpcCalls(t, leader, "Poll"))
			malformed := strings.Repeat("e", 33)

			_, err := client.Report(asAgent(ctx, "agent-1"), &agentv1.ReportRequest{
				AgentId: "agent-1", StoreId: malformed, AppliedRevision: resp.GetRevision(),
				Tasks: []*agentv1.TaskReport{{Name: "task-1", Uid: "uid-1", Generation: 1}},
			})
			if grpcstatus.Code(err) != codes.InvalidArgument || !strings.Contains(grpcstatus.Convert(err).Message(), "store id") {
				t.Fatalf("a report of a malformed store ID through %s: %v, want the leader's InvalidArgument", follower.id, err)
			}
			if served := leader.logged(t, map[string]any{"message": "grpc request", "method": "/solti.agent.v1.AgentService/Report", "code": codes.InvalidArgument.String()}); len(served) != 1 {
				t.Fatalf("the leader answered %d reports InvalidArgument, want the forwarded one", len(served))
			}
			row, err := leader.app.store.GetAgent(ctx, "agent-1")
			if err != nil || row.AppliedStoreID() != "" {
				t.Fatalf("the leader's row of the agent: %v; applied store of %d bytes, want none", err, len(row.AppliedStoreID()))
			}
			if tasks, err := leader.app.store.ListAgentTasks(ctx, "agent-1"); err != nil || len(tasks) != 0 {
				t.Fatalf("the refused report stored %d tasks, %v; want none", len(tasks), err)
			}

			_, err = client.Poll(asAgent(ctx, "agent-1"), agentPoll("agent-1", malformed, resp.GetRevision()))
			if grpcstatus.Code(err) != codes.InvalidArgument || !strings.Contains(grpcstatus.Convert(err).Message(), "store id") {
				t.Fatalf("a poll of a malformed store ID through %s: %v, want InvalidArgument", follower.id, err)
			}
			if got := len(grpcCalls(t, leader, "Poll")); got != polls {
				t.Fatalf("the leader served %d polls, %d before the refused one; want no heartbeat of it", got, polls)
			}
		})
	}
}

// A full report of 10 MiB, as of hundreds of tasks whose errors run to 32 KiB,
// is stored by a raft cluster whether it reaches the leader or a follower,
// which forwards it: the agents' listeners, the forward and the raft entry that
// carries the report take it, and every node holds its tasks.
func TestRaftStoresLargeFullReport(t *testing.T) {
	nodes := startWholeNodes(t, loopbackIPs(t, 3), 3, nil, "n1", "n2", "n3")
	leader, followers := readyNodes(t, nodes)
	ctx := context.Background()
	for _, via := range []*clusterNode{leader, followers[0]} {
		id := "agent-via-" + via.id
		client := agentClient(t, via.cfg.GRPC.Addr)
		report, failure := largeFullReport(id, registered(t, client, id))
		if _, err := client.Report(asAgent(ctx, id), report); err != nil {
			t.Fatalf("a full report of 10 MiB through %s: %v", via.id, err)
		}
		nodesHold(t, nodes, "the 320 tasks reported through "+via.id, func(s storage.Storage) bool {
			tasks, err := s.ListAgentTasks(ctx, id)
			return err == nil && len(tasks) == 320 && tasks[0].Status().GetError() == failure
		})
	}
}

// The leader limits the token failures of an agent ID by the IP of the client
// that sent them: through a follower, the IP that the follower, a member it
// trusts, passes in x-forwarded-for, and from any other host its own, whatever
// x-forwarded-for it sends. Five wrong tokens from one IP through the follower
// leave that IP refused, and the agent's own token from another IP through the
// same follower is served, which a limit by the follower's IP would refuse.
// Five wrong tokens sent straight to the leader by a host that names the
// agent's IP in x-forwarded-for leave that host refused, and the agent served.
func TestAgentTokenFailuresThroughFollower(t *testing.T) {
	for _, mode := range []string{"raft", "database"} {
		t.Run(mode, func(t *testing.T) {
			leader, follower := pollNodes(t, mode)
			ctx := context.Background()
			agent := clientFrom(t, "127.0.0.10", follower.cfg.GRPC.Addr)
			registeredWith(t, agent, agentPoll("agent-1", "", 0))
			wrong := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer wrong-token")
			// refusedAfterFive sends five polls of agent-1 with ctx, which carries a
			// wrong token, through client, each Unauthenticated, and then a sixth,
			// which the limit refuses.
			refusedAfterFive := func(ctx context.Context, what string, client agentv1.AgentServiceClient) {
				t.Helper()
				for i := range 5 {
					if _, err := client.Poll(ctx, agentPoll("agent-1", "", 0)); grpcstatus.Code(err) != codes.Unauthenticated {
						t.Fatalf("wrong token %d %s: %v, want Unauthenticated", i+1, what, err)
					}
				}
				if _, err := client.Poll(ctx, agentPoll("agent-1", "", 0)); grpcstatus.Code(err) != codes.ResourceExhausted {
					t.Fatalf("a sixth wrong token %s: %v, want ResourceExhausted", what, err)
				}
			}
			served := func(what string) {
				t.Helper()
				if _, err := agent.Poll(asAgent(ctx, "agent-1"), agentPoll("agent-1", "", 0)); err != nil {
					t.Fatalf("the agent's poll from its own IP through %s %s: %v, want it served", follower.id, what, err)
				}
			}

			refusedAfterFive(wrong, "from 127.0.0.11 through "+follower.id, clientFrom(t, "127.0.0.11", follower.cfg.GRPC.Addr))
			served("after the wrong tokens of 127.0.0.11")
			spoofed := metadata.AppendToOutgoingContext(wrong, "x-forwarded-for", "127.0.0.10")
			refusedAfterFive(spoofed, "from 127.0.0.12 to "+leader.id+" naming 127.0.0.10", clientFrom(t, "127.0.0.12", leader.cfg.GRPC.Addr))
			served("after the wrong tokens that 127.0.0.12 sent in 127.0.0.10's name")
		})
	}
}

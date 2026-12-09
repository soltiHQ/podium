package snapshot_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	raftv1 "github.com/soltiHQ/control-plane/api/gen/solti/raft/v1"
	taskv1 "github.com/soltiHQ/control-plane/api/gen/solti/task/v1"
	"github.com/soltiHQ/control-plane/domain/enum"
	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/domain/wire"
	"github.com/soltiHQ/control-plane/internal/storage"
	"github.com/soltiHQ/control-plane/internal/storage/inmemory"
	"github.com/soltiHQ/control-plane/internal/storage/snapshot"
	"google.golang.org/protobuf/proto"
)

func TestDeterministicEncodingAndValidation(t *testing.T) {
	a, _ := model.NewAgent("a1", "first")
	b, _ := model.NewAgent("a2", "second")
	a.LabelAdd("z", "last")
	a.LabelAdd("a", "first")
	one, err := snapshot.Marshal(inmemory.SnapshotContent{Agents: []*model.Agent{a, b}})
	if err != nil {
		t.Fatal(err)
	}
	two, err := snapshot.Marshal(inmemory.SnapshotContent{Agents: []*model.Agent{b, a}})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(one, two) {
		t.Fatal("encoding depends on entity order")
	}
	decoded, err := snapshot.Unmarshal(one)
	if err != nil || len(decoded.Agents) != 2 {
		t.Fatalf("decode: %v", err)
	}
	for _, items := range [][]*model.Agent{{nil}, {a, a}} {
		if _, err := snapshot.Marshal(inmemory.SnapshotContent{Agents: items}); err == nil {
			t.Fatal("invalid snapshot encoded")
		}
	}
}

func TestUnmarshalRejectsInvalidState(t *testing.T) {
	a, _ := model.NewAgent("a1", "first")
	cases := []struct {
		name string
		msg  *raftv1.Snapshot
	}{
		{"missing header", &raftv1.Snapshot{}},
		{"wrong magic", &raftv1.Snapshot{Header: &raftv1.SnapshotHeader{Magic: "wrong", Version: snapshot.Version}}},
		{"legacy capabilities schema", &raftv1.Snapshot{Header: &raftv1.SnapshotHeader{Magic: snapshot.Magic, Version: 1}}},
		{"future version", &raftv1.Snapshot{Header: &raftv1.SnapshotHeader{Magic: snapshot.Magic, Version: snapshot.Version + 1}}},
		{"duplicate entity", &raftv1.Snapshot{Header: &raftv1.SnapshotHeader{Magic: snapshot.Magic, Version: snapshot.Version}, Agents: []*raftv1.AgentMsg{wire.AgentToProto(a), wire.AgentToProto(a)}}},
		{"invalid entity", &raftv1.Snapshot{Header: &raftv1.SnapshotHeader{Magic: snapshot.Magic, Version: snapshot.Version}, Agents: []*raftv1.AgentMsg{{Id: "invalid"}}}},
		{"zero creation time", &raftv1.Snapshot{Header: &raftv1.SnapshotHeader{Magic: snapshot.Magic, Version: snapshot.Version}, Agents: []*raftv1.AgentMsg{{Id: "a1", Name: "first"}}}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			data, err := proto.Marshal(test.msg)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := snapshot.Unmarshal(data); err == nil {
				t.Fatal("invalid state accepted")
			}
		})
	}
	if _, err := snapshot.Unmarshal([]byte("not protobuf")); err == nil {
		t.Fatal("invalid protobuf accepted")
	}
}

func TestLegacyHeaderRejectedBeforeIncompatibleEntityDecode(t *testing.T) {
	header, err := proto.Marshal(&raftv1.SnapshotHeader{Magic: snapshot.Magic, Version: 1})
	if err != nil {
		t.Fatal(err)
	}
	// Legacy AgentMsg field18 was repeated string, now AgentCapabilities message.
	agent := protowire.AppendTag(nil, 18, protowire.BytesType)
	agent = protowire.AppendBytes(agent, []byte("echo"))
	data := protowire.AppendTag(nil, 1, protowire.BytesType)
	data = protowire.AppendBytes(data, header)
	data = protowire.AppendTag(data, 2, protowire.BytesType)
	data = protowire.AppendBytes(data, agent)
	if _, err := snapshot.Unmarshal(data); err == nil || !strings.Contains(err.Error(), "unsupported version 1") {
		t.Fatalf("legacy schema was parsed before header rejection: %v", err)
	}
}

// Snapshots are written in version 5 and read in versions 3, 4 and 5. A
// version-4 snapshot decodes with its derived credentials as they were, and a
// version-3 one with its stored credentials, but one that holds a derived
// credential, which no version-3 writer made, is refused. Versions 2, 1 and 6
// are refused with the version error.
func TestSnapshotVersions(t *testing.T) {
	derived, err := model.NewDerivedAgentCredential("agent-1", 1, []byte{1, 2, 3, 4, 5, 6, 7, 8})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := model.NewStoredAgentCredential("agent-2", "raw-token")
	if err != nil {
		t.Fatal(err)
	}
	data, err := snapshot.Marshal(inmemory.SnapshotContent{AgentCreds: []*model.AgentCredential{derived, stored}})
	if err != nil {
		t.Fatal(err)
	}
	var msg raftv1.Snapshot
	if err := proto.Unmarshal(data, &msg); err != nil {
		t.Fatal(err)
	}
	if v := msg.GetHeader().GetVersion(); v != 5 || snapshot.Version != 5 {
		t.Fatalf("a new snapshot is version %d (Version %d), want 5", v, snapshot.Version)
	}
	encode := func(change func(*raftv1.Snapshot)) []byte {
		t.Helper()
		m := proto.Clone(&msg).(*raftv1.Snapshot)
		change(m)
		out, err := proto.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, version := range []uint32{5, 4} {
		content, err := snapshot.Unmarshal(encode(func(m *raftv1.Snapshot) { m.Header.Version = version }))
		if err != nil {
			t.Fatalf("a version-%d snapshot: %v", version, err)
		}
		if len(content.AgentCreds) != 2 || !content.AgentCreds[0].Derived() || content.AgentCreds[0].Generation() != 1 ||
			content.AgentCreds[1].Derived() || content.AgentCreds[1].Token() != "raw-token" {
			t.Fatalf("a version-%d snapshot changed its credentials on the round trip", version)
		}
	}
	storedOnly := func(version uint32) func(*raftv1.Snapshot) {
		return func(m *raftv1.Snapshot) {
			m.Header.Version = version
			m.AgentCredentials = m.AgentCredentials[1:]
		}
	}
	content, err := snapshot.Unmarshal(encode(storedOnly(3)))
	if err != nil {
		t.Fatalf("a version-3 snapshot: %v", err)
	}
	if len(content.AgentCreds) != 1 || content.AgentCreds[0].Derived() || content.AgentCreds[0].Token() != "raw-token" {
		t.Fatal("a version-3 snapshot did not decode its stored credential as written")
	}

	for _, tc := range []struct {
		name string
		data []byte
		want string
	}{
		{"version 3 with a derived credential", encode(func(m *raftv1.Snapshot) { m.Header.Version = 3 }), "version 3 cannot contain derived agent credentials"},
		{"version 2", encode(storedOnly(2)), "unsupported version 2"},
		{"version 1", encode(storedOnly(1)), "unsupported version 1"},
		{"version 6", encode(storedOnly(6)), "unsupported version 6"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := snapshot.Unmarshal(tc.data); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Unmarshal: %v, want an error naming %q", err, tc.want)
			}
		})
	}
}

// v4Field appends field num of value to b: a string or a nested message as
// length-delimited, an unsigned integer as varint.
func v4Field(b []byte, num protowire.Number, value any) []byte {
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
	panic("v4Field: unsupported value")
}

// A version-4 snapshot, as an earlier Podium wrote it, carries an agent's
// endpoint, endpoint type, API version and heartbeat interval, and a rollout's
// task ID, attempts, intent and last push, which the schema now reserves. It
// restores with every other field as written, and the fields version 4 did not
// have at their zero values: an agent at revision 0, a rollout without a
// manifest.
func TestRestoreV4SnapshotWithEndpoint(t *testing.T) {
	const created, updated, seen, stale, pushed, synced = 1_000_000_000, 2_000_000_000, 3_000_000_000, 4_000_000_000, 5_000_000_000, 6_000_000_000
	var header []byte
	header = v4Field(header, 1, snapshot.Magic)
	header = v4Field(header, 2, uint64(4))

	var agent []byte
	agent = v4Field(agent, 1, "agent-1")
	agent = v4Field(agent, 2, "edge")
	agent = v4Field(agent, 3, "agent-1.example.net:50051") // endpoint
	agent = v4Field(agent, 4, "grpc")                      // endpoint_type
	agent = v4Field(agent, 5, uint64(1))                   // api_version
	agent = v4Field(agent, 6, "linux")
	agent = v4Field(agent, 7, "arm64")
	agent = v4Field(agent, 9, uint64(3600))
	agent = v4Field(agent, 10, uint64(30_000_000_000)) // heartbeat_interval_ns
	agent = v4Field(agent, 11, uint64(enum.AgentStatusInactive))
	agent = v4Field(agent, 12, uint64(created))
	agent = v4Field(agent, 13, uint64(updated))
	agent = v4Field(agent, 14, uint64(seen))
	agent = v4Field(agent, 15, uint64(stale))

	var rollout []byte
	rollout = v4Field(rollout, 1, "rid-spec-1-agent-1")
	rollout = v4Field(rollout, 2, "spec-1")
	rollout = v4Field(rollout, 3, "agent-1")
	rollout = v4Field(rollout, 4, "podium-task") // actual_task_id
	rollout = v4Field(rollout, 5, "boom")
	rollout = v4Field(rollout, 6, uint64(3))
	rollout = v4Field(rollout, 7, uint64(2))
	rollout = v4Field(rollout, 8, uint64(5)) // attempts
	rollout = v4Field(rollout, 9, uint64(enum.SyncStatusFailed))
	rollout = v4Field(rollout, 10, uint64(3)) // intent: uninstall
	rollout = v4Field(rollout, 11, uint64(created))
	rollout = v4Field(rollout, 12, uint64(updated))
	rollout = v4Field(rollout, 13, uint64(pushed)) // last_pushed_at_ns
	rollout = v4Field(rollout, 14, uint64(synced))

	var data []byte
	data = v4Field(data, 1, header)
	data = v4Field(data, 2, agent)
	data = v4Field(data, 9, rollout)

	content, err := snapshot.Unmarshal(data)
	if err != nil {
		t.Fatalf("a version-4 snapshot with an endpoint: %v", err)
	}
	store := inmemory.New()
	store.RestoreFromSnapshot(content)

	ctx := t.Context()
	a, err := store.GetAgent(ctx, "agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if a.Name() != "edge" || a.OS() != "linux" || a.Arch() != "arm64" || a.UptimeSeconds() != 3600 || a.Status() != enum.AgentStatusInactive ||
		a.CreatedAt().UnixNano() != created || a.UpdatedAt().UnixNano() != updated || a.LastSeenAt().UnixNano() != seen || a.StaleAt().UnixNano() != stale {
		t.Fatalf("agent restored as %q, %s/%s, uptime %d, status %s, times %d %d %d %d", a.Name(), a.OS(), a.Arch(), a.UptimeSeconds(), a.Status(),
			a.CreatedAt().UnixNano(), a.UpdatedAt().UnixNano(), a.LastSeenAt().UnixNano(), a.StaleAt().UnixNano())
	}
	if a.Revision() != 0 || a.AppliedRevision() != 0 || a.AppliedStoreID() != "" || !a.AppliedAt().IsZero() || a.PurgeOrphans() {
		t.Fatalf("agent restored at revision %d, applied %d of store %q at %v, purge %v; want none", a.Revision(), a.AppliedRevision(),
			a.AppliedStoreID(), a.AppliedAt(), a.PurgeOrphans())
	}
	r, err := store.GetRollout(ctx, "rid-spec-1-agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if r.SpecID() != "spec-1" || r.AgentID() != "agent-1" || r.DesiredGeneration() != 3 || r.ObservedGeneration() != 2 ||
		r.Status() != enum.SyncStatusFailed || r.Error() != "boom" || r.CreatedAt().UnixNano() != created || r.UpdatedAt().UnixNano() != updated ||
		r.LastSyncedAt().UnixNano() != synced {
		t.Fatalf("rollout restored as spec %q, agent %q, generations %d/%d, status %s, error %q, times %d %d %d",
			r.SpecID(), r.AgentID(), r.DesiredGeneration(), r.ObservedGeneration(), r.Status(), r.Error(),
			r.CreatedAt().UnixNano(), r.UpdatedAt().UnixNano(), r.LastSyncedAt().UnixNano())
	}
	if r.Manifest() != nil || r.Revision() != 0 || r.CancelEpoch() != 0 {
		t.Fatalf("rollout restored with manifest %v, revision %d, cancel epoch %d; want none", r.Manifest(), r.Revision(), r.CancelEpoch())
	}
}

// A version-5 snapshot carries the store meta in field 13, and the revisions
// of an agent and the deployed manifest of a rollout. It decodes to what was
// written, and encodes again to the same bytes. A store meta that no store
// keeps is refused: an ID that is not 32 lowercase hex characters, or no
// creation time.
func TestSnapshotV5RoundTripsStoreMeta(t *testing.T) {
	meta, err := model.RestoreStoreMeta(strings.Repeat("ab", 16), time.Unix(1000, 7), 42, 9)
	if err != nil {
		t.Fatal(err)
	}
	a, err := model.NewAgent("agent-1", "edge")
	if err != nil {
		t.Fatal(err)
	}
	a.SetCreatedAt(time.Unix(2000, 0))
	a.SetRevision(42)
	a.SetAppliedRevision(41)
	a.SetAppliedStoreID(meta.ID())
	a.SetAppliedAt(time.Unix(3000, 5))
	a.SetPurgeOrphans(true)
	r, err := model.NewRollout("spec-1", "agent-1", 3)
	if err != nil {
		t.Fatal(err)
	}
	r.SetCreatedAt(time.Unix(2000, 0))
	r.SetManifest(&taskv1.TaskManifest{
		ApiVersion: "solti.io/v1", Kind: "Task",
		Metadata: &taskv1.TaskManifestMeta{Name: "podium-spec-1", Labels: map[string]string{model.ManagedByLabel: model.ManagedByValue(meta.ID())}},
		Spec:     &taskv1.TaskSpec{Slot: "slot-a", TimeoutMs: 1000},
	})
	r.SetRevision(42)
	r.SetCancelEpoch(2)

	data, err := snapshot.Marshal(inmemory.SnapshotContent{StoreMeta: meta, Agents: []*model.Agent{a}, Rollouts: []*model.Rollout{r}})
	if err != nil {
		t.Fatal(err)
	}
	var msg raftv1.Snapshot
	if err := proto.Unmarshal(data, &msg); err != nil {
		t.Fatal(err)
	}
	if v := msg.GetHeader().GetVersion(); v != 5 {
		t.Fatalf("the snapshot is version %d, want 5", v)
	}
	if want := (&raftv1.StoreMetaMsg{Id: meta.ID(), CreatedAtNs: 1_000_000_000_007, Revision: 42, NextLogId: 9}); !proto.Equal(msg.GetStoreMeta(), want) {
		t.Fatalf("field 13 holds %v, want %v", msg.GetStoreMeta(), want)
	}

	out, err := snapshot.Unmarshal(data)
	if err != nil {
		t.Fatal(err)
	}
	got := out.StoreMeta
	if got == nil || got.ID() != meta.ID() || !got.CreatedAt().Equal(meta.CreatedAt()) || got.Revision() != 42 || got.NextLogID() != 9 {
		t.Fatalf("store meta decoded as %+v, want %+v", got, meta)
	}
	if len(out.Agents) != 1 || !proto.Equal(wire.AgentToProto(out.Agents[0]), wire.AgentToProto(a)) {
		t.Fatalf("agents decoded as %v, want %v", out.Agents, wire.AgentToProto(a))
	}
	if len(out.Rollouts) != 1 || !proto.Equal(wire.RolloutToProto(out.Rollouts[0]), wire.RolloutToProto(r)) {
		t.Fatalf("rollouts decoded as %v, want %v", out.Rollouts, wire.RolloutToProto(r))
	}
	if again, err := snapshot.Marshal(out); err != nil || !bytes.Equal(again, data) {
		t.Fatalf("the decoded snapshot encodes differently: %v", err)
	}

	for name, change := range map[string]func(*raftv1.StoreMetaMsg){
		"an ID that is not 32 lowercase hex characters": func(m *raftv1.StoreMetaMsg) { m.Id = strings.Repeat("AB", 16) },
		"no creation time": func(m *raftv1.StoreMetaMsg) { m.CreatedAtNs = 0 },
	} {
		m := proto.Clone(&msg).(*raftv1.Snapshot)
		change(m.StoreMeta)
		bad, err := proto.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := snapshot.Unmarshal(bad); err == nil {
			t.Errorf("a store meta with %s decoded", name)
		}
	}
	if _, err := snapshot.Marshal(inmemory.SnapshotContent{StoreMeta: &model.StoreMeta{}}); err == nil {
		t.Error("the zero store meta encoded")
	}
}

// A version-4 snapshot, as every podium before agent pull wrote it, holds no
// store meta: it decodes to a state without one, which the leader then creates
// (storage.EnsureStoreMeta).
func TestSnapshotV4DecodesWithoutStoreMeta(t *testing.T) {
	a, err := model.NewAgent("agent-1", "edge")
	if err != nil {
		t.Fatal(err)
	}
	a.SetCreatedAt(time.Unix(2000, 0))
	data, err := snapshot.Marshal(inmemory.SnapshotContent{Agents: []*model.Agent{a}})
	if err != nil {
		t.Fatal(err)
	}
	var msg raftv1.Snapshot
	if err := proto.Unmarshal(data, &msg); err != nil {
		t.Fatal(err)
	}
	msg.Header.Version = 4
	v4, err := proto.Marshal(&msg)
	if err != nil {
		t.Fatal(err)
	}

	content, err := snapshot.Unmarshal(v4)
	if err != nil {
		t.Fatalf("a version-4 snapshot: %v", err)
	}
	if content.StoreMeta != nil || len(content.Agents) != 1 {
		t.Fatalf("a version-4 snapshot decoded with store meta %+v and %d agents, want none and one", content.StoreMeta, len(content.Agents))
	}
	store := inmemory.New()
	store.RestoreFromSnapshot(content)
	if _, err := store.GetStoreMeta(t.Context()); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("GetStoreMeta after restoring a version-4 snapshot: %v, want ErrNotFound", err)
	}
}

// A snapshot carries the reported agent tasks in field 14, orphans included, and
// reads them back; one with a task without an agent ID, or a task listed twice,
// is refused.
func TestSnapshotRoundTripsAgentTasks(t *testing.T) {
	msg := "exit 3"
	status := &taskv1.TaskStatus{
		Phase: taskv1.TaskPhase_TASK_PHASE_FAILED, Error: &msg,
		Conditions: []*taskv1.TaskCondition{{Type: "Ready", Reason: "Crashed"}},
	}
	own, err := model.NewAgentTask("agent-1", "job", "uid-1", 4, strings.Repeat("ab", 16), status, "refused", time.Unix(3000, 5), time.Unix(2000, 0))
	if err != nil {
		t.Fatal(err)
	}
	orphan, err := model.NewAgentTask("agent-1", "old", "uid-2", 1, strings.Repeat("cd", 16), nil, "", time.Unix(3000, 6), time.Unix(2000, 1))
	if err != nil {
		t.Fatal(err)
	}
	data, err := snapshot.Marshal(inmemory.SnapshotContent{AgentTasks: []*model.AgentTask{orphan, own}})
	if err != nil {
		t.Fatal(err)
	}
	var m raftv1.Snapshot
	if err := proto.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	if len(m.GetAgentTasks()) != 2 || m.GetAgentTasks()[0].GetName() != "job" {
		t.Fatalf("field 14 holds %v, want the two tasks by ID", m.GetAgentTasks())
	}
	out, err := snapshot.Unmarshal(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.AgentTasks) != 2 || !proto.Equal(wire.AgentTaskToProto(out.AgentTasks[0]), wire.AgentTaskToProto(own)) ||
		!proto.Equal(wire.AgentTaskToProto(out.AgentTasks[1]), wire.AgentTaskToProto(orphan)) {
		t.Fatalf("agent tasks decoded as %v", out.AgentTasks)
	}
	if again, err := snapshot.Marshal(out); err != nil || !bytes.Equal(again, data) {
		t.Fatalf("the decoded snapshot encodes differently: %v", err)
	}

	if _, err := snapshot.Marshal(inmemory.SnapshotContent{AgentTasks: []*model.AgentTask{own, own}}); err == nil {
		t.Error("a snapshot with a task twice encoded")
	}
	if _, err := snapshot.Marshal(inmemory.SnapshotContent{AgentTasks: []*model.AgentTask{{}}}); err == nil {
		t.Error("the zero task encoded")
	}
	bad := proto.Clone(&m).(*raftv1.Snapshot)
	bad.AgentTasks[0].AgentId = ""
	raw, err := proto.Marshal(bad)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := snapshot.Unmarshal(raw); err == nil {
		t.Error("a task without an agent ID decoded")
	}
}

// A snapshot carries the log records in field 15, by ID, and reads them back
// with every field; one with a record without a receipt time, or two under one
// ID, is refused.
func TestSnapshotRoundTripsLogs(t *testing.T) {
	exit := int32(2)
	line, err := model.NewLogRecord(model.LogRecordParams{
		ID: 7, AgentID: "agent-1", TaskName: "job", TaskUID: "uid-1", Generation: 3, Attempt: 2, Kind: model.LogChunk,
		Stream: 2, Seq: 41, TsMs: 1_700_000_000_123, Line: []byte{0, 0xff, 'x'}, Truncated: true, ReceivedAt: time.Unix(3000, 5),
	})
	if err != nil {
		t.Fatal(err)
	}
	end, err := model.NewLogRecord(model.LogRecordParams{
		ID: 3, AgentID: "agent-1", TaskUID: "uid-1", Generation: 3, Attempt: 2, Kind: model.LogRunFinished,
		ExitCode: &exit, Skipped: 1, SkippedBytes: 9, ReceivedAt: time.Unix(3000, 6),
	})
	if err != nil {
		t.Fatal(err)
	}
	data, err := snapshot.Marshal(inmemory.SnapshotContent{Logs: []*model.LogRecord{line, end}})
	if err != nil {
		t.Fatal(err)
	}
	var m raftv1.Snapshot
	if err := proto.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	if len(m.GetLogs()) != 2 || m.GetLogs()[0].GetId() != 3 || m.GetLogs()[1].GetId() != 7 {
		t.Fatalf("field 15 holds %v, want the two records by ID", m.GetLogs())
	}
	out, err := snapshot.Unmarshal(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Logs) != 2 || !proto.Equal(wire.LogRecordToProto(out.Logs[0]), wire.LogRecordToProto(end)) ||
		!proto.Equal(wire.LogRecordToProto(out.Logs[1]), wire.LogRecordToProto(line)) {
		t.Fatalf("log records decoded as %v", out.Logs)
	}
	if again, err := snapshot.Marshal(out); err != nil || !bytes.Equal(again, data) {
		t.Fatalf("the decoded snapshot encodes differently: %v", err)
	}

	if _, err := snapshot.Marshal(inmemory.SnapshotContent{Logs: []*model.LogRecord{line, line}}); err == nil {
		t.Error("a snapshot with a record twice encoded")
	}
	if _, err := snapshot.Marshal(inmemory.SnapshotContent{Logs: []*model.LogRecord{{}}}); err == nil {
		t.Error("the zero record encoded")
	}
	bad := proto.Clone(&m).(*raftv1.Snapshot)
	bad.Logs[0].ReceivedAtNs = 0
	raw, err := proto.Marshal(bad)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := snapshot.Unmarshal(raw); err == nil {
		t.Error("a record without a receipt time decoded")
	}
}

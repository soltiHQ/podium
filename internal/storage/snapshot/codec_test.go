package snapshot_test

import (
	"bytes"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"

	raftv1 "github.com/soltiHQ/control-plane/api/gen/solti/raft/v1"
	"github.com/soltiHQ/control-plane/domain/enum"
	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/domain/wire"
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

// Snapshots are written in version 4, which carries derived agent credentials,
// and read in versions 3 and 4. A version-3 snapshot, which a previous version
// wrote, decodes with its stored credentials as they were, but one that holds a
// derived credential, which no version-3 writer made, is refused. Versions 2, 1
// and 5 are refused with the version error.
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
	if v := msg.GetHeader().GetVersion(); v != 4 || snapshot.Version != 4 {
		t.Fatalf("a new snapshot is version %d (Version %d), want 4", v, snapshot.Version)
	}
	content, err := snapshot.Unmarshal(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(content.AgentCreds) != 2 || !content.AgentCreds[0].Derived() || content.AgentCreds[0].Generation() != 1 ||
		content.AgentCreds[1].Derived() || content.AgentCreds[1].Token() != "raw-token" {
		t.Fatal("a version-4 snapshot changed its credentials on the round trip")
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
	storedOnly := func(version uint32) func(*raftv1.Snapshot) {
		return func(m *raftv1.Snapshot) {
			m.Header.Version = version
			m.AgentCredentials = m.AgentCredentials[1:]
		}
	}
	content, err = snapshot.Unmarshal(encode(storedOnly(3)))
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
		{"version 5", encode(storedOnly(5)), "unsupported version 5"},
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
// restores with those fields discarded and every other field as written.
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
	if unknown := wire.AgentToProto(a).ProtoReflect().GetUnknown(); len(unknown) != 0 {
		t.Fatalf("the restored agent carries %d bytes of reserved fields", len(unknown))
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

	// The snapshot this node writes next holds none of the reserved fields.
	again, err := snapshot.Marshal(content)
	if err != nil {
		t.Fatal(err)
	}
	var msg raftv1.Snapshot
	if err := proto.Unmarshal(again, &msg); err != nil {
		t.Fatal(err)
	}
	for _, m := range []proto.Message{msg.GetAgents()[0], msg.GetRollouts()[0]} {
		if unknown := m.ProtoReflect().GetUnknown(); len(unknown) != 0 {
			t.Fatalf("%T rewritten with %d bytes of reserved fields", m, len(unknown))
		}
	}
}

package overlay_test

import (
	"fmt"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	raftv1 "github.com/soltiHQ/control-plane/api/gen/solti/raft/v1"
	"github.com/soltiHQ/control-plane/domain/enum"
	"github.com/soltiHQ/control-plane/internal/storage/inmemory"
	"github.com/soltiHQ/control-plane/internal/storage/overlay"
)

// withVersion is a copy of a command with its version byte set to version.
func withVersion(command []byte, version byte) []byte {
	out := append([]byte(nil), command...)
	out[len(overlay.CommandMagic)] = version
	return out
}

// Commands are written in version 5, which carries the store meta, an agent's
// revisions and a rollout's deployed manifest, and read in versions 3, 4 and 5.
// A version-4 command decodes as written, its derived credentials included, and
// a version-3 one too, but one that carries a derived credential, which no
// version-3 writer made, is refused. Versions 2, 1 and 6 are refused with the
// version error, and a command or an operation that carries a field the schema
// does not know is refused too. Only commands of versions 3 and 4 are decoded a
// second time, with such fields of their operations' messages discarded: a
// version-5 command is decoded once.
func TestCommandVersions(t *testing.T) {
	generation := uint32(1)
	derived := &raftv1.Op{Op: &raftv1.Op_AgentCredentialUpsert{AgentCredentialUpsert: &raftv1.AgentCredentialMsg{
		AgentId: "agent-1", Generation: &generation, SecretId: []byte{1, 2, 3, 4, 5, 6, 7, 8}, CreatedAtNs: 1, UpdatedAtNs: 1,
	}}}
	stored := &raftv1.Op{Op: &raftv1.Op_AgentCredentialUpsert{AgentCredentialUpsert: &raftv1.AgentCredentialMsg{
		AgentId: "agent-2", Token: "raw-token", CreatedAtNs: 1, UpdatedAtNs: 1,
	}}}
	meta := &raftv1.Op{Op: &raftv1.Op_StoreMetaUpsert{StoreMetaUpsert: &raftv1.StoreMetaMsg{
		Id: strings.Repeat("ab", 16), CreatedAtNs: 1, Revision: 7, NextLogId: 3,
	}}}
	current, err := overlay.EncodeCommand([]*raftv1.Op{stored, derived, meta})
	if err != nil {
		t.Fatal(err)
	}
	if v := current[len(overlay.CommandMagic)]; v != 5 || overlay.CommandVersion != 5 {
		t.Fatalf("a new command is version %d (CommandVersion %d), want 5", v, overlay.CommandVersion)
	}
	decoded, err := overlay.DecodeCommand(current)
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(decoded, &raftv1.Command{Ops: []*raftv1.Op{stored, derived, meta}}) {
		t.Fatal("a version-5 command changed on its round trip")
	}

	withDerived, err := overlay.EncodeCommand([]*raftv1.Op{stored, derived})
	if err != nil {
		t.Fatal(err)
	}
	decoded, err = overlay.DecodeCommand(withVersion(withDerived, 4))
	if err != nil {
		t.Fatalf("a version-4 command: %v", err)
	}
	if !proto.Equal(decoded, &raftv1.Command{Ops: []*raftv1.Op{stored, derived}}) {
		t.Fatal("a version-4 command did not decode as written")
	}

	storedOnly, err := overlay.EncodeCommand([]*raftv1.Op{stored, {Op: &raftv1.Op_AgentDelete{AgentDelete: "agent-3"}}})
	if err != nil {
		t.Fatal(err)
	}
	decoded, err = overlay.DecodeCommand(withVersion(storedOnly, 3))
	if err != nil {
		t.Fatalf("a version-3 command: %v", err)
	}
	if len(decoded.GetOps()) != 2 || decoded.GetOps()[0].GetAgentCredentialUpsert().GetToken() != "raw-token" {
		t.Fatal("a version-3 command did not decode as written")
	}

	unknown := protowire.AppendVarint(protowire.AppendTag(nil, 99, protowire.VarintType), 1)
	opWithUnknown := &raftv1.Op{Op: &raftv1.Op_AgentDelete{AgentDelete: "agent-3"}}
	opWithUnknown.ProtoReflect().SetUnknown(unknown)

	for _, tc := range []struct {
		name    string
		command []byte
		want    string
	}{
		{"version 3 with a derived credential", withVersion(withDerived, 3), "derived agent credential requires command version 4"},
		{"version 3 with a secret ID", withVersion(mustEncode(t, &raftv1.Op{Op: &raftv1.Op_AgentCredentialUpsert{AgentCredentialUpsert: &raftv1.AgentCredentialMsg{
			AgentId: "agent-2", Token: "raw-token", SecretId: []byte{1}, CreatedAtNs: 1,
		}}}), 3), "derived agent credential requires command version 4"},
		{"version 2", withVersion(storedOnly, 2), "unsupported command version 2"},
		{"version 1", withVersion(storedOnly, 1), "unsupported command version 1"},
		{"version 6", withVersion(storedOnly, 6), "unsupported command version 6"},
		{"an unknown command field", append(append([]byte(nil), storedOnly...), unknown...), "unknown command fields"},
		{"an unknown operation field", mustEncode(t, opWithUnknown), "unknown or missing command operation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := overlay.DecodeCommand(tc.command); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("DecodeCommand: %v, want an error naming %q", err, tc.want)
			}
		})
	}

	// An agent with the endpoint the schema now reserves, in each version.
	agent := v4Field(v4Field(nil, 1, "agent-1"), 3, "http://10.0.0.5:8085")
	payload := v4Field(nil, 1, v4Field(nil, 1, agent))
	for version, kept := range map[byte]bool{3: false, 4: false, 5: true} {
		decoded, err := overlay.DecodeCommand(append(append([]byte(overlay.CommandMagic), version), payload...))
		if err != nil {
			t.Fatalf("a version-%d command with a field the schema reserves: %v", version, err)
		}
		if got := len(decoded.GetOps()[0].GetAgentUpsert().ProtoReflect().GetUnknown()) != 0; got != kept {
			t.Errorf("a version-%d command kept the reserved field: %v, want %v", version, got, kept)
		}
	}
}

func mustEncode(t *testing.T, ops ...*raftv1.Op) []byte {
	t.Helper()
	data, err := overlay.EncodeCommand(ops)
	if err != nil {
		t.Fatal(fmt.Errorf("encode: %w", err))
	}
	return data
}

// v4Field appends field num of value to b: a string, bytes or a nested message
// as length-delimited, an unsigned integer as varint.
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
	panic(fmt.Sprintf("v4Field: %T", value))
}

// A version-4 command, as an earlier Podium logged it, carries an agent's
// endpoint, endpoint type, API version and heartbeat interval, and a rollout's
// task ID, attempts, intent and last push, which the schema now reserves. It
// decodes with those fields discarded, and replays the rest.
func TestReplayV4CommandWithEndpoint(t *testing.T) {
	const created, updated, seen, pushed, synced = 1_000_000_000, 2_000_000_000, 3_000_000_000, 4_000_000_000, 5_000_000_000
	var agent []byte
	agent = v4Field(agent, 1, "agent-1")
	agent = v4Field(agent, 2, "edge")
	agent = v4Field(agent, 3, "http://10.0.0.5:8085") // endpoint
	agent = v4Field(agent, 4, "http")                 // endpoint_type
	agent = v4Field(agent, 5, uint64(1))              // api_version
	agent = v4Field(agent, 6, "linux")
	agent = v4Field(agent, 10, uint64(30_000_000_000)) // heartbeat_interval_ns
	agent = v4Field(agent, 12, uint64(created))
	agent = v4Field(agent, 13, uint64(updated))
	agent = v4Field(agent, 14, uint64(seen))

	var rollout []byte
	rollout = v4Field(rollout, 1, "rid-spec-1-agent-1")
	rollout = v4Field(rollout, 2, "spec-1")
	rollout = v4Field(rollout, 3, "agent-1")
	rollout = v4Field(rollout, 4, "podium-task") // actual_task_id
	rollout = v4Field(rollout, 5, "boom")
	rollout = v4Field(rollout, 6, uint64(2))
	rollout = v4Field(rollout, 7, uint64(1))
	rollout = v4Field(rollout, 8, uint64(3)) // attempts
	rollout = v4Field(rollout, 9, uint64(enum.SyncStatusFailed))
	rollout = v4Field(rollout, 10, uint64(2)) // intent: update
	rollout = v4Field(rollout, 11, uint64(created))
	rollout = v4Field(rollout, 12, uint64(updated))
	rollout = v4Field(rollout, 13, uint64(pushed)) // last_pushed_at_ns
	rollout = v4Field(rollout, 14, uint64(synced))

	var payload []byte
	payload = v4Field(payload, 1, v4Field(nil, 1, agent))    // Op.agent_upsert
	payload = v4Field(payload, 1, v4Field(nil, 19, rollout)) // Op.rollout_upsert
	command := append([]byte(overlay.CommandMagic), 4)
	command = append(command, payload...)

	decoded, err := overlay.DecodeCommand(command)
	if err != nil {
		t.Fatalf("a version-4 command with an endpoint: %v", err)
	}
	if len(decoded.GetOps()) != 2 {
		t.Fatalf("decoded %d ops, want 2", len(decoded.GetOps()))
	}
	msgs := []proto.Message{decoded, decoded.GetOps()[0], decoded.GetOps()[1], decoded.GetOps()[0].GetAgentUpsert(), decoded.GetOps()[1].GetRolloutUpsert()}
	for _, m := range msgs {
		if unknown := m.ProtoReflect().GetUnknown(); len(unknown) != 0 {
			t.Fatalf("%T kept %d bytes of reserved fields", m, len(unknown))
		}
	}

	ctx := t.Context()
	store := inmemory.New()
	if err := overlay.ApplyOps(ctx, store, decoded.GetOps()); err != nil {
		t.Fatalf("replay: %v", err)
	}
	a, err := store.GetAgent(ctx, "agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if a.Name() != "edge" || a.OS() != "linux" || a.CreatedAt().UnixNano() != created || a.LastSeenAt().UnixNano() != seen {
		t.Fatalf("agent replayed as %q, os %q, created %d, last seen %d", a.Name(), a.OS(), a.CreatedAt().UnixNano(), a.LastSeenAt().UnixNano())
	}
	r, err := store.GetRollout(ctx, "rid-spec-1-agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if r.SpecID() != "spec-1" || r.AgentID() != "agent-1" || r.DesiredGeneration() != 2 || r.ObservedGeneration() != 1 ||
		r.Status() != enum.SyncStatusFailed || r.Error() != "boom" || r.LastSyncedAt().UnixNano() != synced {
		t.Fatalf("rollout replayed as spec %q, agent %q, generations %d/%d, status %s, error %q, last synced %d",
			r.SpecID(), r.AgentID(), r.DesiredGeneration(), r.ObservedGeneration(), r.Status(), r.Error(), r.LastSyncedAt().UnixNano())
	}
}

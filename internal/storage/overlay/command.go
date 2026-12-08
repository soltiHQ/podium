package overlay

import (
	"bytes"
	"fmt"

	raftv1 "github.com/soltiHQ/control-plane/api/gen/solti/raft/v1"
	"google.golang.org/protobuf/proto"
)

const (
	// CommandMagic starts every SOLTI-CMD command, before its version byte.
	CommandMagic = "SOLTI-CMD"
	// CommandVersion is the version EncodeCommand writes, which carries the store
	// meta, an agent's revisions and a rollout's deployed manifest. DecodeCommand
	// also reads version 4, which has none of them, and version 3, which has no
	// derived agent credentials either.
	CommandVersion byte = 5
)

// EncodeCommand frames ops as a SOLTI-CMD command: a format guard before the
// authoritative protobuf payload. The header prevents legacy Agent capability
// strings from being decoded as the current structured message during log
// recovery or mixed-version traffic.
func EncodeCommand(ops []*raftv1.Op) ([]byte, error) {
	payload, err := proto.Marshal(&raftv1.Command{Ops: ops})
	if err != nil {
		return nil, fmt.Errorf("encode command: %w", err)
	}
	data := make([]byte, len(CommandMagic)+1+len(payload))
	copy(data, CommandMagic)
	data[len(CommandMagic)] = CommandVersion
	copy(data[len(CommandMagic)+1:], payload)
	return data, nil
}

// DecodeCommand returns the command EncodeCommand framed, or one of versions 3
// and 4. It refuses a headerless legacy command, another version, an unknown or
// missing operation, unknown fields of the command or of an operation, and a
// derived agent credential in a version 3 command. Commands of versions 3 and 4
// then decode a second time, with the fields the schema has since reserved
// discarded: the agent's endpoint, endpoint type, API version and heartbeat
// interval, and the rollout's task ID, attempts, intent and last push. A
// command of version 5 is decoded once.
func DecodeCommand(data []byte) (*raftv1.Command, error) {
	if len(data) < len(CommandMagic)+1 || !bytes.HasPrefix(data, []byte(CommandMagic)) {
		return nil, fmt.Errorf("unsupported legacy command format; back up the data directory and migrate offline with a compatible Podium version")
	}
	version := data[len(CommandMagic)]
	if version != CommandVersion && version != 3 && version != 4 {
		return nil, fmt.Errorf("unsupported command version %d (want %d); use a compatible Podium version or migrate the backed-up data directory offline", version, CommandVersion)
	}
	payload := data[len(CommandMagic)+1:]
	var cmd raftv1.Command
	if err := proto.Unmarshal(payload, &cmd); err != nil {
		return nil, fmt.Errorf("decode command: %w", err)
	}
	for _, op := range cmd.GetOps() {
		if op == nil || op.GetOp() == nil || len(op.ProtoReflect().GetUnknown()) != 0 {
			return nil, fmt.Errorf("unknown or missing command operation; use a compatible Podium version")
		}
		if c := op.GetAgentCredentialUpsert(); version == 3 && c != nil && (c.Generation != nil || len(c.GetSecretId()) != 0) {
			return nil, fmt.Errorf("derived agent credential requires command version 4")
		}
	}
	if len(cmd.ProtoReflect().GetUnknown()) != 0 {
		return nil, fmt.Errorf("unknown command fields; use a compatible Podium version")
	}
	if version == 3 || version == 4 {
		if err := (proto.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(payload, &cmd); err != nil {
			return nil, fmt.Errorf("decode command: %w", err)
		}
	}
	return &cmd, nil
}

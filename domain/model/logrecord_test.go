package model

import (
	"errors"
	"testing"
	"time"

	"github.com/soltiHQ/control-plane/domain"
)

// A record belongs to the run of its agent, task UID, generation and attempt,
// weighs its line and 64 bytes, and shares neither its line nor its exit code
// with its params, a clone or a reader. The agent ID and the task UID must not
// be empty or hold a NUL, and the kind must be known.
func TestLogRecord(t *testing.T) {
	line, exit := []byte("hello"), int32(3)
	r, err := NewLogRecord(LogRecordParams{
		ID: 7, AgentID: "agent-a", TaskUID: "uid-1", Generation: 12, Attempt: 3, Kind: LogRunFinished,
		Line: line, ExitCode: &exit, ReceivedAt: time.Unix(10, 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := "agent-a\x00uid-1\x0012\x003"; r.Run() != want || LogRunKey("agent-a", "uid-1", 12, 3) != want {
		t.Fatalf("Run = %q, want %q", r.Run(), want)
	}
	if r.Size() != 5+LogRecordOverhead {
		t.Fatalf("Size = %d, want %d", r.Size(), 5+LogRecordOverhead)
	}

	line[0], exit = 'J', 9
	r.Line()[1] = 'E'
	*r.ExitCode() = 8
	p := r.Params()
	p.Line[2] = 'L'
	*p.ExitCode = 7
	c := r.Clone()
	c.Line()[3] = 'X'
	if string(r.Line()) != "hello" || *r.ExitCode() != 3 || string(c.Line()) != "hello" || *c.ExitCode() != 3 {
		t.Fatalf("the record shares its line or exit code: %q %d", r.Line(), *r.ExitCode())
	}
	if (*LogRecord)(nil).Clone() != nil {
		t.Fatal("Clone of nil is not nil")
	}
	if empty, err := NewLogRecord(LogRecordParams{AgentID: "a", TaskUID: "u", Kind: LogChunk, Line: []byte{}}); err != nil || empty.Line() != nil || empty.Size() != LogRecordOverhead {
		t.Fatalf("an empty line: %v, %v; want nil and 64 bytes", empty, err)
	}

	for name, p := range map[string]LogRecordParams{
		"no agent ID":     {TaskUID: "u", Kind: LogChunk},
		"NUL in agent ID": {AgentID: "a\x00b", TaskUID: "u", Kind: LogChunk},
		"no task UID":     {AgentID: "a", Kind: LogChunk},
		"NUL in task UID": {AgentID: "a", TaskUID: "u\x00v", Kind: LogChunk},
		"no kind":         {AgentID: "a", TaskUID: "u"},
		"an unknown kind": {AgentID: "a", TaskUID: "u", Kind: LogLagged + 1},
	} {
		if _, err := NewLogRecord(p); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("%s: err = %v, want ErrInvalidArgument", name, err)
		}
	}
}

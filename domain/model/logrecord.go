package model

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/soltiHQ/control-plane/domain"
)

// LogKind is what a log record holds.
type LogKind uint32

const (
	LogChunk       LogKind = 1 // a line of output
	LogRunStarted  LogKind = 2 // an attempt started
	LogRunFinished LogKind = 3 // an attempt ended
	LogLagged      LogKind = 4 // the agent dropped output before this record
)

// LogRecordOverhead is what Size charges for a record besides its line.
const LogRecordOverhead = 64

// LogRecordParams are the fields of a log record.
type LogRecordParams struct {
	ID                    uint64
	AgentID               string
	TaskName, TaskUID     string
	Generation            uint64
	Attempt               uint32
	Kind                  LogKind
	Stream                uint32
	Seq                   uint64
	TsMs                  int64
	Line                  []byte
	Truncated             bool
	ExitCode              *int32
	Skipped, SkippedBytes uint64
	ReceivedAt            time.Time
}

// LogRecord is one record of the captured output of a task an agent ran: a
// line, the start or the end of an attempt, or the note that the agent dropped
// output. Its ID is issued by the store meta when the record is appended, and
// orders the records of a store.
type LogRecord struct {
	id                    uint64
	agentID               string
	taskName, taskUID     string
	generation            uint64
	attempt               uint32
	kind                  LogKind
	stream                uint32
	seq                   uint64
	tsMs                  int64
	line                  []byte
	truncated             bool
	exitCode              *int32
	skipped, skippedBytes uint64
	receivedAt            time.Time
}

// NewLogRecord returns the record p describes. The agent ID and the task UID
// must not be empty or hold a NUL, which Run separates them with, and the kind
// must be one of the LogKind constants. The ID and the receipt time may be
// zero until the record is appended.
func NewLogRecord(p LogRecordParams) (*LogRecord, error) {
	switch {
	case p.AgentID == "":
		return nil, fmt.Errorf("%w: log record: the agent ID is empty", domain.ErrInvalidArgument)
	case strings.ContainsRune(p.AgentID, 0):
		return nil, fmt.Errorf("%w: log record: the agent ID holds a NUL", domain.ErrInvalidArgument)
	case p.TaskUID == "":
		return nil, fmt.Errorf("%w: log record: the task UID is empty", domain.ErrInvalidArgument)
	case strings.ContainsRune(p.TaskUID, 0):
		return nil, fmt.Errorf("%w: log record: the task UID holds a NUL", domain.ErrInvalidArgument)
	case p.Kind < LogChunk || p.Kind > LogLagged:
		return nil, fmt.Errorf("%w: log record: unknown kind %d", domain.ErrInvalidArgument, p.Kind)
	}
	return &LogRecord{
		id: p.ID, agentID: p.AgentID, taskName: p.TaskName, taskUID: p.TaskUID,
		generation: p.Generation, attempt: p.Attempt, kind: p.Kind, stream: p.Stream, seq: p.Seq, tsMs: p.TsMs,
		line: cloneLine(p.Line), truncated: p.Truncated, exitCode: cloneExitCode(p.ExitCode),
		skipped: p.Skipped, skippedBytes: p.SkippedBytes, receivedAt: p.ReceivedAt,
	}, nil
}

// LogRunKey returns the key of a run, the attempt attempt of the generation
// generation of the task taskUID of the agent agentID: the agent ID, the task
// UID, the generation and the attempt, separated by NULs.
func LogRunKey(agentID, taskUID string, generation uint64, attempt uint32) string {
	return agentID + "\x00" + taskUID + "\x00" + strconv.FormatUint(generation, 10) + "\x00" + strconv.FormatUint(uint64(attempt), 10)
}

// ID returns the ID of the record, 0 before it is appended.
func (r *LogRecord) ID() uint64 { return r.id }

// AgentID returns the ID of the agent that ran the task.
func (r *LogRecord) AgentID() string { return r.agentID }

// TaskName returns the name of the task.
func (r *LogRecord) TaskName() string { return r.taskName }

// TaskUID returns the UID of the task.
func (r *LogRecord) TaskUID() string { return r.taskUID }

// Generation returns the generation of the task that ran.
func (r *LogRecord) Generation() uint64 { return r.generation }

// Attempt returns the attempt within the generation.
func (r *LogRecord) Attempt() uint32 { return r.attempt }

// Kind returns what the record holds.
func (r *LogRecord) Kind() LogKind { return r.kind }

// Stream returns the output stream of a line, solti.task.v1.OutputStreamKind.
func (r *LogRecord) Stream() uint32 { return r.stream }

// Seq returns the sequence of a line within its stream.
func (r *LogRecord) Seq() uint64 { return r.seq }

// TsMs returns the agent's time of the record, in Unix milliseconds.
func (r *LogRecord) TsMs() int64 { return r.tsMs }

// Line returns a copy of the line, nil for none.
func (r *LogRecord) Line() []byte { return cloneLine(r.line) }

// Truncated reports whether the agent omitted bytes from the end of the line.
func (r *LogRecord) Truncated() bool { return r.truncated }

// ExitCode returns a copy of the exit code of an attempt that ended, nil for
// none.
func (r *LogRecord) ExitCode() *int32 { return cloneExitCode(r.exitCode) }

// Skipped returns how many records the agent dropped before a lagged record.
func (r *LogRecord) Skipped() uint64 { return r.skipped }

// SkippedBytes returns the line bytes of the records the agent dropped.
func (r *LogRecord) SkippedBytes() uint64 { return r.skippedBytes }

// ReceivedAt returns when podium received the record, the zero time before it
// is appended.
func (r *LogRecord) ReceivedAt() time.Time { return r.receivedAt }

// Run returns the key of the run the record belongs to (LogRunKey).
func (r *LogRecord) Run() string {
	return LogRunKey(r.agentID, r.taskUID, r.generation, r.attempt)
}

// Size returns what the record weighs against the limits of the logs: its
// line's bytes and LogRecordOverhead.
func (r *LogRecord) Size() int64 { return int64(len(r.line)) + LogRecordOverhead }

// Params returns the fields of the record, which share nothing with it.
func (r *LogRecord) Params() LogRecordParams {
	return LogRecordParams{
		ID: r.id, AgentID: r.agentID, TaskName: r.taskName, TaskUID: r.taskUID,
		Generation: r.generation, Attempt: r.attempt, Kind: r.kind, Stream: r.stream, Seq: r.seq, TsMs: r.tsMs,
		Line: r.Line(), Truncated: r.truncated, ExitCode: r.ExitCode(),
		Skipped: r.skipped, SkippedBytes: r.skippedBytes, ReceivedAt: r.receivedAt,
	}
}

// Clone returns a copy.
func (r *LogRecord) Clone() *LogRecord {
	if r == nil {
		return nil
	}
	c := *r
	c.line = cloneLine(r.line)
	c.exitCode = cloneExitCode(r.exitCode)
	return &c
}

func cloneLine(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	return append([]byte(nil), b...)
}

func cloneExitCode(c *int32) *int32 {
	if c == nil {
		return nil
	}
	v := *c
	return &v
}

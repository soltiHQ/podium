package storage

import (
	"context"
	"time"

	"github.com/soltiHQ/control-plane/domain/model"
)

// MaxLogLimit is the most records one ListLogRecords returns.
const MaxLogLimit = 1000

// LogQuery selects the log records of one task of an agent: those whose ID is
// above AfterID and, with a BeforeID, below it (Within), the first Limit of
// them by ascending ID, or with Descending the last Limit of them by
// descending ID, the newest first. A Limit of zero or less, or above
// MaxLogLimit, reads MaxLogLimit.
type LogQuery struct {
	AgentID, TaskUID string
	AfterID          uint64
	// BeforeID bounds the IDs from above; zero bounds nothing.
	BeforeID   uint64
	Descending bool
	Limit      int
}

// Within reports whether id is within the IDs q selects: above AfterID and,
// with a BeforeID, below it.
func (q LogQuery) Within(id uint64) bool {
	return id > q.AfterID && (q.BeforeID == 0 || id < q.BeforeID)
}

// NormalizeLogLimit clamps the limit of a LogQuery to 1..MaxLogLimit; zero or
// less reads MaxLogLimit.
func NormalizeLogLimit(limit int) int {
	if limit <= 0 || limit > MaxLogLimit {
		return MaxLogLimit
	}
	return limit
}

// LogUsage is what the log records of a store hold, as the logs service weighs
// them against its limits: the sum of their LogRecord.Size, the receipt time of
// the oldest, and the same of each run, by LogRecord.Run. Its zero value counts
// no record.
type LogUsage struct {
	Bytes  int64
	Oldest time.Time
	Runs   map[string]*RunLogUsage
}

// RunLogUsage is what the records of one run hold: besides their bytes and the
// receipt time of the oldest, the lowest and the highest ID, the highest
// sequence of a line on each stream (nil for a run without a line), and whether
// the start and the end of the attempt are among them, which a record sent
// again repeats.
type RunLogUsage struct {
	Bytes    int64
	Oldest   time.Time
	FirstID  uint64
	LastID   uint64
	MaxSeq   map[uint32]uint64
	Started  bool
	Finished bool
}

// Add counts r.
func (u *LogUsage) Add(r *model.LogRecord) {
	size, at := r.Size(), r.ReceivedAt()
	if len(u.Runs) == 0 || at.Before(u.Oldest) {
		u.Oldest = at
	}
	u.Bytes += size
	if u.Runs == nil {
		u.Runs = make(map[string]*RunLogUsage)
	}
	run, ok := u.Runs[r.Run()]
	if !ok {
		run = &RunLogUsage{Oldest: at, FirstID: r.ID(), LastID: r.ID()}
		u.Runs[r.Run()] = run
	}
	run.Bytes += size
	if at.Before(run.Oldest) {
		run.Oldest = at
	}
	run.FirstID, run.LastID = min(run.FirstID, r.ID()), max(run.LastID, r.ID())
	switch r.Kind() {
	case model.LogChunk:
		if run.MaxSeq == nil {
			run.MaxSeq = make(map[uint32]uint64)
		}
		if seq, ok := run.MaxSeq[r.Stream()]; !ok || r.Seq() > seq {
			run.MaxSeq[r.Stream()] = r.Seq()
		}
	case model.LogRunStarted:
		run.Started = true
	case model.LogRunFinished:
		run.Finished = true
	}
}

// MeasureLogs returns the usage of rs.
func MeasureLogs(rs []*model.LogRecord) LogUsage {
	var u LogUsage
	for _, r := range rs {
		u.Add(r)
	}
	return u
}

// LogRecordStore keeps the captured output of the tasks agents ran, as records
// the logs service appends and evicts.
type LogRecordStore interface {
	// AppendLogRecords stores rs, whose IDs are assigned already. A record
	// under the ID of a stored one replaces it.
	//
	// Returns:
	//   - ErrInvalidArgument if a record is nil, or has no ID, agent ID, task UID or receipt time; none is stored then.
	//   - ErrUnavailable if the backend is temporarily unavailable.
	//   - ErrInternal for unexpected storage failures.
	AppendLogRecords(ctx context.Context, rs []*model.LogRecord) error

	// ListLogRecords returns the records q selects, by ascending ID, or by
	// descending ID when q is Descending; empty for none.
	//
	// Returns:
	//   - ErrInvalidArgument if q has no agent ID or no task UID.
	//   - ErrUnavailable if the backend is temporarily unavailable.
	//   - ErrInternal for unexpected storage failures.
	ListLogRecords(ctx context.Context, q LogQuery) ([]*model.LogRecord, error)

	// ListRunLogRecords returns every record of the run, by ascending ID; empty
	// for none.
	//
	// Returns:
	//   - ErrInvalidArgument if run is empty.
	//   - ErrUnavailable if the backend is temporarily unavailable.
	//   - ErrInternal for unexpected storage failures.
	ListRunLogRecords(ctx context.Context, run string) ([]*model.LogRecord, error)

	// DeleteLogRecords deletes the records with the IDs. An ID that no record
	// has is no error.
	//
	// Returns:
	//   - ErrUnavailable if the backend is temporarily unavailable.
	//   - ErrInternal for unexpected storage failures.
	DeleteLogRecords(ctx context.Context, ids []uint64) error

	// ScanLogUsage returns the usage of every record, read in one pass.
	//
	// Returns:
	//   - ErrUnavailable if the backend is temporarily unavailable.
	//   - ErrInternal for unexpected storage failures.
	ScanLogUsage(ctx context.Context) (LogUsage, error)
}

// ValidateLogRecord refuses with ErrInvalidArgument a record that is nil or has
// no ID, agent ID, task UID or receipt time.
func ValidateLogRecord(r *model.LogRecord) error {
	if r == nil || r.ID() == 0 || r.AgentID() == "" || r.TaskUID() == "" || r.ReceivedAt().IsZero() {
		return ErrInvalidArgument
	}
	return nil
}

// ValidateLogQuery refuses with ErrInvalidArgument a query without an agent ID
// or a task UID.
func ValidateLogQuery(q LogQuery) error {
	if q.AgentID == "" || q.TaskUID == "" {
		return ErrInvalidArgument
	}
	return nil
}

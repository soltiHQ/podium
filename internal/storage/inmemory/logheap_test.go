package inmemory_test

import (
	"bytes"
	"context"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/domain/wire"
	"github.com/soltiHQ/control-plane/internal/storage"
	"github.com/soltiHQ/control-plane/internal/storage/inmemory"
	"github.com/soltiHQ/control-plane/internal/storage/snapshot"
)

// logHeapBudget is the weight (model.LogRecord.Size) of the records
// BenchmarkLogRecordHeap fills a store with: an eighth of the default
// history.logs.max_bytes, as what a record costs does not depend on how many
// there are.
const logHeapBudget = 8 << 20

// BenchmarkLogRecordHeap measures what the task log records of an in-memory
// store, the state of the memory mode and of each raft node, cost on the heap
// against the weight the logs' budget gives them (model.LogRecord.Size: the
// line and 64 bytes). It fills logHeapBudget with records of short lines of a
// task of a deployed spec (its task name is 71 bytes, its UID 36), appended in
// transactions of 1024 records, and reports after a GC:
//   - heap-B/record: the heap the store holds per record;
//   - heap/budget: that heap over the records' weight, by which to multiply
//     history.logs.max_bytes when sizing the memory of a node;
//   - snapshot-B/record: what the content of a raft snapshot holds on top while
//     the node persists it (inmemory.Store.SnapshotForRaft);
//   - encoded-B/record: the snapshot's encoding (snapshot.Marshal), which the
//     node holds in full as it persists it and as it restores it;
//   - marshal-alloc-B/record: what snapshot.Marshal allocates in all, the
//     encoding included: the most it adds to the heap at its peak;
//   - restore-B/record: what the records snapshot.Unmarshal decodes hold on
//     top of the encoding, and unmarshal-alloc-B/record what it allocates in
//     all;
//   - install-B/record: what inmemory.Store.RestoreFromSnapshot adds on top of
//     the decoded records as it installs them in a store, its indexes.
//
// A memory-mode leader decodes each upload with one agent ID for the whole
// batch; a raft node decodes each record of a command with strings of its own,
// the agent ID included.
func BenchmarkLogRecordHeap(b *testing.B) {
	for _, mode := range []string{"memory", "raft"} {
		for _, line := range []int{0, 16, 80} {
			b.Run(fmt.Sprintf("%s/line=%d", mode, line), func(b *testing.B) {
				var m logHeap
				for b.Loop() {
					m = measureLogHeap(b, mode == "raft", line)
				}
				b.ReportMetric(m.perRecord, "heap-B/record")
				b.ReportMetric(m.perRecord*float64(m.records)/float64(m.weight), "heap/budget")
				b.ReportMetric(m.snapshotPerRecord, "snapshot-B/record")
				b.ReportMetric(m.encodedPerRecord, "encoded-B/record")
				b.ReportMetric(m.marshalAllocPerRecord, "marshal-alloc-B/record")
				b.ReportMetric(m.restorePerRecord, "restore-B/record")
				b.ReportMetric(m.unmarshalAllocPerRecord, "unmarshal-alloc-B/record")
				b.ReportMetric(m.installPerRecord, "install-B/record")
			})
		}
	}
}

// logHeap is one measure of BenchmarkLogRecordHeap.
type logHeap struct {
	records, weight                                int64
	perRecord, snapshotPerRecord, encodedPerRecord float64
	marshalAllocPerRecord, restorePerRecord        float64
	unmarshalAllocPerRecord, installPerRecord      float64
}

// measureLogHeap fills a new store with logHeapBudget of records of lines of
// lineBytes, each with its own agent ID string when ownAgentID, and measures
// it.
func measureLogHeap(b *testing.B, ownAgentID bool, lineBytes int) logHeap {
	b.Helper()
	ctx := context.Background()
	agentID := "gitlab-runner-mac-01"
	taskName := wire.TaskNameForSpec("2f9c1c5e-4b6d-4c1e-9a7e-0d6a3b2c1f00")
	const taskUID = "6f1e0c52-8d3a-4b7f-a1c9-2e5d4f3b6a70"
	line := bytes.Repeat([]byte("x"), lineBytes)

	heap := func() uint64 {
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		return ms.HeapAlloc
	}
	allocated := func() uint64 {
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		return ms.TotalAlloc
	}
	before := heap()
	s := inmemory.New()
	var m logHeap
	for id := uint64(1); m.weight < logHeapBudget; {
		batchAgent := strings.Clone(agentID)
		batch := make([]*model.LogRecord, 0, 1024)
		for len(batch) < cap(batch) && m.weight < logHeapBudget {
			agent := batchAgent
			if ownAgentID {
				agent = strings.Clone(agentID)
			}
			r, err := model.NewLogRecord(model.LogRecordParams{
				ID: id, AgentID: agent, TaskName: strings.Clone(taskName), TaskUID: strings.Clone(taskUID),
				Generation: 1, Attempt: 1, Kind: model.LogChunk, Stream: 1, Seq: id, TsMs: int64(id),
				Line: line, ReceivedAt: time.Unix(1_800_000_000, int64(id)),
			})
			if err != nil {
				b.Fatal(err)
			}
			batch = append(batch, r)
			m.records++
			m.weight += r.Size()
			id++
		}
		if err := s.WithTx(ctx, func(tx storage.Storage) error { return tx.AppendLogRecords(ctx, batch) }); err != nil {
			b.Fatal(err)
		}
	}
	held := heap()
	content := s.SnapshotForRaft()
	withSnapshot := heap()
	marshalFrom := allocated()
	data, err := snapshot.Marshal(content)
	if err != nil {
		b.Fatal(err)
	}
	marshalled := allocated()
	withEncoding := heap()
	unmarshalFrom := allocated()
	decoded, err := snapshot.Unmarshal(data)
	if err != nil {
		b.Fatal(err)
	}
	unmarshalled := allocated()
	withDecoded := heap()
	if int64(len(decoded.Logs)) != m.records {
		b.Fatalf("decoded %d records, want %d", len(decoded.Logs), m.records)
	}
	restored := inmemory.New()
	restored.RestoreFromSnapshot(decoded)
	installed := heap()
	runtime.KeepAlive(s)
	runtime.KeepAlive(content)
	runtime.KeepAlive(data)
	runtime.KeepAlive(decoded)
	runtime.KeepAlive(restored)

	per := func(n int64) float64 { return float64(n) / float64(m.records) }
	m.perRecord = per(int64(held) - int64(before))
	m.snapshotPerRecord = per(int64(withSnapshot) - int64(held))
	m.encodedPerRecord = per(int64(len(data)))
	m.marshalAllocPerRecord = per(int64(marshalled - marshalFrom))
	m.restorePerRecord = per(int64(withDecoded) - int64(withEncoding))
	m.unmarshalAllocPerRecord = per(int64(unmarshalled - unmarshalFrom))
	m.installPerRecord = per(int64(installed) - int64(withDecoded))
	return m
}

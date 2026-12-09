package handler

import (
	"bufio"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	agentv1 "github.com/soltiHQ/control-plane/api/gen/solti/agent/v1"
	taskv1 "github.com/soltiHQ/control-plane/api/gen/solti/task/v1"
	"github.com/soltiHQ/control-plane/domain/enum"
	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/internal/auth/identity"
	"github.com/soltiHQ/control-plane/internal/transportctx"
)

// sseFrame is one frame of an event stream: its id and data, or the comment of
// a keepalive.
type sseFrame struct {
	id, data, comment string
}

// newLogsFixture is an API fixture with the store meta, the agent agent-1,
// which reported task-1, uid uid-1, and the task logs resumed, served over HTTP
// to a viewer who holds AgentsGet.
func newLogsFixture(t *testing.T) (*apiFixture, *httptest.Server) {
	t.Helper()
	f := newAPIFixture(t)
	storeID := f.withStoreMeta(t)
	f.putAgent(t, "agent-1")
	f.reportTask(t, "agent-1", "task-1", "uid-1", storeID, taskv1.TaskPhase_TASK_PHASE_RUNNING)
	if err := f.logs.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	viewer := &identity.Identity{UserID: "viewer", Permissions: []enum.Permission{enum.AgentsGet}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mux.ServeHTTP(w, r.WithContext(transportctx.WithIdentity(r.Context(), viewer)))
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(f.api.Drain)
	return f, srv
}

// appendLines appends a line of task-1 of agent-1, incarnation uid, for each of
// lines, numbered on from *seq, and returns the IDs the logs gave them.
func appendLines(t *testing.T, f *apiFixture, uid string, seq *uint64, lines ...string) []uint64 {
	t.Helper()
	recs := make([]*model.LogRecord, 0, len(lines))
	for _, line := range lines {
		*seq++
		r, err := model.NewLogRecord(model.LogRecordParams{
			AgentID: "agent-1", TaskName: "task-1", TaskUID: uid, Generation: 1, Attempt: 1,
			Kind: model.LogChunk, Stream: uint32(taskv1.OutputStreamKind_OUTPUT_STREAM_KIND_STDOUT), Seq: *seq, TsMs: 1_000, Line: []byte(line),
		})
		if err != nil {
			t.Fatal(err)
		}
		recs = append(recs, r)
	}
	if err := f.logs.Append(t.Context(), "agent-1", recs); err != nil {
		t.Fatal(err)
	}
	stored, err := f.logs.Tail(t.Context(), "agent-1", uid, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]uint64, 0, len(lines))
	for _, r := range stored[len(stored)-len(lines):] {
		ids = append(ids, r.ID())
	}
	return ids
}

// openStream opens the task log stream path with header and returns the
// answer, and for a 200 the frames it sends, until it ends.
func openStream(t *testing.T, srv *httptest.Server, path string, header http.Header) (*http.Response, <-chan sseFrame) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "text/event-stream")
	for key, values := range header {
		req.Header[key] = values
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		return resp, nil
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("stream answered %q, want text/event-stream", ct)
	}
	frames := make(chan sseFrame, 64)
	done := t.Context().Done()
	go func() {
		defer close(frames)
		scanner := bufio.NewScanner(resp.Body)
		var frame sseFrame
		for scanner.Scan() {
			switch line := scanner.Text(); {
			case line == "":
				if frame != (sseFrame{}) {
					select {
					case frames <- frame:
					case <-done:
						return
					}
				}
				frame = sseFrame{}
			case strings.HasPrefix(line, ":"):
				frame.comment = strings.TrimSpace(line[1:])
			case strings.HasPrefix(line, "id: "):
				frame.id = line[len("id: "):]
			case strings.HasPrefix(line, "data: "):
				frame.data = line[len("data: "):]
			}
		}
	}()
	return resp, frames
}

// nextRecord returns the next frame of frames that holds a record, skipping
// keepalives, and the record.
func nextRecord(t *testing.T, frames <-chan sseFrame) (sseFrame, *agentv1.LogRecord) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case frame, ok := <-frames:
			if !ok {
				t.Fatal("the stream ended")
			}
			if frame.comment != "" {
				continue
			}
			var rec agentv1.LogRecord
			if err := protojson.Unmarshal([]byte(frame.data), &rec); err != nil {
				t.Fatalf("frame data %q is no protojson LogRecord: %v", frame.data, err)
			}
			return frame, &rec
		case <-timeout:
			t.Fatal("no record within 5s")
		}
	}
}

// waitEnded waits for the stream of frames to end, skipping what it still sends.
func waitEnded(t *testing.T, frames <-chan sseFrame) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case _, ok := <-frames:
			if !ok {
				return
			}
		case <-timeout:
			t.Fatal("the stream did not end within 5s")
		}
	}
}

// withLogKeepalive shortens the keepalive interval of the task log streams for
// the test.
func withLogKeepalive(t *testing.T, d time.Duration) {
	t.Helper()
	prev := streamKeepalive
	streamKeepalive = d
	t.Cleanup(func() { streamKeepalive = prev })
}

// A task log stream sends the stored records of the task's incarnation first,
// each as a frame whose id is the record's ID and whose data is the record as
// protojson, then the records appended while it is open; never those of another
// incarnation. Without task_uid it streams the incarnation the agent reported.
func TestLogsStreamReplaysThenFollows(t *testing.T) {
	f, srv := newLogsFixture(t)
	var seq, earlier uint64
	ids := appendLines(t, f, "uid-1", &seq, "one", "two")
	appendLines(t, f, "uid-0", &earlier, "an earlier incarnation")

	_, frames := openStream(t, srv, "/api/v1/agents/agent-1/tasks/task-1/logs/stream", nil)
	for i, want := range []string{"one", "two"} {
		frame, rec := nextRecord(t, frames)
		if frame.id != strconv.FormatUint(ids[i], 10) || rec.GetTaskUid() != "uid-1" || string(rec.GetChunk().GetLine()) != want {
			t.Fatalf("frame %d: id %s, %v; want id %d, the line %q of uid-1", i, frame.id, rec, ids[i], want)
		}
	}

	appendLines(t, f, "uid-0", &earlier, "not this incarnation")
	more := appendLines(t, f, "uid-1", &seq, "three")
	frame, rec := nextRecord(t, frames)
	if frame.id != strconv.FormatUint(more[0], 10) || string(rec.GetChunk().GetLine()) != "three" {
		t.Fatalf("followed frame: id %s, %v; want id %d, the line three", frame.id, rec, more[0])
	}
}

// A stream opened afresh, with neither a Last-Event-ID nor an after_id, sends
// the newest records of the incarnation whose bytes stay within 256 KiB
// (logStreamStart), not every record it holds, and then follows. One that
// resumes after a record sends every record after it, and after_id=0 sends the
// incarnation from its first record.
func TestLogsStreamOpensAtTheNewestRecords(t *testing.T) {
	f, srv := newLogsFixture(t)
	var seq uint64
	text := make([]string, 400)
	for i := range text {
		text[i] = fmt.Sprintf("%04d %s", i, strings.Repeat("x", 995))
	}
	ids := appendLines(t, f, "uid-1", &seq, text...)
	first := len(ids) - int(logStreamStart/(1000+model.LogRecordOverhead))
	const path = "/api/v1/agents/agent-1/tasks/task-1/logs/stream"

	_, frames := openStream(t, srv, path, nil)
	for i := first; i < len(ids); i++ {
		frame, rec := nextRecord(t, frames)
		if frame.id != strconv.FormatUint(ids[i], 10) || string(rec.GetChunk().GetLine()) != text[i] {
			t.Fatalf("frame %d of the stream opened afresh: id %s, line %.4q; want the line %d, id %d", i-first, frame.id, rec.GetChunk().GetLine(), i, ids[i])
		}
	}
	more := appendLines(t, f, "uid-1", &seq, "after")
	if frame, _ := nextRecord(t, frames); frame.id != strconv.FormatUint(more[0], 10) {
		t.Fatalf("followed frame: id %s, want %d", frame.id, more[0])
	}

	for _, tc := range []struct {
		name, query, lastEventID string
		want                     int
	}{
		{"Last-Event-ID", "", strconv.FormatUint(ids[0], 10), 1},
		{"after_id=0", "&after_id=0", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			header := http.Header{}
			if tc.lastEventID != "" {
				header.Set("Last-Event-ID", tc.lastEventID)
			}
			_, frames := openStream(t, srv, path+"?task_uid=uid-1"+tc.query, header)
			if frame, _ := nextRecord(t, frames); frame.id != strconv.FormatUint(ids[tc.want], 10) {
				t.Fatalf("first frame: id %s, want %d", frame.id, ids[tc.want])
			}
		})
	}
}

// Each kind of record reaches the browser as the parser of the log viewer
// (ui/static/js/control-plane.js) reads it: protojson with the JSON names chunk,
// runStarted, runFinished and lagged, the line in base64.
func TestLogsStreamFramesMatchTheBrowserParser(t *testing.T) {
	f, srv := newLogsFixture(t)
	exit := int32(3)
	var recs []*model.LogRecord
	for _, p := range []model.LogRecordParams{
		{Kind: model.LogRunStarted, TsMs: 1_000},
		{Kind: model.LogChunk, Stream: uint32(taskv1.OutputStreamKind_OUTPUT_STREAM_KIND_STDERR), Seq: 1, TsMs: 1_500, Line: []byte("oops"), Truncated: true},
		{Kind: model.LogRunFinished, ExitCode: &exit, TsMs: 2_000},
		{Kind: model.LogLagged, Skipped: 2, SkippedBytes: 10},
	} {
		p.AgentID, p.TaskName, p.TaskUID, p.Generation, p.Attempt = "agent-1", "task-1", "uid-1", 4, 2
		r, err := model.NewLogRecord(p)
		if err != nil {
			t.Fatal(err)
		}
		recs = append(recs, r)
	}
	if err := f.logs.Append(t.Context(), "agent-1", recs); err != nil {
		t.Fatal(err)
	}

	_, frames := openStream(t, srv, "/api/v1/agents/agent-1/tasks/task-1/logs/stream", nil)
	for _, want := range [][]string{
		{`"runStarted":{`, `"generation":"4"`, `"attempt":2`},
		{`"chunk":{`, `"line":"b29wcw=="`, `"truncated":true`},
		{`"runFinished":{`, `"exitCode":3`},
		{`"lagged":{`, `"skipped":"2"`, `"skippedBytes":"10"`},
	} {
		frame, _ := nextRecord(t, frames)
		data := strings.ReplaceAll(frame.data, " ", "")
		for _, part := range want {
			if !strings.Contains(data, part) {
				t.Errorf("frame %s lacks %s", frame.data, part)
			}
		}
	}
}

// A stream an EventSource opens again sends the records after the
// Last-Event-ID it carries. A client without one names where to start with
// after_id, which Last-Event-ID overrides. Each must be a record ID.
func TestLogsStreamResumesAfterLastEventID(t *testing.T) {
	f, srv := newLogsFixture(t)
	var seq uint64
	ids := appendLines(t, f, "uid-1", &seq, "one", "two", "three")
	id := func(i int) string { return strconv.FormatUint(ids[i], 10) }
	const path = "/api/v1/agents/agent-1/tasks/task-1/logs/stream?task_uid=uid-1"

	for _, tc := range []struct {
		name, query, lastEventID, want string
	}{
		{"Last-Event-ID", "", id(0), "two"},
		{"after_id", "&after_id=" + id(1), "", "three"},
		{"Last-Event-ID over after_id", "&after_id=" + id(0), id(1), "three"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			header := http.Header{}
			if tc.lastEventID != "" {
				header.Set("Last-Event-ID", tc.lastEventID)
			}
			_, frames := openStream(t, srv, path+tc.query, header)
			if _, rec := nextRecord(t, frames); string(rec.GetChunk().GetLine()) != tc.want {
				t.Fatalf("first record %v, want the line %q", rec, tc.want)
			}
		})
	}

	for _, tc := range []struct {
		name, query, lastEventID string
	}{
		{"after_id that is no ID", "&after_id=x", ""},
		{"Last-Event-ID that is no ID", "", "-1"},
	} {
		header := http.Header{}
		if tc.lastEventID != "" {
			header.Set("Last-Event-ID", tc.lastEventID)
		}
		if resp, _ := openStream(t, srv, path+tc.query, header); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", tc.name, resp.StatusCode)
		}
	}
}

// A stream of an agent that does not exist is not found, and so is one without
// task_uid of a task the agent did not report.
func TestLogsStreamOfAnUnknownTaskIsNotFound(t *testing.T) {
	_, srv := newLogsFixture(t)
	for _, path := range []string{
		"/api/v1/agents/nobody/tasks/task-1/logs/stream?task_uid=uid-1",
		"/api/v1/agents/agent-1/tasks/missing/logs/stream",
	} {
		if resp, _ := openStream(t, srv, path, nil); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", path, resp.StatusCode)
		}
	}
}

// A stream with nothing to send writes a keepalive comment every keepalive
// interval.
func TestLogsStreamSendsKeepaliveWhenIdle(t *testing.T) {
	withLogKeepalive(t, 50*time.Millisecond)
	_, srv := newLogsFixture(t)
	_, frames := openStream(t, srv, "/api/v1/agents/agent-1/tasks/task-1/logs/stream", nil)
	select {
	case frame := <-frames:
		if frame.comment != "keepalive" {
			t.Fatalf("an idle stream sent %+v, want the keepalive comment", frame)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no keepalive within 5s")
	}
}

// Drain ends the open task log streams, as the UI listener starts to shut
// down, and a stream opened after it ends at once.
func TestLogsStreamEndsWhenDrained(t *testing.T) {
	f, srv := newLogsFixture(t)
	const path = "/api/v1/agents/agent-1/tasks/task-1/logs/stream"
	_, frames := openStream(t, srv, path, nil)
	f.api.Drain()
	waitEnded(t, frames)
	_, again := openStream(t, srv, path, nil)
	waitEnded(t, again)
}

// A stream checks the viewer's access again every keepalive interval and ends
// once the check fails.
func TestLogsStreamEndsWhenAccessIsLost(t *testing.T) {
	withLogKeepalive(t, 50*time.Millisecond)
	f, srv := newLogsFixture(t)
	_, frames := openStream(t, srv, "/api/v1/agents/agent-1/tasks/task-1/logs/stream", nil)
	f.logsDenied.Store(true)
	waitEnded(t, frames)
}

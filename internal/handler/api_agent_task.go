package handler

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	agentv1 "github.com/soltiHQ/control-plane/api/gen/solti/agent/v1"
	taskv1 "github.com/soltiHQ/control-plane/api/gen/solti/task/v1"
	restv1 "github.com/soltiHQ/control-plane/api/rest/v1"
	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/domain/wire"
	"github.com/soltiHQ/control-plane/internal/changefeed"
	"github.com/soltiHQ/control-plane/internal/event"
	"github.com/soltiHQ/control-plane/internal/service/history"
	"github.com/soltiHQ/control-plane/internal/storage"
	"github.com/soltiHQ/control-plane/internal/transport/http/responder"
	"github.com/soltiHQ/control-plane/internal/transport/http/response"
	"github.com/soltiHQ/control-plane/internal/transport/httpctx"
	"github.com/soltiHQ/control-plane/internal/uikit/htmx"
	"github.com/soltiHQ/control-plane/internal/uikit/policy"
	contentAgent "github.com/soltiHQ/control-plane/ui/templates/content/agent"
)

// taskRuns is how many runs of a task its detail shows, the newest.
const taskRuns = 50

// AgentTaskDetail answers a task the agent reported, with the rollout that
// manages it, and the runs of it the archive holds: those of the agent, the
// task's name and its UID, the newest taskRuns. An unknown agent, and a task
// the agent did not report, are 404.
func (a *API) AgentTaskDetail(w http.ResponseWriter, r *http.Request) {
	mode := httpctx.ModeFromRequest(r)
	agentID, name := r.PathValue("id"), r.PathValue("taskID")
	if _, err := a.agentSVC.Get(r.Context(), agentID); err != nil {
		if !errors.Is(err, storage.ErrNotFound) {
			a.logger.Error().Err(err).Str("agent_id", agentID).Msg("agent task: agent lookup failed")
		}
		response.FromError(w, r, mode, err)
		return
	}
	views, err := a.agentTasks(r.Context(), agentID)
	if err != nil {
		a.logger.Error().Err(err).Str("agent_id", agentID).Msg("agent task: read failed")
		response.FromError(w, r, mode, err)
		return
	}
	var detail restv1.AgentTaskDetail
	found := false
	for _, t := range slices.Concat(views.mine, views.orphans) {
		if t.ID == name {
			detail.Task, found = t, true
			break
		}
	}
	if !found {
		response.NotFound(w, r, mode)
		return
	}
	detail.Runs = []restv1.AgentTaskRun{}
	if detail.Task.UID != "" {
		page, err := a.historySVC.List(r.Context(), history.ListQuery{
			Limit:    taskRuns,
			Criteria: storage.ExecutionQueryCriteria{AgentID: agentID, TaskName: name, TaskUID: detail.Task.UID},
		})
		if err != nil {
			a.logger.Error().Err(err).Str("agent_id", agentID).Str("task", name).Msg("agent task: run history read failed")
			response.FromError(w, r, mode, err)
			return
		}
		for _, rec := range page.Items {
			detail.Runs = append(detail.Runs, wire.ExecutionToTaskRun(rec))
		}
	}
	response.OK(w, r, mode, &responder.View{
		Data:      detail,
		Component: contentAgent.TaskExecution(agentID, detail.Task, detail.Runs, policy.BuildAgentDetail(a.identity(r))),
	})
}

// AgentTaskCancel ends the current run of a task podium manages on the agent:
// it raises the cancel epoch of the agent's rollout of the task, which the agent
// applies from its next poll (desired.Service.CancelTask). The run history
// stays. A task without such a rollout, which podium does not manage, and an
// unknown agent are 404, and a store that cannot issue revisions yet, without
// its store meta, 503.
func (a *API) AgentTaskCancel(w http.ResponseWriter, r *http.Request) {
	mode := httpctx.ModeFromRequest(r)
	agentID, name := r.PathValue("id"), r.PathValue("taskID")
	if err := a.desiredSVC.CancelTask(r.Context(), agentID, name); err != nil {
		if !errors.Is(err, storage.ErrNotFound) {
			a.failure(err).Str("agent_id", agentID).Str("task", name).Msg("agent task cancel failed")
		}
		response.FromError(w, r, mode, err)
		return
	}
	a.logger.Info().Str("agent_id", agentID).Str("task", name).Str("by", a.actor(r)).Msg("agent task cancel requested")
	htmx.Trigger(w, event.RefreshAgents)
	a.hub.Notify(event.RefreshAgents)
	response.NoContent(w, r)
}

// streamKeepalive is how long a task log stream may stay silent before it
// writes an SSE comment: changefeed.Recheck, the longest it waits before it
// reads the logs again. A reverse proxy closes a connection it sees no bytes on
// (nginx proxy_read_timeout defaults to 60s); EventSource ignores comments. It
// is also how often the stream re-checks access, and half the time a write may
// take. It must be positive; tests shorten it. The event stream keeps its own
// copy: internal/event streamKeepalive.
var streamKeepalive = changefeed.Recheck

// sseKeepalive is the comment a silent task log stream writes.
const sseKeepalive = ": keepalive\n\n"

// logFrameJSON encodes the record of a log stream frame.
var logFrameJSON = protojson.MarshalOptions{EmitUnpopulated: true}

// logStreamStart is the bytes, by model.LogRecord.Size, of the newest records
// that a log stream opened afresh sends first: about what the log viewer of the
// browser keeps (ui/static/js/control-plane.js), which drops the older lines.
const logStreamStart = 256 << 10

// AgentTaskLogsStream streams, as Server-Sent Events, the stored task logs of
// one incarnation of a task of an agent: task_uid, or without it the one the
// agent last reported of the task. It sends the records after the one the
// client holds, the Last-Event-ID an EventSource sends as it reconnects, else
// after_id, after_id=0 being the first; a stream opened with neither sends the
// newest records whose bytes stay within logStreamStart, the newest one
// whatever its size (logs.Service.TailStart). Then it follows the records
// appended while it is open. It watches the agent's logs (changefeed.LogsKey)
// before each read, so that a record appended after the read wakes it, and
// reads again at least every changefeed.Recheck, as a notification can be
// lost.
//
// Frame format: `id: <record ID>\ndata: <protojson agentv1.LogRecord>\n\n`.
//
// Before every write the stream sets the write deadline of its connection to
// 2×streamKeepalive ahead: the server's write timeout does not end it, but a
// client whose write blocks, that is, whose buffers are full, is dropped. It
// writes a keepalive comment after streamKeepalive without output and, every
// streamKeepalive whether it wrote or not, re-checks the viewer's access with
// logAccess (the session, the user and AgentsGet, like the route): a failed
// check, or one that cannot be made, ends the stream. EventSource then
// reconnects through authentication, which answers 401 or 403, or 503 if the
// store is unavailable. A read of the logs that fails ends the stream too, and
// so does Drain.
//
// An unknown agent, and without task_uid a task the agent did not report, are
// 404; a Last-Event-ID or an after_id that is no record ID is 400.
func (a *API) AgentTaskLogsStream(w http.ResponseWriter, r *http.Request) {
	mode := httpctx.ModeFromRequest(r)
	agentID, name := r.PathValue("id"), r.PathValue("taskID")
	after, given, ok := logsAfter(r)
	if agentID == "" || name == "" || !ok {
		response.BadRequest(w, r, mode)
		return
	}
	uid, err := a.logsIncarnation(r.Context(), agentID, name, r.URL.Query().Get("task_uid"))
	if err == nil && !given {
		after, err = a.logsSVC.TailStart(r.Context(), agentID, uid, logStreamStart)
	}
	if err != nil {
		if !errors.Is(err, storage.ErrNotFound) {
			a.logger.Error().Err(err).Str("agent_id", agentID).Str("task", name).Msg("agent task logs: lookup failed")
		}
		response.FromError(w, r, mode, err)
		return
	}

	var (
		keepalive = streamKeepalive
		rc        = http.NewResponseController(w)
	)
	// deadline gives the next write 2×keepalive: a write at least every
	// keepalive keeps a reading client connected.
	deadline := func() error { return rc.SetWriteDeadline(time.Now().Add(2 * keepalive)) }
	// A writer whose deadline cannot be set is refused: the server would cut
	// the stream at its write timeout.
	if err := deadline(); err != nil {
		a.logger.Error().Err(err).Str("agent_id", agentID).Str("task", name).Msg("agent task logs: cannot set write deadline")
		response.Internal(w, r, mode)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	s := &logStream{
		a: a, w: w, r: r, deadline: deadline, flusher: flusher,
		agentID: agentID, name: name, uid: uid, after: after,
		keepalive: keepalive, wrote: time.Now(), checked: time.Now(),
	}
	s.flush()

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(a.drained, cancel)()
	for ctx.Err() == nil && s.step(ctx) {
	}
}

// logsAfter returns the ID of the last record the client of a log stream holds:
// the Last-Event-ID an EventSource sends as it reconnects, else after_id; given
// is false for neither, and ok false for one that is no record ID.
func logsAfter(r *http.Request) (after uint64, given, ok bool) {
	raw := r.Header.Get("Last-Event-ID")
	if raw == "" {
		raw = r.URL.Query().Get("after_id")
	}
	if raw == "" {
		return 0, false, true
	}
	id, err := strconv.ParseUint(raw, 10, 64)
	return id, true, err == nil
}

// logsIncarnation returns the UID of the incarnation of the task name of the
// agent agentID whose logs a stream sends: uid when given, else the one the
// agent last reported. An unknown agent, and without uid a task the agent did
// not report with a UID, are storage.ErrNotFound.
func (a *API) logsIncarnation(ctx context.Context, agentID, name, uid string) (string, error) {
	if _, err := a.agentSVC.Get(ctx, agentID); err != nil {
		return "", err
	}
	if uid != "" {
		return uid, nil
	}
	tasks, err := a.agentSVC.Tasks(ctx, agentID)
	if err != nil {
		return "", err
	}
	for _, t := range tasks {
		if t.Name() == name && t.UID() != "" {
			return t.UID(), nil
		}
	}
	return "", storage.ErrNotFound
}

// logStream is an open task log stream: where it writes, the incarnation of
// the task it sends, the ID of the last record it sent, and when it last wrote
// and checked access.
type logStream struct {
	a        *API
	w        io.Writer
	r        *http.Request
	deadline func() error
	flusher  http.Flusher

	agentID, name, uid string
	after              uint64

	keepalive      time.Duration
	wrote, checked time.Time
}

// step watches the agent's logs, reads the records after s.after and sends
// them, or, when there are none, waits for more; it reports whether the stream
// goes on. Its watch ends with it.
func (s *logStream) step(ctx context.Context) bool {
	watch := s.a.feed.Watch(changefeed.LogsKey(s.agentID))
	defer watch.Stop()
	recs, err := s.a.logsSVC.Tail(ctx, s.agentID, s.uid, s.after, storage.MaxLogLimit)
	if err != nil {
		if ctx.Err() == nil {
			s.a.logger.Warn().Err(err).Str("agent_id", s.agentID).Str("task", s.name).Msg("agent task logs: read failed, stream ended")
		}
		return false
	}
	for _, rec := range recs {
		if !s.send(rec) {
			return false
		}
	}
	if now := time.Now(); now.Sub(s.checked) >= s.keepalive {
		if err := s.a.logAccess(s.r); err != nil {
			s.a.logger.Debug().Err(err).Str("agent_id", s.agentID).Str("task", s.name).Msg("agent task logs: access lost, stream ended")
			return false
		}
		s.checked = now
	}
	if len(recs) > 0 {
		s.flush()
		return true
	}
	if time.Since(s.wrote) >= s.keepalive {
		if !s.write(sseKeepalive) {
			return false
		}
		s.flush()
	}
	watch.Wait(ctx, min(changefeed.Recheck, s.keepalive-time.Since(s.wrote), s.keepalive-time.Since(s.checked)))
	return true
}

// send writes rec as a frame, unless it belongs to another task, and moves the
// stream past it; it reports whether the write succeeded.
func (s *logStream) send(rec *model.LogRecord) bool {
	s.after = rec.ID()
	if rec.TaskName() != s.name {
		return true
	}
	payload, err := logFrameJSON.Marshal(logRecordProto(rec))
	if err != nil {
		s.a.logger.Debug().Err(err).Str("agent_id", s.agentID).Uint64("record", rec.ID()).Msg("agent task logs: record not encoded, skipped")
		return true
	}
	return s.write("id: " + strconv.FormatUint(rec.ID(), 10) + "\ndata: " + string(payload) + "\n\n")
}

// write writes frame within the write deadline; it reports whether it could.
func (s *logStream) write(frame string) bool {
	if s.deadline() != nil {
		return false
	}
	if _, err := io.WriteString(s.w, frame); err != nil {
		return false
	}
	s.wrote = time.Now()
	return true
}

func (s *logStream) flush() {
	if s.flusher != nil {
		s.flusher.Flush()
	}
}

// logRecordProto returns rec as the agent uploaded it, the inverse of
// logRecords.
func logRecordProto(rec *model.LogRecord) *agentv1.LogRecord {
	out := &agentv1.LogRecord{TaskName: rec.TaskName(), TaskUid: rec.TaskUID()}
	switch rec.Kind() {
	case model.LogChunk:
		out.Kind = &agentv1.LogRecord_Chunk{Chunk: &taskv1.OutputChunk{
			Generation: rec.Generation(), Attempt: rec.Attempt(), Stream: taskv1.OutputStreamKind(rec.Stream()),
			Seq: rec.Seq(), Ts: rec.TsMs(), Line: rec.Line(), Truncated: rec.Truncated(),
		}}
	case model.LogRunStarted:
		out.Kind = &agentv1.LogRecord_RunStarted{RunStarted: &taskv1.RunStarted{
			Generation: rec.Generation(), Attempt: rec.Attempt(), StartedAt: rec.TsMs(),
		}}
	case model.LogRunFinished:
		out.Kind = &agentv1.LogRecord_RunFinished{RunFinished: &taskv1.RunFinished{
			Generation: rec.Generation(), Attempt: rec.Attempt(), ExitCode: rec.ExitCode(), FinishedAt: rec.TsMs(),
		}}
	case model.LogLagged:
		out.Kind = &agentv1.LogRecord_Lagged{Lagged: &taskv1.Lagged{Skipped: rec.Skipped(), SkippedBytes: rec.SkippedBytes()}}
	}
	return out
}

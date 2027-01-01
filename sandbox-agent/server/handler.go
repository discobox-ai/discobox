package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	sandboxapi "github.com/discobox-ai/discobox/api/sandboxgen"
	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/pkg/programstatus"
	"github.com/discobox-ai/discobox/pkg/provisionspec"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/sandboxmeta"
	"github.com/discobox-ai/discobox/sandbox-agent/agentstatus"
	"github.com/discobox-ai/discobox/sandbox-agent/autostop"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/files"
	"github.com/discobox-ai/discobox/sandbox-agent/intake"
	"github.com/discobox-ai/discobox/sandbox-agent/meta"
	"github.com/discobox-ai/discobox/sandbox-agent/monitors"
	"github.com/discobox-ai/discobox/sandbox-agent/oomwatch"
	"github.com/discobox-ai/discobox/sandbox-agent/ports"
	"github.com/discobox-ai/discobox/sandbox-agent/provision"
	"github.com/discobox-ai/discobox/sandbox-agent/rawsecrets"
	"github.com/discobox-ai/discobox/sandbox-agent/resources"
	"github.com/discobox-ai/discobox/sandbox-agent/services"
	"github.com/discobox-ai/discobox/sandbox-agent/sourceconverge"
	"github.com/discobox-ai/discobox/sandbox-agent/statuswait"
	"github.com/discobox-ai/discobox/sandbox-agent/store"
	"github.com/discobox-ai/discobox/sandbox-agent/terminal"
	"github.com/discobox-ai/x/pkg/sharedrun"
	"github.com/go-faster/jx"
)

type handler struct {
	// statusRuns is the one status computation in flight, which the status
	// polls that overlap it share.
	statusRuns        sharedrun.Group[*sandboxapi.SandboxAgentStatusResponse]
	identity          Identity
	execs             *execs.Manager
	terminals         *terminal.Service
	services          *services.Manager
	tools             toolDirs
	store             terminalStore
	resourceSampler   resources.Sampler
	resourceInterval  time.Duration
	resourceRetention int
	sources           []sandboxconfig.Source
	execUser          *execs.User
	ports             *ports.Watcher
	// oomKills records the kernel's out-of-memory kills in the sandbox (ADR
	// 26-12-01-242 §2). Nil on darwin, which has neither cgroups nor the
	// kernel log they are read from.
	oomKills *oomwatch.Watcher
	autostop *autostop.Policy
	// meta is the sandbox's meta file (ADR 0136), nil when the sandbox user's
	// home did not resolve.
	meta *meta.File
	// runtimeConfig is the pool's runtime-config intake (ADR 0126 §3), nil
	// when the sandbox was started without one.
	runtimeConfig         *intake.Intake
	liveRuntimeConfig     chan struct{}
	liveRuntimeConfigOnce sync.Once
	// rawSecrets is told the raw secrets each applied document names
	// (ADR 26-10-27-840 §3).
	rawSecrets *rawsecrets.Holder
	// sourceConverger clones the sources the applied document names (ADR
	// 0126 §4), nil when the handler was built without one.
	sourceConverger *sourceconverge.Converger
	// provision is the box's provisioning this boot; nil reports none.
	provision *provision.Tracker
	// provisionLogs is where its features' logs are.
	provisionLogs string
	// provisionLogPoll is how often a followed provisioning log is read
	// for new lines and the document for a change; zero is a quarter second.
	provisionLogPoll time.Duration
	// provisionLogPing is how long a followed provisioning log goes without
	// a write before it is sent a ping; zero is sse.PingEvery.
	provisionLogPing time.Duration
	// watchLive is how often a watch reads what its running execs' programs
	// show; zero is defaultWatchLive. watchSpacing is the least time between
	// two of its execs events; zero is defaultWatchSpacing. watchPing is how
	// long it goes without a write before it is sent a ping; zero is
	// sse.PingEvery.
	watchLive, watchSpacing, watchPing time.Duration
	// files is the files API (ADR 26-10-22-499), nil when its helper cannot
	// be found.
	files *files.Service
	// clearCaches empties the sandbox's caches (Config.ClearCaches).
	clearCaches func() ([]string, error)
	// reprovision runs the failed features again (Config.Reprovision).
	reprovision func() provisionspec.Status
	// runtimeConfigMu makes applying a delivered document and setting the
	// idle timeout it carries one step (PutSandboxRuntimeConfig).
	runtimeConfigMu sync.Mutex
}

type terminalStore interface {
	ListEvents(context.Context, store.ExecEventFilter) ([]store.Event, error)
	RecordResourceSample(context.Context, store.ResourceSample, int) (store.ResourceSample, error)
	ListResourceSamples(context.Context, string, int) ([]store.ResourceSample, error)
	ListHarnessHooks(context.Context, store.HarnessHookFilter) ([]store.HarnessHookRecord, error)
	FirstHarnessHookSince(context.Context, string, time.Time, []string) (*store.HarnessHookRecord, error)
	HarnessHookSignal() <-chan struct{}
	HarnessHookResumePoint() time.Time
	ExecSignal() <-chan struct{}
}

func (h *handler) AttachSandboxExec(context.Context, sandboxapi.AttachSandboxExecParams) (*sandboxapi.AttachSandboxExecSwitchingProtocols, error) {
	return nil, statusError{status: http.StatusNotImplemented, message: "sandbox exec attach is not implemented by generated handler"}
}

// AttachSandboxExecOnce is served by the chi route ahead of the generated
// server (see oneShotExecHTTP), which streams the request body to the exec's
// stdin rather than buffering it through a generated model.
func (h *handler) AttachSandboxExecOnce(context.Context, sandboxapi.AttachSandboxExecOnceReq, sandboxapi.AttachSandboxExecOnceParams) (sandboxapi.AttachSandboxExecOnceOK, error) {
	return sandboxapi.AttachSandboxExecOnceOK{}, statusError{status: http.StatusNotImplemented, message: "sandbox exec one-shot attach is not implemented by generated handler"}
}

// terminalReadyTimeout bounds how long a caller waits for a terminal to be
// launched or revived, installed and started after provisioning — the sandbox-agent's own tier of
// the readiness wait (ADR 0039). It sits inside the tiers above it so that a
// harness that cannot install is reported as exactly that, rather than as a
// generic control-plane deadline.
//
// It covers a revive as much as a first launch: since ADR 0038 both do the same
// work, and a client attaching to a dead terminal waits for exactly the same
// install and start.
//
// It bounds the caller's wait only. The primary launch itself is detached (see
// terminal.Service.ensurePrimary), so a caller giving up here never aborts an
// install that other waiters, or the boot launch, are still relying on.
const terminalReadyTimeout = 90 * time.Second

// resolveExecID maps the virtual primary exec id to the sandbox's primary
// terminal, and revives a dead terminal addressed by its own id (ADR 0038): a
// terminal's exec id is its durable identity, so attach/start on an ended
// terminal resumes it in place rather than addressing a dead record
// (terminal.Relaunches). Plain (non-terminal) exec ids pass through unchanged. Use it for attach/start,
// where resuming is the goal.
//
// A launch it begins is caller's.
func (h *handler) resolveExecID(ctx context.Context, caller execcaller.Caller, execID string) (string, error) {
	// Provisioning waits for its outcome on the request context, before the startup
	// budget. A live terminal remains usable while a new run provisions.
	needsLaunch := execID == terminal.PrimaryExecID
	if needsLaunch {
		if current, ok := h.terminals.CurrentPrimary(ctx); ok && current.Status == execs.StatusRunning {
			needsLaunch = false
		}
	} else if current, ok := h.execs.Get(ctx, execID); ok {
		needsLaunch = h.terminals.Relaunches(current)
	}
	if needsLaunch && h.provision != nil {
		if err := h.provision.AwaitReady(ctx); err != nil {
			return "", err
		}
	}
	// Both branches below can launch or revive a terminal, which is the work
	// the readiness budget exists to bound. An id that passes through unchanged
	// waits for nothing, so the deadline costs it nothing.
	ctx, cancel := context.WithTimeout(ctx, terminalReadyTimeout)
	defer cancel()
	if execID == terminal.PrimaryExecID {
		exec, err := h.terminals.ResolvePrimary(ctx, caller)
		if err != nil {
			return "", err
		}
		return exec.ID, nil
	}
	if exec, ok := h.execs.Get(ctx, execID); ok && terminal.HarnessID(exec) != "" && exec.Status.Ended() {
		if _, err := h.terminals.Revive(ctx, caller, execID); err != nil {
			return "", err
		}
	}
	return execID, nil
}

// resolveExecIDReadOnly maps the virtual primary exec id to the current primary
// terminal without relaunching it. Use it for status reads so a client's attach
// done-check observes a real exit instead of triggering a resume.
func (h *handler) resolveExecIDReadOnly(ctx context.Context, execID string) (string, error) {
	if execID != terminal.PrimaryExecID {
		return execID, nil
	}
	exec, ok := h.terminals.CurrentPrimary(ctx)
	if !ok {
		message := "discobox primary terminal is not available; it may still be preparing; retry or attach to start it"
		if h.provision != nil && h.provision.Status().Error != "" {
			message = "discobox preparation failed: " + h.provision.Status().Error
		}
		return "", statusError{status: http.StatusConflict, message: message}
	}
	return exec.ID, nil
}

// attachExecHTTP proxies a websocket attach to the exec shim. replay=true (used
// by terminal clients) replays the shim's buffered output on connect.
func (h *handler) attachExecHTTP(w http.ResponseWriter, r *http.Request, execID string) {
	replay, _ := strconv.ParseBool(r.URL.Query().Get("replay"))
	execID, err := h.resolveExecID(r.Context(), requestCaller(r.Context()), execID)
	if err != nil {
		writeExecResolveError(w, err)
		return
	}
	// A client for as long as it is attached, and its leaving is activity:
	// held here rather than left to the shim's count, which ends with the
	// exec (ADR 0108 §2).
	release := h.autostop.Hold("attach to exec " + execID)
	if err := h.execs.Attach(r.Context(), requestCaller(r.Context()), w, r, execID, replay, release); err != nil {
		h.writeAttachError(r.Context(), w, execID, err)
	}
}

// writeAttachError answers an attach, or a one-shot's, that could not
// connect: an exec that is gone is not found, and one whose session ended is
// a conflict.
func (h *handler) writeAttachError(ctx context.Context, w http.ResponseWriter, execID string, err error) {
	switch {
	case errors.Is(err, execs.ErrNotFound):
		writeJSON(w, http.StatusNotFound, sandboxapi.ErrorResponse{Error: "sandbox exec not found"})
	case errors.Is(err, execs.ErrSessionGone):
		writeJSON(w, http.StatusConflict, sandboxapi.ErrorResponse{Error: h.sessionGoneMessage(ctx, execID)})
	default:
		writeJSON(w, http.StatusInternalServerError, sandboxapi.ErrorResponse{Error: err.Error()})
	}
}

// sessionGoneMessage explains an attach to an exec whose session has ended,
// and points at the recovery: a terminal that relaunches revives under its own
// id on the next attach (ADR 0038) — reaching here means this one's revive
// failed — while a plain exec has to be recreated.
func (h *handler) sessionGoneMessage(ctx context.Context, execID string) string {
	message := "sandbox exec " + execID + " has ended"
	exec, ok := h.execs.Get(ctx, execID)
	if ok {
		if exec.ExitCode != nil {
			message += fmt.Sprintf(" with exit code %d", *exec.ExitCode)
		}
		if detail := strings.TrimSpace(exec.Error); detail != "" {
			message += " (" + detail + ")"
		}
	}
	message += " and its session is no longer available to attach"
	if !ok || terminal.HarnessID(exec) == "" {
		return message + "; create a new exec to run it again"
	}
	return message + "; attach it again to relaunch it"
}

// oneShotExecHTTP runs a prepared exec to completion in a single request: the
// request body is its stdin, and the response body is everything it emitted.
//
// This is the non-interactive counterpart to the websocket attach, for callers
// that just want to feed a command bytes and read its output. It starts the exec
// itself, so callers must not have started it: an attach has to be in place
// before the process runs, or its output is lost. The exit status is read from
// the exec record afterward rather than encoded here — the body is the output as
// the exec produced it, nothing more.
func (h *handler) oneShotExecHTTP(w http.ResponseWriter, r *http.Request, execID string) {
	execID, err := h.resolveExecID(r.Context(), requestCaller(r.Context()), execID)
	if err != nil {
		writeExecResolveError(w, err)
		return
	}
	release := h.autostop.Hold("one-shot attach to exec " + execID)
	defer release()
	stdin, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxOneShotStdinBytes))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, sandboxapi.ErrorResponse{Error: "read request body: " + err.Error()})
		return
	}
	// The attach must be fully connected before the process starts: output is
	// broadcast as it happens, and a fast command finishes (and broadcasts its
	// exit) before a late attacher would register, losing it. Connect first,
	// start second, then run the attach to completion.
	oneShot, err := h.execs.ConnectOneShot(r.Context(), requestCaller(r.Context()), execID)
	if err != nil {
		h.writeAttachError(r.Context(), w, execID, err)
		return
	}
	defer oneShot.Close()
	if _, err := h.startExec(r.Context(), requestCaller(r.Context()), execID); err != nil {
		if errors.Is(err, execs.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, sandboxapi.ErrorResponse{Error: "sandbox exec not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, sandboxapi.ErrorResponse{Error: err.Error()})
		return
	}
	out, err := oneShot.Run(r.Context(), stdin)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, sandboxapi.ErrorResponse{Error: err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}

// maxOneShotStdinBytes bounds a one-shot exec's stdin, matching the shim's
// per-frame payload ceiling.
const maxOneShotStdinBytes = 16 * 1024 * 1024

// writeExecResolveError renders a resolve failure as 404 for a missing primary
// or 500 otherwise.
func writeExecResolveError(w http.ResponseWriter, err error) {
	if errors.Is(err, execs.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, sandboxapi.ErrorResponse{Error: "sandbox exec not found"})
		return
	}
	writeJSON(w, http.StatusInternalServerError, sandboxapi.ErrorResponse{Error: err.Error()})
}

// execResolveStatusError is the generated-handler counterpart of
// writeExecResolveError.
func execResolveStatusError(err error) error {
	var status statusError
	if errors.As(err, &status) {
		return status
	}
	if errors.Is(err, execs.ErrNotFound) {
		return statusError{status: http.StatusNotFound, message: "sandbox exec not found"}
	}
	return statusError{status: http.StatusInternalServerError, message: err.Error()}
}

func (h *handler) startExecHTTP(w http.ResponseWriter, r *http.Request, execID string) {
	execID, err := h.resolveExecID(r.Context(), requestCaller(r.Context()), execID)
	if err != nil {
		writeExecResolveError(w, err)
		return
	}
	exec, err := h.startExec(r.Context(), requestCaller(r.Context()), execID)
	if err != nil {
		if errors.Is(err, execs.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, sandboxapi.ErrorResponse{Error: "sandbox exec not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, sandboxapi.ErrorResponse{Error: err.Error()})
		return
	}
	out := h.sandboxExec(exec)
	writeJSON(w, http.StatusOK, &out)
}

// agentMetadata are the metadata keys the agent tags its own execs with and
// knows them by afterwards. What it then does to such an exec it records as its
// own, for a reason read from them, so a client that could set one would have
// the agent recorded for what the client did (ADR 26-12-21-903 §1).
var agentMetadata = []string{
	terminal.MetadataHarnessID, terminal.MetadataPrimary,
	services.MetadataServiceID, services.MetadataServiceName,
	monitors.MetadataMonitorID, monitors.MetadataMonitorName, monitors.MetadataMonitorInstance,
}

// CreateSandboxExec creates a plain exec (command) or, when harnessId is set, an
// harness terminal (an exec created in harness mode via the terminal layer).
func (h *handler) CreateSandboxExec(ctx context.Context, req *sandboxapi.CreateSandboxExecRequest, _ sandboxapi.CreateSandboxExecParams) (*sandboxapi.CreateSandboxExecResponse, error) {
	if req == nil {
		req = &sandboxapi.CreateSandboxExecRequest{}
	}
	for _, key := range agentMetadata {
		if _, ok := req.Metadata.Or(nil)[key]; ok {
			return nil, statusError{status: http.StatusBadRequest, message: fmt.Sprintf("metadata key %q is the sandbox agent's own; no request may set it", key)}
		}
	}
	harnessID := strings.TrimSpace(req.HarnessId.Or(""))
	shell := req.Shell.Or(false)
	if shell && (harnessID != "" || len(req.Command) > 0) {
		return nil, statusError{status: http.StatusBadRequest, message: "shell is mutually exclusive with command and harnessId"}
	}
	// A prompt is a harness terminal's alone: a plain exec takes its
	// arguments in command, and a shell has no harness to give it to.
	if req.Prompt.Or("") != "" && (shell || len(req.Command) > 0) {
		return nil, statusError{status: http.StatusBadRequest, message: "prompt is for a harness terminal; it is mutually exclusive with command and shell"}
	}
	// A shell exec is a plain exec whose command the sandbox resolves, not a
	// harness terminal: an empty command only means "run the harness" when the
	// caller did not ask for a shell.
	if !shell && (harnessID != "" || len(req.Command) == 0) {
		if h.provision != nil {
			if err := h.provision.AwaitReady(ctx); err != nil {
				return nil, statusError{status: http.StatusConflict, message: "discobox preparation failed: " + err.Error()}
			}
		}
		waiting, cancel := context.WithTimeout(ctx, terminalReadyTimeout)
		defer cancel()
		created, err := h.terminals.Create(waiting, requestCaller(ctx), terminal.CreateRequest{
			HarnessID: harnessID,
			Prompt:    req.Prompt.Or(""),
			Workdir:   req.Workdir.Or(""),
			Env:       stringMap(req.Env.Or(nil)),
			Metadata:  stringMap(req.Metadata.Or(nil)),
			Rows:      uint16(req.Rows.Or(0)),
			Cols:      uint16(req.Cols.Or(0)),
		})
		if err != nil {
			if created.ID != "" && created.Status == execs.StatusFailed {
				return nil, statusError{status: http.StatusInternalServerError, message: err.Error()}
			}
			return nil, statusError{status: http.StatusBadRequest, message: err.Error()}
		}
		return &sandboxapi.CreateSandboxExecResponse{Exec: h.sandboxExec(created)}, nil
	}
	// Commands and login shells need the provisioned user environment too.
	// Wait before creating any exec record so cancellation leaves no phantom.
	if h.provision != nil {
		if err := h.provision.AwaitReady(ctx); err != nil {
			message := "discobox preparation failed: " + err.Error()
			if ctx.Err() != nil {
				message = "discobox is still preparing; retry when preparation finishes"
			}
			return nil, statusError{status: http.StatusConflict, message: message}
		}
	}
	created, err := h.execs.Create(ctx, requestCaller(ctx), execs.CreateRequest{
		Command:          append([]string{}, req.Command...),
		Shell:            shell,
		ShellCommandLine: req.ShellCommandLine.Or(""),
		Workdir:          req.Workdir.Or(""),
		Env:              stringMap(req.Env.Or(nil)),
		User:             execUserFromAPI(req.User),
		TTY:              req.Tty.Or(false),
		Rows:             uint16(req.Rows.Or(0)),
		Cols:             uint16(req.Cols.Or(0)),
		Metadata:         stringMap(req.Metadata.Or(nil)),
	})
	if err != nil {
		if created.ID != "" && created.Status == execs.StatusFailed {
			return nil, statusError{status: http.StatusInternalServerError, message: err.Error()}
		}
		return nil, statusError{status: http.StatusBadRequest, message: err.Error()}
	}
	return &sandboxapi.CreateSandboxExecResponse{Exec: h.sandboxExec(created)}, nil
}

func (h *handler) DeleteSandboxExec(ctx context.Context, params sandboxapi.DeleteSandboxExecParams) error {
	execID, err := h.resolveExecIDReadOnly(ctx, params.ExecId)
	if err != nil {
		return execResolveStatusError(err)
	}
	// Through the terminal layer, which also removes the prompt file a
	// terminal started on; for a plain exec there is none.
	remove := h.execs.Delete
	if h.terminals != nil {
		remove = h.terminals.Delete
	}
	if err := remove(ctx, requestCaller(ctx), execID); err != nil {
		if errors.Is(err, execs.ErrNotFound) {
			return statusError{status: http.StatusNotFound, message: "sandbox exec not found"}
		}
		return statusError{status: http.StatusInternalServerError, message: err.Error()}
	}
	return nil
}

func (h *handler) GetSandboxExec(ctx context.Context, params sandboxapi.GetSandboxExecParams) (*sandboxapi.SandboxExec, error) {
	execID, err := h.resolveExecIDReadOnly(ctx, params.ExecId)
	if err != nil {
		return nil, execResolveStatusError(err)
	}
	exec, ok := h.execs.Get(ctx, execID)
	if !ok {
		return nil, statusError{status: http.StatusNotFound, message: "sandbox exec not found"}
	}
	out := h.sandboxExec(exec)
	return &out, nil
}

func (h *handler) startExec(ctx context.Context, caller execcaller.Caller, id string) (execs.Exec, error) {
	if existing, ok := h.execs.Get(ctx, id); ok && terminal.HarnessID(existing) != "" {
		return h.terminals.Start(ctx, caller, existing)
	}
	return h.execs.Start(ctx, caller, id)
}

func (h *handler) StartSandboxExec(ctx context.Context, params sandboxapi.StartSandboxExecParams) (*sandboxapi.SandboxExec, error) {
	execID, err := h.resolveExecID(ctx, requestCaller(ctx), params.ExecId)
	if err != nil {
		return nil, execResolveStatusError(err)
	}
	exec, err := h.startExec(ctx, requestCaller(ctx), execID)
	if err != nil {
		if errors.Is(err, execs.ErrNotFound) {
			return nil, statusError{status: http.StatusNotFound, message: "sandbox exec not found"}
		}
		return nil, statusError{status: http.StatusInternalServerError, message: err.Error()}
	}
	out := h.sandboxExec(exec)
	return &out, nil
}

func (h *handler) ListSandboxExecs(ctx context.Context, params sandboxapi.ListSandboxExecsParams) (*sandboxapi.SandboxExecsResponse, error) {
	items := h.execs.List(ctx)
	response := sandboxapi.SandboxExecsResponse{
		Execs:        make([]sandboxapi.SandboxExec, 0, len(items)),
		CallerFilter: params.Caller,
	}
	filter, filtered := params.Caller.Get()
	unknown := 0
	for _, item := range items {
		if !item.Caller.Known() {
			unknown++
		}
		if filtered && !item.Caller.Matches(filter) {
			continue
		}
		response.Execs = append(response.Execs, h.sandboxExec(item))
	}
	if filtered {
		// So a reader looking for somebody knows how much of the listing
		// cannot say whether it was them.
		response.UnknownCallers = sandboxapi.NewOptInt(unknown)
	}
	return &response, nil
}

func (h *handler) ListSandboxExecLogs(ctx context.Context, params sandboxapi.ListSandboxExecLogsParams) (*sandboxapi.SandboxExecLogsResponse, error) {
	execID, err := h.resolveExecIDReadOnly(ctx, params.ExecId)
	if err != nil {
		return nil, execResolveStatusError(err)
	}
	entries, err := h.execs.Logs(ctx, execID)
	if err != nil {
		if errors.Is(err, execs.ErrNotFound) {
			return nil, statusError{status: http.StatusNotFound, message: "sandbox exec not found"}
		}
		return nil, statusError{status: http.StatusInternalServerError, message: err.Error()}
	}
	response := sandboxapi.SandboxExecLogsResponse{Entries: make([]sandboxapi.SandboxExecLogEntry, 0, len(entries))}
	for _, entry := range entries {
		response.Entries = append(response.Entries, sandboxExecLogEntry(entry))
	}
	return &response, nil
}

func (h *handler) ListSandboxExecEvents(ctx context.Context, params sandboxapi.ListSandboxExecEventsParams) (*sandboxapi.SandboxExecEventsResponse, error) {
	execID, err := h.resolveExecIDReadOnly(ctx, params.ExecId)
	if err != nil {
		return nil, execResolveStatusError(err)
	}
	if _, ok := h.execs.Get(ctx, execID); !ok {
		return nil, statusError{status: http.StatusNotFound, message: "sandbox exec not found"}
	}
	events, err := h.listEvents(ctx, store.ExecEventFilter{ExecID: execID, Caller: params.Caller.Or(""), Limit: params.Limit.Or(100)})
	if err != nil {
		return nil, statusError{status: http.StatusInternalServerError, message: err.Error()}
	}
	response := sandboxapi.SandboxExecEventsResponse{Events: make([]sandboxapi.SandboxExecEvent, 0, len(events)), CallerFilter: params.Caller}
	for _, event := range events {
		response.Events = append(response.Events, sandboxExecEvent(event))
	}
	return &response, nil
}

// ListExecEvents lists lifecycle events across every exec in the sandbox. Unlike
// ListSandboxExecEvents it does not require the exec to still be known: an
// audit read asks about execs that may have ended and been removed, and their
// events outlive them in the store.
func (h *handler) ListExecEvents(ctx context.Context, params sandboxapi.ListExecEventsParams) (*sandboxapi.SandboxExecEventsResponse, error) {
	response := sandboxapi.SandboxExecEventsResponse{Events: []sandboxapi.SandboxExecEvent{}, CallerFilter: params.Caller}
	if h.store == nil {
		return &response, nil
	}
	events, err := h.store.ListEvents(ctx, store.ExecEventFilter{
		ID:        params.ID.Or(""),
		ExecID:    params.ExecId.Or(""),
		Type:      params.Type.Or(""),
		Caller:    params.Caller.Or(""),
		Since:     params.Since.Or(time.Time{}),
		Until:     params.Until.Or(time.Time{}),
		Ascending: params.Order.Or(sandboxapi.ListExecEventsOrderDesc) == sandboxapi.ListExecEventsOrderAsc,
		Limit:     params.Limit.Or(100),
	})
	if err != nil {
		return nil, statusError{status: http.StatusInternalServerError, message: err.Error()}
	}
	for _, event := range events {
		response.Events = append(response.Events, sandboxExecEvent(event))
	}
	return &response, nil
}

func (h *handler) GetSandboxExecResources(ctx context.Context, params sandboxapi.GetSandboxExecResourcesParams) (*sandboxapi.ResourceSnapshot, error) {
	sample, err := h.collectResourceSample(ctx, params.ExecId)
	if err != nil {
		if errors.Is(err, execs.ErrNotFound) {
			return nil, statusError{status: http.StatusNotFound, message: "sandbox exec not found"}
		}
		return nil, statusError{status: http.StatusInternalServerError, message: err.Error()}
	}
	return resourceSnapshot(sample), nil
}

func (h *handler) ListSandboxExecResourceHistory(ctx context.Context, params sandboxapi.ListSandboxExecResourceHistoryParams) (*sandboxapi.ResourceHistoryResponse, error) {
	if _, ok := h.execs.Get(ctx, params.ExecId); !ok {
		return nil, statusError{status: http.StatusNotFound, message: "sandbox exec not found"}
	}
	samples, err := h.listResourceSamples(ctx, params.ExecId, params.Limit.Or(100))
	if err != nil {
		return nil, statusError{status: http.StatusInternalServerError, message: err.Error()}
	}
	response := sandboxapi.ResourceHistoryResponse{Snapshots: make([]sandboxapi.ResourceSnapshot, 0, len(samples))}
	for _, sample := range samples {
		response.Snapshots = append(response.Snapshots, *resourceSnapshot(sample))
	}
	return &response, nil
}

func (h *handler) StreamSandboxExecResources(ctx context.Context, params sandboxapi.StreamSandboxExecResourcesParams) (sandboxapi.StreamSandboxExecResourcesOK, error) {
	if _, ok := h.execs.Get(ctx, params.ExecId); !ok {
		return sandboxapi.StreamSandboxExecResourcesOK{}, statusError{status: http.StatusNotFound, message: "sandbox exec not found"}
	}
	reader, writer := io.Pipe()
	go h.writeResourceStream(ctx, writer, params.ExecId)
	return sandboxapi.StreamSandboxExecResourcesOK{Data: reader}, nil
}

func (h *handler) ListHarnessHooks(ctx context.Context, params sandboxapi.ListHarnessHooksParams) (*sandboxapi.HarnessHookLogsResponse, error) {
	if h.store == nil {
		return &sandboxapi.HarnessHookLogsResponse{}, nil
	}
	records, err := h.store.ListHarnessHooks(ctx, store.HarnessHookFilter{
		ID:         params.ID.Or(""),
		TerminalID: params.TerminalId.Or(""),
		Provider:   params.Provider.Or(""),
		Event:      params.Event.Or(""),
		Since:      params.Since.Or(time.Time{}),
		Until:      params.Until.Or(time.Time{}),
		Ascending:  params.Order.Or(sandboxapi.ListHarnessHooksOrderDesc) == sandboxapi.ListHarnessHooksOrderAsc,
		Limit:      params.Limit.Or(100),
	})
	if err != nil {
		return nil, statusError{status: http.StatusInternalServerError, message: err.Error()}
	}
	response := sandboxapi.HarnessHookLogsResponse{Hooks: make([]sandboxapi.HarnessHookLog, 0, len(records))}
	for _, record := range records {
		response.Hooks = append(response.Hooks, harnessHookLog(record))
	}
	return &response, nil
}

// WaitSandboxAgentStatus answers with the version of what wakes the pool, the
// state of the box's provisioning and its features, and its out-of-memory
// kills. It holds a caller that names the current one until either changes
// (ADR 26-11-03-815 §2, ADR 26-11-11-560 §6, ADR 26-12-01-242 §3). Neither a
// harness change (ADR 26-12-18-506 §1) nor a port (ADR 26-12-31-025 §6) wakes
// the pool, which reports neither. The hold is the agent's to bound, and the
// request's context ends it early when the pool hangs up. The field keeps its
// ports name so a pool and agent upgraded apart still read each other.
func (h *handler) WaitSandboxAgentStatus(ctx context.Context, params sandboxapi.WaitSandboxAgentStatusParams) (*sandboxapi.SandboxAgentStatusWaitResponse, error) {
	version := statuswait.Wait(ctx, params.After.Or(""), statuswait.Hold, h.provision.Changes(), h.oomKills.Changes())
	return &sandboxapi.SandboxAgentStatusWaitResponse{PortsVersion: version}, nil
}

// GetSandboxAgentStatus computes git/session/connection status fresh on every
// call: sandbox-agent never caches or pushes this on its own initiative, it
// only ever answers inbound authenticated requests (see ADR 0030). Listening
// ports are the exception — they are read from the standing watcher's snapshot,
// because establishing what a port speaks means connecting to it and that is
// not something to redo on every poll (ADR 0046).
//
// One computation runs at a time, shared by the polls that overlap it, and it
// is canceled once they have all gone. The pool polls on a deadline, and a
// computation that outlasted it would otherwise still be running when the
// next poll started another beside it, each slowing the other until none
// finished in time.
//
// Asked for the ports alone, it computes nothing: a client that forwards a
// sandbox's ports asks every two seconds, and the rest runs git status on every
// source.
func (h *handler) GetSandboxAgentStatus(ctx context.Context, params sandboxapi.GetSandboxAgentStatusParams) (*sandboxapi.SandboxAgentStatusResponse, error) {
	if params.Only.Or("") == sandboxapi.GetSandboxAgentStatusOnlyPorts {
		return &sandboxapi.SandboxAgentStatusResponse{
			ObservedAt: time.Now().UTC(),
			Sources:    []sandboxapi.SandboxAgentGitSourceStatus{},
			Sessions:   []sandboxapi.SandboxAgentSessionStatus{},
			Ports:      h.listeningPorts(),
		}, nil
	}
	status, err := h.statusRuns.Do(ctx, h.agentStatus)
	if panicked, ok := errors.AsType[*sharedrun.PanicError](err); ok {
		slog.Error("sandbox agent status computation panicked", "panic", panicked.Value, "stack", string(panicked.Stack))
	}
	return status, err
}

// agentStatus is one computation of GetSandboxAgentStatus's answer. It has
// nothing to commit: stopping it part way leaves nothing half done.
func (h *handler) agentStatus(ctx context.Context, _ func() bool) (*sandboxapi.SandboxAgentStatusResponse, error) {
	observedAt := time.Now().UTC()
	sources := agentstatus.ComputeGitStatus(ctx, h.sources, h.execUser)
	var terminals []execs.Exec
	if h.terminals != nil {
		terminals = h.terminals.List(ctx)
	}
	// The meta file is read on every poll, like git status: it is the system
	// of record and the agent in the sandbox edits it directly, so this report
	// is how an edit made in here reaches the control plane's copy (ADR 0136).
	// A file that does not read reports why instead of empty meta, which the
	// control plane would take as the description cleared and every tag
	// removed. It is read before the sessions, whose primary is blocked while
	// its tags say the box is waiting (ADR 26-12-04-064 §3); a file that does
	// not read says nothing of waiting.
	var (
		meta     sandboxmeta.Meta
		metaErr  string
		taggedAt time.Time
	)
	if h.meta == nil {
		metaErr = "meta is unavailable: the sandbox user's home did not resolve"
	} else if current, tagged, err := h.meta.Read(); err != nil {
		metaErr = err.Error()
	} else {
		meta, taggedAt = current, tagged
	}
	sessions := agentstatus.ComputeSessionStatus(terminals, meta.Tags, taggedAt)
	if h.terminals != nil {
		for i := range sessions {
			sessions[i].CurrentHarnessID = h.terminals.CurrentHarnessID()
		}
	}
	response := sandboxapi.SandboxAgentStatusResponse{
		ObservedAt: observedAt,
		Sources:    make([]sandboxapi.SandboxAgentGitSourceStatus, 0, len(sources)),
		Sessions:   make([]sandboxapi.SandboxAgentSessionStatus, 0, len(sessions)),
		Ports:      h.listeningPorts(),
		Resources:  sandboxAgentResourceUsage(h.resourceSampler.Sample(ctx)),
	}
	if metaErr != "" {
		response.MetaError = sandboxapi.NewOptString(metaErr)
	} else {
		response.Meta = sandboxapi.NewOptSandboxMeta(sandboxAgentMeta(meta))
	}
	for _, source := range sources {
		response.Sources = append(response.Sources, sandboxAgentGitSourceStatus(source))
	}
	for _, session := range sessions {
		response.Sessions = append(response.Sessions, sandboxAgentSessionStatus(session))
	}
	if state, ok := h.autostop.Status(ctx); ok {
		response.Autostop = sandboxapi.NewOptSandboxAgentAutostopStatus(sandboxAgentAutostopStatus(state))
	}
	// The revision rides the poll the pool already runs, which is how it
	// converges on what was applied rather than on what it sent (ADR 0126 §3).
	if h.runtimeConfig != nil {
		response.ManagedSkillsRevision = sandboxapi.NewOptInt64(h.terminals.ManagedSkillsRevision())
		response.InstalledSkillNames = h.terminals.InstalledSkillNames()
		revision := h.runtimeConfig.Revision()
		if h.liveRuntimeConfig != nil {
			select {
			case <-h.liveRuntimeConfig:
			default:
				// Request redelivery until this process has seen the pool's
				// intent. Its kept revision could predate a stopped-box update.
				revision = 0
			}
		}
		if revision > 0 {
			response.RuntimeConfigRevision = sandboxapi.NewOptInt64(revision)
		}
	}
	// This agent takes the names of its raw secrets and asks its pool for
	// their values, so the pool may name them in a document (ADR
	// 26-10-27-840).
	response.RawSecrets = sandboxapi.NewOptBool(true)
	// It takes the per-variable secret metadata too, so the pool may send it
	// (ADR 26-12-03-730).
	response.SecretMetadata = sandboxapi.NewOptBool(true)
	// And what that metadata says of sign-ins (ADR 26-12-15-359 §5), as
	// /healthz says too.
	response.SignIns = sandboxapi.NewOptBool(true)
	response.SshIdentities = sandboxapi.NewOptBool(runtime.GOOS == "linux")
	if kills, ok := sandboxAgentOOMKills(h.oomKills.Kills(), terminals); ok {
		response.OomKills = sandboxapi.NewOptSandboxAgentOOMKills(kills)
	}
	// The box's provisioning rides it too, so the console shows a feature
	// still provisioning without entering the box (ADR 26-10-16-423 §6).
	if h.provision != nil {
		response.Provision = sandboxapi.NewOptSandboxAgentProvisionStatus(sandboxAgentProvisionStatus(h.provision.Status()))
	}
	// Per-source convergence rides the same poll: the pool waits on a source
	// being materialized before it reads its project layer (ADR 0126 §4).
	if h.sourceConverger != nil {
		response.SourceStates = sandboxAgentSourceStates(h.sourceConverger.States())
		if applied := h.sourceConverger.AppliedResets(); len(applied) > 0 {
			response.AppliedSourceResets.SetTo(sandboxapi.SandboxAgentStatusResponseAppliedSourceResets(applied))
		}
	}
	return &response, nil
}

// listeningPorts is the standing watcher's snapshot of what the sandbox serves.
func (h *handler) listeningPorts() []sandboxapi.SandboxAgentListeningPort {
	listening := h.ports.Snapshot()
	ports := make([]sandboxapi.SandboxAgentListeningPort, 0, len(listening))
	for _, port := range listening {
		ports = append(ports, sandboxAgentListeningPort(port))
	}
	return ports
}

// UpdateSandboxAgentMeta applies a change to the meta file and answers with
// what it holds afterwards, stamped on this sandbox's clock so the control
// plane can order it against the status reports it also records from
// (ADR 0136).
func (h *handler) UpdateSandboxAgentMeta(_ context.Context, req *sandboxapi.UpdateSandboxMetaBody, _ sandboxapi.UpdateSandboxAgentMetaParams) (*sandboxapi.SandboxAgentMeta, error) {
	if h.meta == nil {
		return nil, statusError{status: http.StatusServiceUnavailable, message: "meta is unavailable: the sandbox user's home did not resolve"}
	}
	var change sandboxmeta.Change
	if req != nil {
		if name, ok := req.Name.Get(); ok {
			change.Name = &name
		}
		if description, ok := req.Description.Get(); ok {
			change.Description = &description
		}
		change.SetTags, _ = req.SetTags.Get()
		change.RemoveTags = req.RemoveTags
	}
	current, observedAt, err := h.meta.Update(change)
	switch {
	case errors.Is(err, meta.ErrInvalidChange):
		return nil, statusError{status: http.StatusBadRequest, message: err.Error()}
	case errors.Is(err, meta.ErrInvalidFile):
		return nil, statusError{status: http.StatusConflict, message: err.Error()}
	case err != nil:
		return nil, statusError{status: http.StatusInternalServerError, message: err.Error()}
	}
	return &sandboxapi.SandboxAgentMeta{Meta: sandboxAgentMeta(current), ObservedAt: observedAt}, nil
}

// sandboxAgentMeta carries meta onto the wire. Every field is optional there
// and an absent one is unset (ADR 26-10-12-026 §1), so a name and a
// description are sent only when the file holds one. Tags are sent always,
// empty or not: a reader no longer needs them, but a control plane from
// before they were optional takes a meta without them as no meta at all, and
// sending an empty set costs nothing.
func sandboxAgentMeta(in sandboxmeta.Meta) sandboxapi.SandboxMeta {
	tags := sandboxapi.SandboxMetaTags(in.Tags)
	if tags == nil {
		tags = sandboxapi.SandboxMetaTags{}
	}
	out := sandboxapi.SandboxMeta{Tags: sandboxapi.NewOptSandboxMetaTags(tags)}
	if in.Name != "" {
		out.Name = sandboxapi.NewOptString(in.Name)
	}
	if in.Description != "" {
		out.Description = sandboxapi.NewOptString(in.Description)
	}
	return out
}

// sandboxAgentAutostopStatus carries the idle stop's view onto the wire
// (ADR 0108 §5), so a client can say when the sandbox will stop and what is
// keeping it up.
func sandboxAgentAutostopStatus(in autostop.State) sandboxapi.SandboxAgentAutostopStatus {
	out := sandboxapi.SandboxAgentAutostopStatus{
		IdleTimeoutSeconds: int64(in.IdleTimeout / time.Second),
		LastActivityAt:     in.LastActivityAt,
		LastActivity:       in.LastActivity,
		StopsAt:            in.StopsAt,
	}
	if !in.LeaseUntil.IsZero() {
		out.LeaseUntil = sandboxapi.NewOptDateTime(in.LeaseUntil)
	}
	// Advertised always, so the pool knows it may hand the power over; the
	// rest only once it has, because a server that does not act on them would
	// otherwise be shown a sandbox reporting idle that never stops
	// (ADR 26-10-16-337 §8).
	out.ControlPlanePower = sandboxapi.NewOptBool(true)
	if !in.ControlPlanePower {
		return out
	}
	out.Idle = sandboxapi.NewOptBool(in.Idle)
	out.Blocked = sandboxapi.NewOptBool(in.Blocked)
	if !in.PrimaryExitedAt.IsZero() {
		out.PrimaryExitedAt = sandboxapi.NewOptDateTime(in.PrimaryExitedAt)
	}
	if !in.Sleep.IsZero() {
		out.Sleep = sandboxapi.NewOptSandboxAgentAutostopSleep(sandboxapi.SandboxAgentAutostopSleep{
			RequestedAt: in.Sleep.At,
			Request:     in.Sleep.Name,
		})
	}
	if !in.NextWake.IsZero() {
		out.WakeAt = sandboxapi.NewOptDateTime(in.NextWake.At)
		out.Wake = sandboxapi.NewOptString(in.NextWake.Name)
	}
	return out
}

// ConfirmSandboxAutostop answers the pool, under its power lock, about a
// power-down it is about to carry out (ADR 26-10-16-337 §5): 409 when the
// sandbox no longer sees the reason it reported, and otherwise its earliest
// pending wake.
func (h *handler) ConfirmSandboxAutostop(ctx context.Context, req *sandboxapi.SandboxAutostopConfirmRequest, _ sandboxapi.ConfirmSandboxAutostopParams) (*sandboxapi.SandboxAutostopConfirmation, error) {
	wake, err := h.autostop.Confirm(ctx, autostop.Reason(req.Reason))
	switch {
	case errors.Is(err, autostop.ErrNotConfirmed):
		return nil, statusError{status: http.StatusConflict, message: err.Error()}
	case err != nil:
		return nil, err
	}
	out := &sandboxapi.SandboxAutostopConfirmation{}
	if !wake.IsZero() {
		out.WakeAt = sandboxapi.NewOptDateTime(wake.At)
		out.Wake = sandboxapi.NewOptString(wake.Name)
	}
	return out, nil
}

// ClearSandboxCache empties the sandbox's caches on its pool's word (ADR
// 26-10-23-551 §3).
func (h *handler) ClearSandboxCache(context.Context, sandboxapi.ClearSandboxCacheParams) (*sandboxapi.SandboxCacheClearance, error) {
	if h.clearCaches == nil {
		return nil, statusError{status: http.StatusNotImplemented, message: "this sandbox agent clears no caches"}
	}
	paths, err := h.clearCaches()
	if err != nil {
		return nil, err
	}
	return &sandboxapi.SandboxCacheClearance{Paths: paths}, nil
}

// ReprovisionSandbox runs the box's failed features again, in this running
// box (ADR 26-11-11-560 §§1, 5), and answers the document once the run has
// started, or been joined when one was in progress. The run is the agent's:
// it goes on whether or not the caller stays.
func (h *handler) ReprovisionSandbox(context.Context, sandboxapi.ReprovisionSandboxParams) (*sandboxapi.SandboxAgentProvisionStatus, error) {
	if h.reprovision == nil {
		return nil, statusError{status: http.StatusConflict, message: "this sandbox has no provisioning to run again"}
	}
	status := sandboxAgentProvisionStatus(h.reprovision())
	return &status, nil
}

// ResumeSandboxAutostop is the pool telling the sandbox it thawed it from a
// suspend (ADR 26-10-16-420 §4): the wakes now due are set aside as a boot sets
// them aside — due by the wake the thaw's start was made for, when the body
// names one, as well as by the sandbox's own clock (ADR 26-12-05-903 §2).
func (h *handler) ResumeSandboxAutostop(_ context.Context, req sandboxapi.OptSandboxAutostopResumeRequest, _ sandboxapi.ResumeSandboxAutostopParams) (*sandboxapi.SandboxAutostopResumption, error) {
	var wakeAt time.Time
	if body, ok := req.Get(); ok {
		wakeAt = body.WakeAt.Or(time.Time{})
	}
	wakes, err := h.autostop.Resumed(wakeAt)
	if err != nil {
		return nil, err
	}
	return &sandboxapi.SandboxAutostopResumption{Wakes: wakes}, nil
}

// WokenSandboxAutostop is the pool telling the sandbox that the start which
// booted it was made for the wake at wakeAt (ADR 26-12-05-903 §3): every wake
// still pending that is due by it is taken, and handed to the primary's
// launch while that launch has not happened, or kept for the next start.
func (h *handler) WokenSandboxAutostop(_ context.Context, req *sandboxapi.SandboxAutostopWakeRequest, _ sandboxapi.WokenSandboxAutostopParams) (*sandboxapi.SandboxAutostopWaking, error) {
	handedOver := false
	wakes, err := h.autostop.Woken(req.WakeAt, func(paths []string) bool {
		if h.terminals == nil {
			return false
		}
		handedOver = h.terminals.HandWake(paths)
		return handedOver
	})
	if err != nil {
		return nil, err
	}
	out := &sandboxapi.SandboxAutostopWaking{Wakes: wakes}
	if len(wakes) > 0 {
		out.HandedOver = sandboxapi.NewOptBool(handedOver)
	}
	return out, nil
}

// sandboxAgentListeningPort carries one port onto the wire.
//
// Every field of ports.Port has to be mapped here, and a test asserts it by
// reflection rather than by listing them: this is a hand-written projection
// between two structs that are edited for different reasons, and a field added
// to one and not the other is lost silently. `declared` was, from the day
// ADR 0076 added it until the day something needed to read it.
func sandboxAgentListeningPort(in ports.Port) sandboxapi.SandboxAgentListeningPort {
	out := sandboxapi.SandboxAgentListeningPort{
		Port:        int64(in.Port),
		Addresses:   append([]string(nil), in.Addresses...),
		Protocol:    sandboxapi.SandboxAgentListeningPortProtocol(in.Protocol),
		FirstSeenAt: in.FirstSeenAt,
	}
	// Set only when there is something to say, so an ordinary discovered port
	// carries no empty strings and no `"declared": false`.
	if in.Declared {
		out.Declared = sandboxapi.NewOptBool(true)
	}
	if in.ServiceID != "" {
		out.ServiceId = sandboxapi.NewOptString(in.ServiceID)
	}
	if in.ServiceName != "" {
		out.ServiceName = sandboxapi.NewOptString(in.ServiceName)
	}
	return out
}

// sandboxAgentResourceUsage carries the sample onto the wire as it was read.
// Nothing is derived here: every CPU figure is a cumulative counter, and the
// rate is the pool agent's to compute across its tick (ADR 0071, resource
// accounting, §§1-2).
//
// A sample that found no processes at all means neither procfs nor the cgroup
// could be read, which is a platform without this accounting rather than an
// idle sandbox; it reports nothing instead of a convincing set of zeroes.
func sandboxAgentResourceUsage(in resources.Usage) sandboxapi.OptSandboxAgentResourceUsage {
	if in.ProcessCount == 0 {
		return sandboxapi.OptSandboxAgentResourceUsage{}
	}
	out := sandboxapi.SandboxAgentResourceUsage{
		ObservedAt:   in.ObservedAt,
		Source:       sandboxapi.SandboxAgentResourceUsageSource(in.Source),
		ProcessCount: int64(in.ProcessCount),
		CPU: sandboxapi.SandboxAgentCPUUsage{
			UsageUsec:  in.CPU.UsageUsec,
			UserUsec:   in.CPU.UserUsec,
			SystemUsec: in.CPU.SystemUsec,
		},
		Memory: sandboxapi.SandboxAgentMemoryUsage{
			CurrentBytes:  in.Memory.CurrentBytes,
			VirtualBytes:  in.Memory.VirtualBytes,
			ResidentBytes: in.Memory.ResidentBytes,
		},
		Processes: make([]sandboxapi.SandboxAgentProcessUsage, 0, len(in.Processes)),
	}
	if in.CPU.LimitVCPUs > 0 {
		out.CPU.LimitVcpus = sandboxapi.NewOptFloat64(in.CPU.LimitVCPUs)
	}
	if in.Memory.PeakBytes > 0 {
		out.Memory.PeakBytes = sandboxapi.NewOptInt64(in.Memory.PeakBytes)
	}
	if in.Memory.AnonBytes > 0 {
		out.Memory.AnonBytes = sandboxapi.NewOptInt64(in.Memory.AnonBytes)
	}
	if in.Memory.FileBytes > 0 {
		out.Memory.FileBytes = sandboxapi.NewOptInt64(in.Memory.FileBytes)
	}
	if in.Memory.LimitBytes > 0 {
		out.Memory.LimitBytes = sandboxapi.NewOptInt64(in.Memory.LimitBytes)
	}
	for _, proc := range in.Processes {
		entry := sandboxapi.SandboxAgentProcessUsage{
			Pid:           int64(proc.PID),
			Command:       proc.Command,
			StartTicks:    int64(proc.StartTicks),
			CpuUsec:       proc.CPUUsec,
			VirtualBytes:  proc.VirtualBytes,
			ResidentBytes: proc.ResidentBytes,
		}
		if proc.Cmdline != "" {
			entry.Cmdline = sandboxapi.NewOptString(proc.Cmdline)
		}
		out.Processes = append(out.Processes, entry)
	}
	return sandboxapi.NewOptSandboxAgentResourceUsage(out)
}

// sandboxAgentOOMKills is the out-of-memory kills the status reports: none
// while there have been none. The exec a kill was in is reported as its
// terminal only when it is one; a one-shot command is not.
func sandboxAgentOOMKills(in oomwatch.Kills, terminals []execs.Exec) (sandboxapi.SandboxAgentOOMKills, bool) {
	if in.Count <= 0 || in.Last == nil {
		return sandboxapi.SandboxAgentOOMKills{}, false
	}
	last := sandboxapi.SandboxAgentOOMKill{At: in.Last.At}
	if in.Last.Command != "" {
		last.Command = sandboxapi.NewOptString(in.Last.Command)
	}
	if in.Last.PID > 0 {
		last.Pid = sandboxapi.NewOptInt64(in.Last.PID)
	}
	if in.Last.ExecID != "" && slices.ContainsFunc(terminals, func(exec execs.Exec) bool {
		return exec.ID == in.Last.ExecID && terminal.HarnessID(exec) != ""
	}) {
		last.TerminalId = sandboxapi.NewOptString(in.Last.ExecID)
	}
	if in.Last.Limit != "" {
		last.Limit = sandboxapi.NewOptSandboxAgentOOMKillLimit(sandboxapi.SandboxAgentOOMKillLimit(in.Last.Limit))
	}
	if in.Last.LimitBytes > 0 {
		last.LimitBytes = sandboxapi.NewOptInt64(in.Last.LimitBytes)
	}
	return sandboxapi.SandboxAgentOOMKills{Count: in.Count, Last: last}, true
}

func sandboxAgentGitSourceStatus(in agentstatus.GitSourceStatus) sandboxapi.SandboxAgentGitSourceStatus {
	out := sandboxapi.SandboxAgentGitSourceStatus{
		Slug:       in.Slug,
		Target:     in.Target,
		Clean:      in.Clean,
		ObservedAt: in.ObservedAt,
	}
	if in.Branch != "" {
		out.Branch = sandboxapi.NewOptString(in.Branch)
	}
	if in.HeadCommit != "" {
		out.HeadCommit = sandboxapi.NewOptString(in.HeadCommit)
	}
	if in.Ahead != 0 {
		out.Ahead = sandboxapi.NewOptInt64(int64(in.Ahead))
	}
	if in.Behind != 0 {
		out.Behind = sandboxapi.NewOptInt64(int64(in.Behind))
	}
	// The counts only mean something relative to their base, so all four
	// travel together: zero counts against a base are "no changes", which is
	// an answer, not an absence.
	if in.DiffBase != "" {
		out.DiffBase = sandboxapi.NewOptString(in.DiffBase)
		out.DiffFiles = sandboxapi.NewOptInt64(int64(in.DiffFiles))
		out.DiffAdded = sandboxapi.NewOptInt64(int64(in.DiffAdded))
		out.DiffDeleted = sandboxapi.NewOptInt64(int64(in.DiffDeleted))
	}
	if in.Porcelain != "" {
		out.Porcelain = sandboxapi.NewOptString(in.Porcelain)
	}
	if in.Truncated {
		out.Truncated = sandboxapi.NewOptBool(true)
	}
	if in.Error != "" {
		out.Error = sandboxapi.NewOptString(in.Error)
	}
	for _, sub := range in.UninitializedSubmodules {
		wire := sandboxapi.SandboxAgentUninitializedSubmodule{
			Path:   sub.Path,
			Reason: sandboxapi.SandboxAgentUninitializedSubmoduleReason(sub.Reason),
		}
		if sub.Error != "" {
			wire.Error = sandboxapi.NewOptString(sub.Error)
		}
		out.UninitializedSubmodules = append(out.UninitializedSubmodules, wire)
	}
	return out
}

func sandboxAgentSessionStatus(in agentstatus.SessionStatus) sandboxapi.SandboxAgentSessionStatus {
	out := sandboxapi.SandboxAgentSessionStatus{
		TerminalId:    in.TerminalID,
		Primary:       in.Primary,
		AttacherCount: int64(in.AttacherCount),
		ExecStatus:    in.ExecStatus,
	}
	if in.CurrentHarnessID != "" {
		out.CurrentHarnessId = sandboxapi.NewOptString(in.CurrentHarnessID)
	}
	if in.HarnessID != "" {
		out.HarnessId = sandboxapi.NewOptString(in.HarnessID)
	}
	if in.Title != "" {
		out.Title = sandboxapi.NewOptString(in.Title)
	}
	if in.LastAccessedAt != nil {
		out.LastAccessedAt = sandboxapi.NewOptDateTime(*in.LastAccessedAt)
	}
	if in.StartedAt != nil {
		out.StartedAt = sandboxapi.NewOptDateTime(*in.StartedAt)
	}
	if in.ProgramStatus != nil {
		out.ProgramStatus = sandboxapi.NewOptSandboxAgentProgramStatus(sandboxAgentProgramStatus(*in.ProgramStatus))
	}
	return out
}

func sandboxAgentProgramStatus(in programstatus.Status) sandboxapi.SandboxAgentProgramStatus {
	out := sandboxapi.SandboxAgentProgramStatus{
		State:      sandboxapi.SandboxAgentProgramStatusState(in.State),
		ReportedAt: in.ReportedAt,
	}
	if in.Kind != "" {
		out.Kind = sandboxapi.NewOptSandboxAgentProgramStatusKind(sandboxapi.SandboxAgentProgramStatusKind(in.Kind))
	}
	if in.Progress != nil {
		out.Progress = sandboxapi.NewOptInt64(int64(*in.Progress))
	}
	if in.App != "" {
		out.App = sandboxapi.NewOptString(in.App)
	}
	if in.Title != "" {
		out.Title = sandboxapi.NewOptString(in.Title)
	}
	if in.Msg != "" {
		out.Msg = sandboxapi.NewOptString(in.Msg)
	}
	return out
}

func (h *handler) NewError(_ context.Context, err error) *sandboxapi.ErrorResponseStatusCode {
	status := http.StatusInternalServerError
	var statusErr interface{ StatusCode() int }
	if errors.As(err, &statusErr) {
		status = statusErr.StatusCode()
	}
	return errorStatus(status, err.Error())
}

func (h *handler) sandboxExec(in execs.Exec) sandboxapi.SandboxExec {
	// A terminal-mode exec whose harness setup is still running is projected as
	// the "installing" phase, overriding its underlying "starting" status. install
	// is a terminal-layer step, so it stays out of the generic execs.Status enum.
	status := sandboxapi.SandboxExecStatus(in.Status)
	if h.terminals != nil && h.terminals.IsInstalling(in.ID) {
		status = sandboxapi.SandboxExecStatusInstalling
	}
	out := sandboxapi.SandboxExec{
		ID:        in.ID,
		Status:    status,
		Command:   append([]string{}, in.Command...),
		Workdir:   in.Workdir,
		Tty:       in.TTY,
		CreatedAt: in.CreatedAt,
	}
	out.Caller = sandboxExecCaller(in.Caller)
	if len(in.StartupCommand) > 0 {
		out.StartupCommand = append([]string{}, in.StartupCommand...)
	}
	if len(in.Env) > 0 {
		out.Env = sandboxapi.NewOptSandboxExecEnv(sandboxapi.SandboxExecEnv(stringMap(in.Env)))
	}
	if user := execUserToAPI(in.User); user != nil {
		out.User = sandboxapi.NewOptSandboxUser(*user)
	}
	if in.Unit != "" {
		out.Unit = sandboxapi.NewOptString(in.Unit)
	}
	if in.PID != 0 {
		out.Pid = sandboxapi.NewOptInt64(in.PID)
	}
	if in.ExitCode != nil {
		out.ExitCode = sandboxapi.NewOptInt64(*in.ExitCode)
	}
	if in.Error != "" {
		out.Error = sandboxapi.NewOptString(in.Error)
	}
	if in.StartedAt != nil {
		out.StartedAt = sandboxapi.NewOptDateTime(*in.StartedAt)
	}
	if in.ExitedAt != nil {
		out.ExitedAt = sandboxapi.NewOptDateTime(*in.ExitedAt)
	}
	if len(in.Metadata) > 0 {
		out.Metadata = sandboxapi.NewOptSandboxExecMetadata(sandboxapi.SandboxExecMetadata(stringMap(in.Metadata)))
	}
	if harnessID := terminal.HarnessID(in); harnessID != "" {
		if h.terminals != nil {
			out.CurrentHarnessId = sandboxapi.NewOptString(h.terminals.CurrentHarnessID())
		}
		out.HarnessId = sandboxapi.NewOptString(harnessID)
	}
	if terminal.IsPrimary(in) {
		out.Primary = sandboxapi.NewOptBool(true)
	}
	return out
}

// sandboxExecCaller is a recorded caller, absent when nobody was recorded: a
// reader shows that as unknown, and never as the agent.
func sandboxExecCaller(in execcaller.Caller) sandboxapi.OptSandboxExecCaller {
	if !in.Known() {
		return sandboxapi.OptSandboxExecCaller{}
	}
	optional := func(value string) sandboxapi.OptString {
		if value == "" {
			return sandboxapi.OptString{}
		}
		return sandboxapi.NewOptString(value)
	}
	return sandboxapi.NewOptSandboxExecCaller(sandboxapi.SandboxExecCaller{
		Kind:       in.Kind,
		ID:         optional(in.ID),
		User:       optional(in.User),
		Credential: optional(in.Credential),
		Reason:     optional(in.Reason),
	})
}

func execUserFromAPI(opt sandboxapi.OptSandboxUser) *execs.User {
	in, ok := opt.Get()
	if !ok {
		return nil
	}
	user := &execs.User{
		Name:          strings.TrimSpace(in.Name.Or("")),
		GroupName:     strings.TrimSpace(in.GroupName.Or("")),
		HomeDirectory: strings.TrimSpace(in.HomeDirectory.Or("")),
		// Groups are all-or-nothing (ADR 0025 §2): an empty list here means the
		// sandbox's own, which Manager.resolveUser fills in.
		AdditionalGroups: append([]string(nil), in.AdditionalGroups...),
	}
	if uid, ok := in.UID.Get(); ok {
		user.UID = int64ValuePtr(uid)
	}
	if gid, ok := in.Gid.Get(); ok {
		user.GID = int64ValuePtr(gid)
	}
	return user
}

func int64ValuePtr(value int64) *int64 {
	return &value
}

func execUserToAPI(in *execs.User) *sandboxapi.SandboxUser {
	if in == nil {
		return nil
	}
	out := sandboxapi.SandboxUser{}
	if strings.TrimSpace(in.Name) != "" {
		out.Name = sandboxapi.NewOptString(strings.TrimSpace(in.Name))
	}
	if strings.TrimSpace(in.HomeDirectory) != "" {
		out.HomeDirectory = sandboxapi.NewOptString(strings.TrimSpace(in.HomeDirectory))
	}
	if in.UID != nil {
		out.UID = sandboxapi.NewOptInt64(*in.UID)
	}
	if in.GID != nil {
		out.Gid = sandboxapi.NewOptInt64(*in.GID)
	}
	// Group is always empty on a resolved user -- it has become Gid -- so the
	// response reports the id, never a name the caller would have to resolve.
	out.AdditionalGroups = append([]string(nil), in.AdditionalGroups...)
	if !out.Name.Set && !out.HomeDirectory.Set && !out.UID.Set && !out.Gid.Set && len(out.AdditionalGroups) == 0 {
		return nil
	}
	return &out
}

func sandboxExecLogEntry(in execs.LogEntry) sandboxapi.SandboxExecLogEntry {
	return sandboxapi.SandboxExecLogEntry{
		Timestamp: in.Timestamp,
		Stream:    sandboxapi.SandboxExecLogEntryStream(in.Stream),
		Data:      append([]byte{}, in.Data...),
	}
}

func sandboxExecEvent(in store.Event) sandboxapi.SandboxExecEvent {
	out := sandboxapi.SandboxExecEvent{
		ID:        in.ID,
		Type:      in.Type,
		CreatedAt: in.CreatedAt,
	}
	out.Caller = sandboxExecCaller(in.Caller)
	if in.TerminalID != "" {
		out.ExecId = sandboxapi.NewOptString(in.TerminalID)
	}
	if in.Message != "" {
		out.Message = sandboxapi.NewOptString(in.Message)
	}
	if len(in.Details) > 0 {
		raw, err := json.Marshal(in.Details)
		if err == nil && json.Valid(raw) {
			out.Details = jx.Raw(raw)
		}
	}
	return out
}

func harnessHookLog(in store.HarnessHookRecord) sandboxapi.HarnessHookLog {
	payload := in.Payload
	if len(payload) == 0 || !json.Valid(payload) {
		payload = json.RawMessage(`{}`)
	}
	out := sandboxapi.HarnessHookLog{
		ID:        in.ID,
		Provider:  in.Provider,
		Event:     in.Event,
		Payload:   jx.Raw(payload),
		CreatedAt: in.CreatedAt,
	}
	// Absent rather than equal to Event when Claude Code has no name for this
	// event (ADR 0146 §3): the field means "a Claude Code name", and a copy of
	// the harness's own name would make it mean something weaker.
	if in.CanonicalEvent != "" {
		out.CanonicalEvent = sandboxapi.NewOptString(in.CanonicalEvent)
	}
	if in.TerminalID != "" {
		out.TerminalId = sandboxapi.NewOptString(in.TerminalID)
	}
	return out
}

func resourceSnapshot(in store.ResourceSample) *sandboxapi.ResourceSnapshot {
	data := in.Data
	if len(data) == 0 || !json.Valid(data) {
		data = json.RawMessage(`{}`)
	}
	return &sandboxapi.ResourceSnapshot{
		TerminalId: in.TerminalID,
		SampledAt:  in.SampledAt,
		Source:     in.Source,
		Data:       jx.Raw(data),
	}
}

func (h *handler) collectResourceSample(ctx context.Context, execID string) (store.ResourceSample, error) {
	exec, ok := h.execs.Get(ctx, execID)
	if !ok {
		return store.ResourceSample{}, execs.ErrNotFound
	}
	sample, err := h.resourceSampler.Collect(ctx, exec)
	if err != nil {
		return store.ResourceSample{}, err
	}
	if h.store == nil {
		return sample, nil
	}
	return h.store.RecordResourceSample(ctx, sample, h.resourceRetention)
}

func (h *handler) listEvents(ctx context.Context, filter store.ExecEventFilter) ([]store.Event, error) {
	if h.store == nil {
		return nil, nil
	}
	return h.store.ListEvents(ctx, filter)
}

func (h *handler) listResourceSamples(ctx context.Context, execID string, limit int) ([]store.ResourceSample, error) {
	if h.store == nil {
		return nil, nil
	}
	return h.store.ListResourceSamples(ctx, execID, limit)
}

func (h *handler) writeResourceStream(ctx context.Context, writer *io.PipeWriter, execID string) {
	defer writer.Close()
	history, err := h.listResourceSamples(ctx, execID, 100)
	if err != nil {
		_ = writer.CloseWithError(err)
		return
	}
	for _, sample := range history {
		if err := writeSSE(writer, "resource", resourceSnapshot(sample)); err != nil {
			_ = writer.CloseWithError(err)
			return
		}
	}
	interval := h.resourceInterval
	if interval <= 0 {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sample, err := h.collectResourceSample(ctx, execID)
			if err != nil {
				_ = writeSSE(writer, "error", map[string]string{"error": err.Error()})
				return
			}
			if err := writeSSE(writer, "resource", resourceSnapshot(sample)); err != nil {
				_ = writer.CloseWithError(err)
				return
			}
		}
	}
}

func writeSSE(writer io.Writer, event string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(writer, "event: %s\ndata: %s\n\n", event, data)
	return err
}

func stringMap[M ~map[string]string](in M) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

// sandboxAgentProvisionStatus is provision.json as the status report carries
// it (ADR 26-10-16-423 §6).
func sandboxAgentProvisionStatus(status provisionspec.Status) sandboxapi.SandboxAgentProvisionStatus {
	out := sandboxapi.SandboxAgentProvisionStatus{
		State:     sandboxapi.SandboxAgentProvisionStatusState(status.State),
		Ready:     status.Ready,
		UpdatedAt: status.UpdatedAt,
		Features:  make(sandboxapi.SandboxAgentProvisionStatusFeatures, len(status.Features)),
	}
	if status.Error != "" {
		out.Error = sandboxapi.NewOptString(status.Error)
	}
	if status.Run > 0 {
		out.Run = sandboxapi.NewOptInt(status.Run)
		out.RunStartedAt = sandboxapi.NewOptDateTime(status.RunStartedAt)
	}
	if retry := status.Retry; retry != nil {
		out.Retry = sandboxapi.NewOptSandboxAgentProvisionRetry(sandboxapi.SandboxAgentProvisionRetry{
			Attempt: retry.Attempt,
			Of:      retry.Of,
			At:      retry.At,
		})
	}
	for name, feature := range status.Features {
		item := sandboxapi.SandboxAgentProvisionFeature{
			State:   sandboxapi.SandboxAgentProvisionFeatureState(feature.State),
			Async:   sandboxapi.NewOptBool(feature.Async),
			Version: optStringNonEmpty(feature.Version),
			Step:    optStringNonEmpty(feature.Step),
			Log:     optStringNonEmpty(feature.Log),
			Reason:  optStringNonEmpty(feature.Reason),
			Error:   optStringNonEmpty(feature.Error),
		}
		if !feature.StartedAt.IsZero() {
			item.StartedAt = sandboxapi.NewOptDateTime(feature.StartedAt)
		}
		if !feature.EndedAt.IsZero() {
			item.EndedAt = sandboxapi.NewOptDateTime(feature.EndedAt)
		}
		if !feature.StepStartedAt.IsZero() {
			item.StepStartedAt = sandboxapi.NewOptDateTime(feature.StepStartedAt)
		}
		if feature.Run > 0 {
			item.Run = sandboxapi.NewOptInt(feature.Run)
		}
		if feature.How != "" {
			item.How = sandboxapi.NewOptSandboxAgentProvisionFeatureHow(sandboxapi.SandboxAgentProvisionFeatureHow(feature.How))
		}
		if progress := feature.Progress; progress != nil {
			report := sandboxapi.SandboxAgentProvisionProgress{Detail: optStringNonEmpty(progress.Detail)}
			if !progress.ReceivedAt.IsZero() {
				report.Received = sandboxapi.NewOptInt64(progress.Received)
				report.ReceivedAt = sandboxapi.NewOptDateTime(progress.ReceivedAt)
			}
			if progress.Done > 0 {
				report.Done = sandboxapi.NewOptInt64(progress.Done)
			}
			if progress.Total > 0 {
				report.Total = sandboxapi.NewOptInt64(progress.Total)
			}
			if progress.Percent > 0 {
				report.Percent = sandboxapi.NewOptInt(progress.Percent)
			}
			item.Progress = sandboxapi.NewOptSandboxAgentProvisionProgress(report)
		}
		out.Features[name] = item
	}
	return out
}

func optStringNonEmpty(s string) sandboxapi.OptString {
	if s == "" {
		return sandboxapi.OptString{}
	}
	return sandboxapi.NewOptString(s)
}

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/attention"
	"github.com/discobox-ai/discobox/cli/internal/desknotify"
	"github.com/discobox-ai/discobox/internal/filelock"
)

// `discobox notify`: this machine's desktop told when a discobox starts
// waiting on its person, with no console open (ADR 26-12-02-939 §§2–3).

// notifyLockName is the lock one notifier per user holds, in the CLI's state
// directory: two would say everything twice.
const notifyLockName = "notify.lock"

// notifyMaxLines is how many of the things one box is newly waiting on a
// notification lists before it says how many more there are.
const notifyMaxLines = 3

// notifyReadTimeout bounds each read a notification makes for its words. It
// limits the whole read, not a server's silence as registeredServerTimeout
// does: a plainer notification in time is worth more than a full one late.
const notifyReadTimeout = 10 * time.Second

func (a *App) newNotifyCommand() *cobra.Command {
	var bell bool
	cmd := &cobra.Command{
		Use:   "notify",
		Short: "Tell this machine's desktop when a discobox waits on you",
		Long: `Raise a desktop notification each time a discobox starts waiting on you: it
files a request for a credential, a host's certificate or anything else you
approve, or an upstream refuses a credential it uses. The notification names
the discobox and what it waits on, with the reason its agent gave. Each is also
printed as a line here.

It follows every server "discobox ls" lists, until it is interrupted. It never
starts a server: one that is not answering is waited for. What is already
waiting when it starts is announced once, and nothing is announced twice.

Notifications go to the desktop's notification service on Linux
(freedesktop, on the session D-Bus) and to Notification Center on macOS. Where
none can be raised, Windows included, the terminal bell rings instead; with
--bell it rings as well.

One runs per user. To have it always running, start it with your desktop
session: an autostart entry, a systemd user unit or a launchd agent running
"discobox notify".`,
		Example: `  discobox notify
  discobox notify --bell`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runNotify(cmd, bell)
		},
	}
	cmd.Flags().BoolVar(&bell, "bell", false, "Ring the terminal bell for every notification, as well as raising it on the desktop")
	return cmd
}

func (a *App) runNotify(cmd *cobra.Command, bell bool) error {
	dir := cliStateDir()
	if err := ensureStateDir(dir); err != nil {
		return err
	}
	path := filepath.Join(dir, notifyLockName)
	lock, err := filelock.TryAcquire(path)
	if errors.Is(err, filelock.ErrBusy) {
		if holder, ok := filelock.ReadHolder(path); ok {
			return fmt.Errorf("discobox notify is already running (pid %d)", holder.PID)
		}
		return errors.New("discobox notify is already running")
	}
	if err != nil {
		return err
	}
	defer func() { _ = lock.Release() }()

	// A notifier watches; it never starts a server (ADR 26-12-02-939 §2).
	a.autoStart = autoStartServerFalse
	set, err := a.servers()
	if err != nil {
		return err
	}
	n := &notifier{
		out:   cmd.OutOrStdout(),
		bell:  cmd.ErrOrStderr(),
		ring:  bell,
		many:  len(set) > 1,
		raise: desknotify.Notify,
		now:   time.Now,
	}
	ctx := cmd.Context()
	errs := make([]error, len(set))
	var wg sync.WaitGroup
	for i, s := range set {
		wg.Go(func() { errs[i] = n.follow(ctx, s) })
	}
	wg.Wait()
	select {
	case <-ctx.Done():
		return nil
	default:
	}
	return errors.Join(errs...)
}

// notifier is `discobox notify`'s state across every server it follows.
type notifier struct {
	out io.Writer
	// bell is where the bell is rung: the terminal, even when the lines are
	// sent somewhere else.
	bell io.Writer
	// ring is --bell: ring for every notification, not only when the desktop
	// cannot be told.
	ring bool
	// many is whether more than one server is followed, and so whether a
	// notification names the server.
	many  bool
	raise func(ctx context.Context, title, body string) error
	now   func() time.Time

	mu   sync.Mutex
	seen attention.Seen
	// refusals is every refusal announced, by server and refusal name: one
	// owned by a harness config is on every box running it, and is said once
	// (ADR 26-12-02-939 §2).
	refusals map[string]bool
	// raiseFailure is the reason the desktop last failed, as last printed, so
	// a desktop failing the same way every time is said once.
	raiseFailure string
}

// follow follows one server's stream until ctx ends or the server refuses it.
func (n *notifier) follow(ctx context.Context, s *server) error {
	waiting := false
	wait := func(err error) {
		if !waiting {
			waiting = true
			n.say("waiting for %s: %v", s.name, err)
		}
	}
	for {
		projectID, client, err := s.projectClient(ctx)
		if err == nil {
			// A primary nobody registered is named as `ls` names it once it
			// has been asked, not by its address. The name is only said:
			// what is remembered is keyed by the address, which cannot
			// change under it (handle).
			if n.many && s.primary && !s.registered {
				if name := offeredName(ctx, client); name != "" {
					s.name = name
				}
			}
			source := &apiDataSource{app: s.app, client: client, projectID: projectID}
			err = s.app.streamSandboxEvents(ctx, projectID, func(event sandboxEvent) error {
				if waiting {
					waiting = false
					n.say("following %s", s.name)
				}
				n.handle(ctx, s.address, s.name, source, event)
				return nil
			}, func(err error, _ bool) error {
				var refused *sandboxEventsRefused
				if errors.As(err, &refused) {
					return err
				}
				if err == nil {
					err = errors.New("the server ended the event stream")
				}
				wait(err)
				return nil
			})
			select {
			case <-ctx.Done():
				return nil
			default:
			}
			n.say("no longer following %s: %v", s.name, err)
			return fmt.Errorf("%s: %w", s.name, err)
		}
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		wait(err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(defaultEventsRetry):
		}
	}
}

// handle applies the rule for what is new to one event, and announces what
// is (ADR 26-12-02-939 §1).
//
// serverKey is the server as what is remembered is keyed, its address;
// serverName is how a notification names it.
func (n *notifier) handle(ctx context.Context, serverKey, serverName string, source *apiDataSource, event sandboxEvent) {
	if event.Event == sandboxEventReset || event.Data.SandboxID == "" {
		// A reset is followed by every box's state, which is what is judged.
		return
	}
	data := event.Data
	box := attention.Box{Server: serverKey, ID: data.SandboxID}
	n.mu.Lock()
	if event.Event == "sandbox.deleted" {
		n.seen.Forget(box)
		n.mu.Unlock()
		return
	}
	approvals := make([]string, 0, len(data.Approvals))
	for _, approval := range data.Approvals {
		approvals = append(approvals, approval.ID)
	}
	refusals := make([]string, 0, len(data.Rejections))
	for _, rejection := range data.Rejections {
		refusals = append(refusals, rejectionName(rejection))
	}
	newApprovals := n.seen.Observe(box, attention.Approval, approvals)
	var newRefusals []string
	for _, name := range n.seen.Observe(box, attention.Refusal, refusals) {
		if !n.refusals[serverKey+"\x00"+name] {
			if n.refusals == nil {
				n.refusals = map[string]bool{}
			}
			n.refusals[serverKey+"\x00"+name] = true
			newRefusals = append(newRefusals, name)
		}
	}
	n.mu.Unlock()
	if len(newApprovals) == 0 && len(newRefusals) == 0 {
		return
	}

	// The inbox and the refusals are read as the console reads them, and
	// each is said in the band's words (tui's Notice). A read that fails
	// leaves a plainer line: a notification late for a read is worse.
	var lines []string
	if len(newApprovals) > 0 {
		readCtx, cancel := context.WithTimeout(ctx, notifyReadTimeout)
		pending, _ := source.requestsHere(readCtx)
		cancel()
		for _, id := range newApprovals {
			line := "a request (" + approvalKind(data.Approvals, id) + ")"
			for _, req := range pending {
				if req.ID == id {
					line = req.Notice()
					break
				}
			}
			lines = append(lines, line)
		}
	}
	if len(newRefusals) > 0 {
		readCtx, cancel := context.WithTimeout(ctx, notifyReadTimeout)
		refused, _ := source.rejectionsHere(readCtx)
		cancel()
		for _, rejection := range data.Rejections {
			name := rejectionName(rejection)
			if !slices.Contains(newRefusals, name) {
				continue
			}
			line := "credential " + terminalSafe(rejection.SecretID) + " refused by " + terminalSafe(rejection.Host)
			for _, r := range refused {
				// The host as read is escaped, so it is compared escaped.
				if attention.RefusalName(r.SecretID, r.Host, r.FirstSeen) == attention.RefusalName(rejection.SecretID, terminalSafe(rejection.Host), firstSeenOf(rejection)) {
					line = r.Notice()
					break
				}
			}
			lines = append(lines, line)
		}
	}
	n.announce(ctx, notifyBoxName(serverName, source.listedName(ctx, data), n.many), lines)
}

// listedName is the box's name as `ls` shows it, read once for a
// notification, without what its program is doing (ADR 26-11-19-075 §2). The
// event's name is the answer when the read fails.
func (d *apiDataSource) listedName(ctx context.Context, data sandboxEventData) string {
	ctx, cancel := context.WithTimeout(ctx, notifyReadTimeout)
	defer cancel()
	res, err := d.client.GetSandbox(ctx, apiclientgen.GetSandboxParams{ProjectId: d.projectID, SandboxId: data.SandboxID})
	if err == nil {
		if sandbox, err := expectResponse[apimodel.Sandbox](res); err == nil && strings.TrimSpace(sandboxName(*sandbox)) != "" {
			return sandboxName(*sandbox)
		}
	}
	if name := strings.TrimSpace(data.Name); name != "" {
		return name
	}
	return data.SandboxID
}

// announce prints one box's notification and raises it on the desktop, or
// rings the bell when the desktop cannot be told. Every line is already safe
// to show.
func (n *notifier) announce(ctx context.Context, box string, lines []string) {
	if len(lines) > notifyMaxLines {
		more := len(lines) - notifyMaxLines
		lines = append(lines[:notifyMaxLines], fmt.Sprintf("and %d more", more))
	}
	title := box + " is waiting on you"
	n.say("%s: %s", title, strings.Join(lines, "; "))
	err := n.raise(ctx, title, strings.Join(lines, "\n"))
	if err != nil {
		reason := fmt.Sprintf("cannot raise a desktop notification (%v); ringing the terminal bell instead", err)
		if errors.Is(err, desknotify.ErrUnsupported) {
			reason = fmt.Sprintf("%v; ringing the terminal bell instead", err)
		}
		n.mu.Lock()
		changed := reason != n.raiseFailure
		n.raiseFailure = reason
		n.mu.Unlock()
		if changed {
			n.say("%s", reason)
		}
	}
	if n.ring || err != nil {
		n.mu.Lock()
		_, _ = io.WriteString(n.bell, "\a")
		n.mu.Unlock()
	}
}

// say prints one line, with the time.
func (n *notifier) say(format string, args ...any) {
	n.mu.Lock()
	defer n.mu.Unlock()
	_, _ = fmt.Fprintf(n.out, "%s  %s\n", n.now().Local().Format(time.DateTime), fmt.Sprintf(format, args...))
}

// notifyBoxName is the box as a notification names it, escaped, with its
// server's name when more than one is followed.
func notifyBoxName(serverName, boxName string, many bool) string {
	name := terminalSafe(boxName)
	if many {
		name += " on " + terminalSafe(serverName)
	}
	return name
}

// rejectionName is a refusal on the stream as the rule names it.
func rejectionName(r sandboxEventRejection) string {
	return attention.RefusalName(r.SecretID, r.Host, firstSeenOf(r))
}

func firstSeenOf(r sandboxEventRejection) time.Time {
	if r.FirstSeen != nil {
		return *r.FirstSeen
	}
	return time.Time{}
}

// approvalKind is the kind the event gives a request, escaped: the stream is
// the server's, but the line is shown.
func approvalKind(approvals []sandboxEventApproval, id string) string {
	for _, approval := range approvals {
		if approval.ID == id {
			return terminalSafe(approval.Kind)
		}
	}
	return "unknown"
}

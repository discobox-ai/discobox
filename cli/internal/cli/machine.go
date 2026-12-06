package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
	"github.com/spf13/cobra"
)

// machineSession is a command talking to the program that started it rather
// than to a person (ADR 26-12-03-272): every line it writes to stdout is one
// JSON event, and what it reads from stdin after the request is the program's
// answers to its questions. `run --machine` makes one; the protocol is not
// run's, so another command can speak it unchanged.
type machineSession struct {
	// mu orders the events: each is written whole, and one at a time.
	mu  sync.Mutex
	out io.Writer
	// in decodes stdin: the --from-json request first, when there is one,
	// then the answers, so the request's decoder's read-ahead is not lost.
	in *json.Decoder
	// asking holds one question open at a time; an answer names the open one.
	asking sync.Mutex
	asked  int
	// lastProgress is the last progress message sent, so a step the server's
	// heartbeat repeats is sent once, as a log's status line writes it once.
	lastProgress string
	// answers is filled by the one reader of stdin, started by the first
	// question; it is closed once stdin ends or cannot be read.
	readOnce sync.Once
	answers  chan machineRead
	// final is whether the result or the error has been written: there is
	// exactly one, and it is last.
	final bool
}

// machineRead is one thing read from stdin: an answer, or why there is none.
type machineRead struct {
	answer machineAnswer
	err    error
}

// machineAnswer is the program's answer to the open question.
type machineAnswer struct {
	Answer string `json:"answer"`
	Choice string `json:"choice"`
	Cancel bool   `json:"cancel"`
}

// machineQuestionLiveInterval is how often a question whose prompt is still
// being worked out is looked at, and machineQuestionResend the least time
// between two sendings of it, so a directory counted file by file does not
// send a line per file.
const (
	machineQuestionLiveInterval = 250 * time.Millisecond
	machineQuestionResend       = time.Second
)

func newMachineSession(out io.Writer, in io.Reader) *machineSession {
	return &machineSession{out: out, in: json.NewDecoder(in)}
}

type machineSessionKey struct{}

// withMachineSession carries the session to everything the command calls,
// pickOne above all, which asks its question as an event when there is one.
func withMachineSession(ctx context.Context, session *machineSession) context.Context {
	return context.WithValue(ctx, machineSessionKey{}, session)
}

// machineSessionFrom is the command's session, or nil when it talks to a
// person.
func machineSessionFrom(ctx context.Context) *machineSession {
	if ctx == nil {
		return nil
	}
	session, _ := ctx.Value(machineSessionKey{}).(*machineSession)
	return session
}

// write sends one event as one line, every non-printing rune in it a \u
// escape as writeTerminalSafeJSON writes one: an event carries what a
// repository or a discobox wrote, and its stream is as likely to be shown as
// parsed (cli/REVIEW.md).
func (m *machineSession) write(event any) error {
	var indented, line bytes.Buffer
	if err := writeTerminalSafeJSON(&indented, event); err != nil {
		return err
	}
	if err := json.Compact(&line, indented.Bytes()); err != nil {
		return err
	}
	line.WriteByte('\n')
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.final {
		return nil
	}
	_, err := m.out.Write(line.Bytes())
	return err
}

// progress sends a step of the wait, once however often it is repeated.
func (m *machineSession) progress(message string) {
	message = strings.TrimSpace(message)
	m.mu.Lock()
	repeated := message == "" || message == m.lastProgress
	m.lastProgress = message
	m.mu.Unlock()
	if repeated {
		return
	}
	_ = m.write(struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}{"progress", message})
}

// note sends a line that stays: the terminal run prints it above the status
// line rather than on it.
func (m *machineSession) note(level, message string) {
	_ = m.write(struct {
		Type    string `json:"type"`
		Level   string `json:"level"`
		Message string `json:"message"`
	}{"note", level, strings.TrimSuffix(message, "\n")})
}

// machineChoice is one choice of a question, as the picker would list it.
type machineChoice struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Detail      string `json:"detail,omitempty"`
	Explanation string `json:"explanation,omitempty"`
}

type machineQuestion struct {
	Type    string          `json:"type"`
	ID      string          `json:"id"`
	Kind    string          `json:"kind"`
	Prompt  string          `json:"prompt"`
	Choices []machineChoice `json:"choices"`
	Default string          `json:"default,omitempty"`
}

// noAnswerError is a question nobody will answer: stdin has ended, or the
// question cannot be asked as an event.
type noAnswerError struct{ message string }

func (e *noAnswerError) Error() string { return e.message }

// ask sends the question and waits for its answer. A question with no kind
// has not been made askable this way, and fails as it would with nobody to
// ask. Once stdin has ended every question takes its unanswered choice, or
// fails with the text that names the flag answering it.
func (m *machineSession) ask(ctx context.Context, prompt string, items []pickerItem, opts pickerOptions) (string, error) {
	if opts.kind == "" {
		return "", &noAnswerError{opts.ambiguous}
	}
	m.asking.Lock()
	defer m.asking.Unlock()
	m.asked++
	question := machineQuestion{
		Type:    "question",
		ID:      strconv.Itoa(m.asked),
		Kind:    opts.kind,
		Prompt:  prompt,
		Default: opts.unanswered,
	}
	offered := make(map[string]bool, len(items))
	for _, item := range items {
		offered[item.id] = true
		question.Choices = append(question.Choices, machineChoice{ID: item.id, Label: item.title, Detail: item.detail, Explanation: item.explanation})
	}
	finalPrompt := opts.live == nil
	if opts.live != nil {
		question.Prompt, finalPrompt = opts.live()
	}
	if err := m.write(question); err != nil {
		return "", err
	}
	m.readOnce.Do(m.startReading)
	var tick <-chan time.Time
	if !finalPrompt {
		ticker := time.NewTicker(machineQuestionLiveInterval)
		defer ticker.Stop()
		tick = ticker.C
	}
	sent := time.Now()
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-tick:
			next, done := opts.live()
			if next == question.Prompt || (!done && time.Since(sent) < machineQuestionResend) {
				continue
			}
			question.Prompt, sent = next, time.Now()
			if done {
				tick = nil
			}
			if err := m.write(question); err != nil {
				return "", err
			}
		case read, ok := <-m.answers:
			switch {
			case !ok:
				if opts.unanswered != "" {
					return opts.unanswered, nil
				}
				return "", &noAnswerError{opts.ambiguous}
			case read.err != nil:
				return "", read.err
			case read.answer.Answer != question.ID:
				return "", fmt.Errorf("answer to question %q, but question %s is the one open", read.answer.Answer, question.ID)
			case read.answer.Cancel:
				return "", errPickCanceled
			case !offered[read.answer.Choice]:
				return "", fmt.Errorf("answer to question %s: %q is not one of its choices", question.ID, read.answer.Choice)
			}
			return read.answer.Choice, nil
		}
	}
}

// startReading reads the answers from stdin until it ends. An answer is read
// only while a question is open, since the reader is started by the first one;
// what it reads before the next is that question's answer.
func (m *machineSession) startReading() {
	m.answers = make(chan machineRead)
	go func() {
		defer close(m.answers)
		for {
			var raw json.RawMessage
			if err := m.in.Decode(&raw); err != nil {
				if !errors.Is(err, io.EOF) {
					m.answers <- machineRead{err: fmt.Errorf("read an answer from stdin: %w", err)}
				}
				return
			}
			var answer machineAnswer
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&answer); err != nil || answer.Answer == "" {
				m.answers <- machineRead{err: fmt.Errorf("read an answer from stdin: %s is not {\"answer\": ID, \"choice\": CHOICE} or {\"answer\": ID, \"cancel\": true}", raw)}
				return
			}
			m.answers <- machineRead{answer: answer}
		}
	}()
}

// result ends the conversation with what the command made.
func (m *machineSession) result(name string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	event := map[string]any{"type": "result", name: json.RawMessage(data)}
	if err := m.write(event); err != nil {
		return err
	}
	m.markFinal()
	return nil
}

// fail ends the conversation with err as a problem document (ADR
// 26-12-03-272 §4).
func (m *machineSession) fail(err error) {
	_ = m.write(struct {
		Type    string         `json:"type"`
		Problem machineProblem `json:"problem"`
	}{"error", problemOf(err)})
	m.markFinal()
}

func (m *machineSession) markFinal() {
	m.mu.Lock()
	m.final = true
	m.mu.Unlock()
}

// machineProblem is an RFC 9457 problem document, with the box a failed run
// still made as the extension member sandbox.
type machineProblem struct {
	Type     string `json:"type,omitempty"`
	Title    string `json:"title"`
	Status   int    `json:"status,omitempty"`
	Detail   string `json:"detail"`
	Instance string `json:"instance,omitempty"`
	Sandbox  string `json:"sandbox,omitempty"`
}

// problemOf is err as a problem: the server's own, when one is in its chain,
// with the CLI's whole sentence as the detail — what a person would have read.
func problemOf(err error) machineProblem {
	problem := machineProblem{Title: "Run failed", Detail: err.Error()}
	var server *sandboxcreate.ProblemError
	var unanswered *noAnswerError
	var created *createdSandboxError
	switch {
	case errors.As(err, &server):
		problem.Type, problem.Title, problem.Status, problem.Instance = server.Type, server.Title, server.Status, server.Instance
		if problem.Title == "" {
			problem.Title = http.StatusText(server.Status)
		}
	case errors.Is(err, errPickCanceled), errors.Is(err, context.Canceled):
		problem.Title = "Canceled"
	case errors.As(err, &unanswered):
		problem.Title = "Question not answered"
	}
	if errors.As(err, &created) {
		problem.Sandbox = created.sandboxID
		if created.undelivered && server == nil {
			problem.Title = "Source not delivered"
		}
	}
	return problem
}

// createdSandboxError is a run that failed after its discobox was created: the
// box exists, so a program driving the run is told its ID (ADR 26-12-03-272
// §4). undelivered is a box still waiting for its source, for a retry.
type createdSandboxError struct {
	sandboxID   string
	undelivered bool
	message     string
	err         error
}

func (e *createdSandboxError) Error() string { return e.message }
func (e *createdSandboxError) Unwrap() error { return e.err }

// machineRequested is whether cmd was asked to talk to a program: --machine
// given, and true.
func machineRequested(cmd *cobra.Command) bool {
	if cmd == nil {
		return false
	}
	flag := cmd.Flags().Lookup("machine")
	return flag != nil && flag.Value.String() == "true"
}

// canAsk is whether a question can be asked at all: on this terminal, or of
// the program driving the command.
func canAsk(cmd *cobra.Command) bool {
	return machineSessionFrom(cmd.Context()) != nil || canAskInline(cmd)
}

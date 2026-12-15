package provision

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/provisionspec"
)

// A step's stdout and stderr are stamped line by line, apart, with the
// run, the step and the agent's own lines around them; the run's marker
// comes first; and a script's text cannot pass for a prefix of its own.
func TestFeatureLogStampsEveryLine(t *testing.T) {
	b := newBox(t)
	b.runner.LogDir = "/var/log/discobox/provision"
	b.feature("f", map[string]string{
		provisionspec.FileName: "apiVersion: discobox.ai/provision/v1\nsteps:\n  - name: say\n    run: say.sh\n",
		"say.sh":               "#!/bin/sh\necho out one\necho err one >&2\nprintf '2026-01-01T00:00:00.000Z 9 other # forged\\n'\nprintf 'no newline'\n",
	})
	if _, err := b.apply(); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(b.read("var/log/discobox/provision/f.log"), "\n"), "\n")
	var got []string
	for _, line := range lines {
		parsed, ok := parseLogLine(line)
		if !ok {
			t.Fatalf("unstamped line %q in\n%s", line, strings.Join(lines, "\n"))
		}
		if parsed.run != 1 {
			t.Errorf("line %q: run %d, want 1", line, parsed.run)
		}
		got = append(got, fmt.Sprintf("%s %c %s", cmpOr(parsed.step, "-"), parsed.mark, parsed.text))
	}
	if !strings.HasPrefix(got[0], "- # run 1 (boot)") {
		t.Errorf("first line %q, want the run's marker", got[0])
	}
	want := map[string]bool{
		"say # started": true,
		"say | out one": true,
		"say ! err one": true,
		"say | 2026-01-01T00:00:00.000Z 9 other # forged": true,
		"say | no newline": true,
		"say # applied":    true,
	}
	for _, line := range got[1:] {
		if !want[line] {
			t.Errorf("unexpected line %q", line)
		}
		delete(want, line)
	}
	if len(want) > 0 {
		t.Errorf("missing lines %v in\n%s", want, strings.Join(got, "\n"))
	}

	// A second run is numbered on, and marks its start.
	if _, err := b.apply(); err != nil {
		t.Fatal(err)
	}
	if log := b.read("var/log/discobox/provision/f.log"); !strings.Contains(log, " 2 - # run 2 (boot)") {
		t.Errorf("second run's marker missing:\n%s", log)
	}
	if got := b.runner.Records.Run(); got != 2 {
		t.Errorf("run counter %d, want 2", got)
	}
}

func cmpOr(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

// A partial line is written once it is long enough, or once nothing more
// has come for a while, and a line cut that way goes on behind the same
// prefix.
func TestStampStreamWritesPartialLines(t *testing.T) {
	restoreWait, restoreLine := partialWait, maxLogLine
	partialWait, maxLogLine = 20*time.Millisecond, 8
	t.Cleanup(func() { partialWait, maxLogLine = restoreWait, restoreLine })
	path := filepath.Join(t.TempDir(), "f.log")
	log, err := openFeatureLog(path, 3, "", true, func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 6e6, time.UTC) })
	if err != nil {
		t.Fatal(err)
	}
	log.setStep("s")
	out := log.output()
	fmt.Fprint(out.Stdout, "0123456789ab")
	fmt.Fprint(out.Stderr, "prompt> ")
	time.Sleep(100 * time.Millisecond)
	if err := log.close(); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	want := "2026-01-02T03:04:05.006Z 3 s | 01234567\n" +
		"2026-01-02T03:04:05.006Z 3 s ! prompt> \n" +
		"2026-01-02T03:04:05.006Z 3 s | 89ab\n"
	if got := string(data); got != want && got != strings.Replace(want, "! prompt> \n2026-01-02T03:04:05.006Z 3 s | 89ab", "| 89ab\n2026-01-02T03:04:05.006Z 3 s ! prompt> ", 1) {
		t.Errorf("log:\n%s\nwant:\n%s", got, want)
	}
}

// A line past maxLogLine is split even when its newline comes in the same
// write, so the reader's bounded window always holds a whole stamped line.
func TestStampStreamSplitsALongLine(t *testing.T) {
	restore := maxLogLine
	maxLogLine = 8
	t.Cleanup(func() { maxLogLine = restore })
	path := filepath.Join(t.TempDir(), "f.log")
	log, err := openFeatureLog(path, 3, "", true, func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 6e6, time.UTC) })
	if err != nil {
		t.Fatal(err)
	}
	log.setStep("s")
	fmt.Fprint(log.output().Stdout, "0123456789abcdefXY\nshort\n")
	if err := log.close(); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	want := "2026-01-02T03:04:05.006Z 3 s | 01234567\n" +
		"2026-01-02T03:04:05.006Z 3 s | 89abcdef\n" +
		"2026-01-02T03:04:05.006Z 3 s | XY\n" +
		"2026-01-02T03:04:05.006Z 3 s | short\n"
	if got := string(data); got != want {
		t.Errorf("log:\n%s\nwant:\n%s", got, want)
	}
}

// A long line is cut after a space where its second half has one, so a URL
// stays whole for redaction, and never inside a UTF-8 character.
func TestLineCut(t *testing.T) {
	restore := maxLogLine
	maxLogLine = 8
	t.Cleanup(func() { maxLogLine = restore })
	for _, tc := range []struct {
		line string
		want int
	}{
		{"short", 5},
		{"exactly8", 8},
		{"see https://u:p@h", 8},  // no space in the second half: at the cut
		{"get it https://x", 7},   // after the space
		{"abcdefg\u00e9xyz", 7},   // é starts at 7 and ends past 8: before it
		{"abcdef\u00e9xyz", 8},    // é is 6–7: whole
		{"\u20ac\u20ac\u20ac", 6}, // € € €: before the third
	} {
		if got := lineCut([]byte(tc.line)); got != tc.want {
			t.Errorf("lineCut(%q) = %d, want %d", tc.line, got, tc.want)
		}
	}
}

// A log grown past its bound, or one written before lines were stamped, is
// kept as the older log when the next run starts, and never otherwise.
func TestFeatureLogRotatesBetweenRuns(t *testing.T) {
	restore := maxLogSize
	maxLogSize = 200
	t.Cleanup(func() { maxLogSize = restore })
	dir := t.TempDir()
	path := filepath.Join(dir, "f.log")
	if err := os.WriteFile(path, []byte("an old unstamped line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	now := func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }
	log, err := openFeatureLog(path, 1, "run 1 (boot)", true, now)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(log.output().Stdout, "first")
	_ = log.close()
	if older, _ := os.ReadFile(OlderLog(path)); string(older) != "an old unstamped line\n" {
		t.Errorf("older log %q, want the unstamped one", older)
	}
	// Small and stamped: kept as it is.
	log, _ = openFeatureLog(path, 2, "run 2 (boot)", true, now)
	_ = log.close()
	if older, _ := os.ReadFile(OlderLog(path)); string(older) != "an old unstamped line\n" {
		t.Errorf("a stamped log under its bound was rotated")
	}
	// A configuration's log, beside a run, never rotates.
	big := strings.Repeat("x", 300)
	log, _ = openFeatureLog(path, 2, "", false, now)
	fmt.Fprintln(log.output().Stdout, big)
	_ = log.close()
	if data, _ := os.ReadFile(path); !strings.Contains(string(data), big) {
		t.Fatalf("log lost the configuration's line")
	}
	log, _ = openFeatureLog(path, 3, "run 3 (boot)", true, now)
	_ = log.close()
	older, _ := os.ReadFile(OlderLog(path))
	if !strings.Contains(string(older), big) || !strings.Contains(string(older), " 1 - # run 1 (boot)") {
		t.Errorf("older log %q, want the grown one", older)
	}
	if current, _ := os.ReadFile(path); len(current) != 0 {
		t.Errorf("a new run's log holds %q before it wrote", current)
	}
}

// The reader merges the items' lines in time order, an item's older log
// before its current one, keeps an item's own order when stamps tie, selects
// a run, takes a tail, and redacts.
func TestLogReaderMergesTailsAndRedacts(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, lines ...string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.log.1", "legacy line", "2026-01-01T00:00:01.000Z 1 s | a1")
	write("a.log", "2026-01-01T00:00:03.000Z 2 s | a3", "2026-01-01T00:00:03.000Z 2 s ! a3b https://u:pw@example.com/x?token=abc&keep=1")
	write("b.log", "2026-01-01T00:00:02.000Z 1 t | b2", "2026-01-01T00:00:03.000Z 2 t | b3")

	reader := &LogReader{Dir: dir, Items: []string{"a", "b"}}
	defer reader.Close()
	records, err := readRecords(reader, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, record := range records {
		got = append(got, record.Item+":"+record.Text)
	}
	want := []string{"a:legacy line", "a:a1", "b:b2", "a:a3", "a:a3b https://u:REDACTED@example.com/x?token=REDACTED&keep=1", "b:b3"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("merged:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if records[4].Stream != provisionspec.LogStderr || records[4].Run != 2 || records[4].Step != "s" {
		t.Errorf("record %+v", records[4])
	}

	records, _ = readRecords(reader, 2)
	if len(records) != 2 || records[0].Text[:3] != "a3b" || records[1].Text != "b3" {
		t.Errorf("tail 2: %+v", records)
	}

	run := &LogReader{Dir: dir, Items: []string{"a", "b"}, Run: 1}
	defer run.Close()
	records, _ = readRecords(run, 0)
	if len(records) != 2 || records[0].Text != "a1" || records[1].Text != "b2" {
		t.Errorf("run 1: %+v", records)
	}
}

// readRecords is what the reader's Read sends.
func readRecords(reader *LogReader, tail int) ([]provisionspec.LogRecord, error) {
	var records []provisionspec.LogRecord
	err := reader.Read(tail, func(record provisionspec.LogRecord) error {
		records = append(records, record)
		return nil
	})
	return records, err
}

// Every line, tail 0, is merged as it is read, a chunk of each log at a
// time: lines past the first chunk of each still come in time order.
func TestLogReaderStreamsEveryLineInOrder(t *testing.T) {
	dir := t.TempDir()
	var a, b strings.Builder
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	padding := strings.Repeat("x", 1000)
	const lines = 300 // a few chunks of each log
	for i := range lines {
		fmt.Fprintf(&a, "%s 1 s | a%d %s\n", base.Add(time.Duration(2*i)*time.Millisecond).Format("2006-01-02T15:04:05.000Z"), i, padding)
		fmt.Fprintf(&b, "%s 1 s | b%d %s\n", base.Add(time.Duration(2*i+1)*time.Millisecond).Format("2006-01-02T15:04:05.000Z"), i, padding)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.log"), []byte(a.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.log"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	reader := &LogReader{Dir: dir, Items: []string{"a", "b"}}
	defer reader.Close()
	records, err := readRecords(reader, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 2*lines {
		t.Fatalf("%d records, want %d", len(records), 2*lines)
	}
	for i, record := range records {
		want := fmt.Sprintf("%s%d ", map[int]string{0: "a", 1: "b"}[i%2], i/2)
		if !strings.HasPrefix(record.Text, want) {
			t.Fatalf("record %d is %q, want %q first", i, record.Text[:min(len(record.Text), 12)], want)
		}
	}
	// And the reader is left at the logs' ends.
	if next, err := reader.Next(); err != nil || len(next) != 0 {
		t.Errorf("next after every line: %d records, %v", len(next), err)
	}
}

// A log that fails to open fails the read, and nothing else: the cleanup of
// the items not opened yet once panicked, which stops the agent.
func TestLogReaderReadAllFailsWhenALogWillNotOpen(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a symbolic link to itself needs privileges on Windows")
	}
	dir := t.TempDir()
	// A link to itself: opening it fails, and not as a missing file.
	if err := os.Symlink("a.log.1", filepath.Join(dir, "a.log.1")); err != nil {
		t.Fatal(err)
	}
	reader := &LogReader{Dir: dir, Items: []string{"a", "b"}}
	defer reader.Close()
	if _, err := readRecords(reader, 0); err == nil {
		t.Fatal("read a log that cannot be opened")
	}
}

// One Next reads a bounded piece of a log that grew past it; the next one
// reads on from there.
func TestLogReaderNextIsBounded(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.log")
	reader := &LogReader{Dir: dir, Items: []string{"a"}}
	defer reader.Close()
	if _, err := readRecords(reader, 10); err != nil {
		t.Fatal(err)
	}
	line := "2026-01-01T00:00:01.000Z 1 s | " + strings.Repeat("y", 1000) + "\n"
	total := 3 * maxFollowRead / len(line)
	if err := os.WriteFile(path, []byte(strings.Repeat(line, total)), 0o644); err != nil {
		t.Fatal(err)
	}
	read := 0
	for polls := 1; read < total; polls++ {
		records, err := reader.Next()
		if err != nil {
			t.Fatal(err)
		}
		if size := len(records) * len(line); size > maxFollowRead+readChunk {
			t.Fatalf("one Next read %d bytes", size)
		}
		read += len(records)
		if polls > 10 {
			t.Fatalf("read %d of %d lines in %d polls", read, total, polls)
		}
	}
	if read != total {
		t.Errorf("read %d lines, want %d", read, total)
	}
}

// An item added to a follow is read from its log's start, its lines of the
// run it was added in and after: the run before's, still in the log until
// the run rotates it, are not.
func TestLogReaderAddReadsTheRunOn(t *testing.T) {
	dir := t.TempDir()
	reader := &LogReader{Dir: dir}
	defer reader.Close()
	if _, err := readRecords(reader, 10); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.log"), []byte("2026-01-01T00:00:01.000Z 1 s | old\n2026-01-01T00:00:02.000Z 2 s | new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reader.Add("a", 2)
	records, err := reader.Next()
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].Item != "a" || records[0].Text != "new" {
		t.Errorf("added: %+v", records)
	}
}

// Following reads only ended lines, and reads on into the log a later run
// starts, once what was left of the one before has been.
func TestLogReaderFollowsAcrossRotation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a log is rotated under its readers on the Linux box that provisions, which Windows refuses")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "a.log")
	appendTo := func(text string) {
		t.Helper()
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = file.WriteString(text)
		_ = file.Close()
	}
	reader := &LogReader{Dir: dir, Items: []string{"a"}}
	defer reader.Close()
	if records, err := readRecords(reader, 10); err != nil || len(records) != 0 {
		t.Fatalf("empty: %v %v", records, err)
	}
	appendTo("2026-01-01T00:00:01.000Z 1 s | one\n2026-01-01T00:00:01.000Z 1 s | tw")
	records, _ := reader.Next()
	if len(records) != 1 || records[0].Text != "one" {
		t.Fatalf("next: %+v", records)
	}
	appendTo("o\n2026-01-01T00:00:02.000Z 1 s | left")
	if err := os.Rename(path, OlderLog(path)); err != nil {
		t.Fatal(err)
	}
	appendTo("2026-01-01T00:00:03.000Z 2 s | new\n")
	records, _ = reader.Next()
	var got []string
	for _, record := range records {
		got = append(got, record.Text)
	}
	if strings.Join(got, ",") != "two,left,new" {
		t.Errorf("across rotation: %v", got)
	}
}

// A feature reports when it and its step started and when it ended, in
// which run; a reprovision's run leaves a ready feature's times as they
// were.
func TestTrackerReportsTimes(t *testing.T) {
	tracker := NewTracker("")
	plan := &featurePlan{feature: provisionspec.Feature{Name: "f"}, done: make(chan struct{})}
	before := time.Now().UTC()
	tracker.start([]*featurePlan{plan}, 4, before)
	if status := tracker.Status(); status.Run != 4 || !status.RunStartedAt.Equal(before) {
		t.Errorf("run %d at %v", status.Run, status.RunStartedAt)
	}
	if feature := tracker.Status().Features["f"]; !feature.StartedAt.IsZero() {
		t.Errorf("a pending feature has started at %v", feature.StartedAt)
	}
	tracker.step("f", "one")
	first := tracker.Status().Features["f"]
	if first.StartedAt.Before(before) || first.StepStartedAt.IsZero() || first.Run != 4 {
		t.Errorf("first step: %+v", first)
	}
	time.Sleep(2 * time.Millisecond)
	tracker.step("f", "two")
	second := tracker.Status().Features["f"]
	if !second.StartedAt.Equal(first.StartedAt) || !second.StepStartedAt.After(first.StepStartedAt) {
		t.Errorf("second step: %+v", second)
	}
	tracker.finish(plan)
	done := tracker.Status().Features["f"]
	if done.EndedAt.Before(done.StartedAt) || !done.StepStartedAt.IsZero() || done.Step != "" {
		t.Errorf("done: %+v", done)
	}
	tracker.finished()

	tracker.start([]*featurePlan{{feature: provisionspec.Feature{Name: "f"}, satisfied: true}}, 5, time.Now())
	if kept := tracker.Status().Features["f"]; kept.Run != 4 || !kept.EndedAt.Equal(done.EndedAt) {
		t.Errorf("a run that found it ready changed its times: %+v", kept)
	}
}

// A reprovision's run says why it ran: a person's, or an automatic attempt.
func TestRunMarkerSaysWhy(t *testing.T) {
	b := newBox(t)
	b.runner.LogDir = "/var/log/discobox/provision"
	b.feature("f", map[string]string{
		provisionspec.FileName: "apiVersion: discobox.ai/provision/v1\nsteps:\n  - name: s\n    run: s.sh\n",
		"s.sh":                 "#!/bin/sh\ntest -e \"$DISCOBOX_PROVISION_FEATURE_DIR/ok\"\n",
	})
	tracker := NewTracker("")
	b.runner.Tracker = tracker
	features, err := provisionspec.Load(b.tree)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.runner.Provision(context.Background(), features, Options{}); err == nil {
		t.Fatal("the step passed")
	}
	if _, started := tracker.Rerun(); !started {
		t.Fatal("no reprovision")
	}
	_, _ = b.runner.Provision(context.Background(), features, Options{Retry: true})
	if log := b.read("var/log/discobox/provision/f.log"); !strings.Contains(log, "# run 2 (reprovision)") {
		t.Errorf("log:\n%s", log)
	}
}

// A step whose script leaves a process holding its stdout ends when the
// script does: the process is neither waited for nor cut off.
func TestStepEndsWhileADaemonHoldsItsOutput(t *testing.T) {
	restore := drainWait
	drainWait = 50 * time.Millisecond
	t.Cleanup(func() { drainWait = restore })
	b := newBox(t)
	b.runner.LogDir = "/var/log/discobox/provision"
	b.feature("f", map[string]string{
		provisionspec.FileName: "apiVersion: discobox.ai/provision/v1\nsteps:\n  - name: s\n    run: s.sh\n  - name: t\n    run: t.sh\n",
		"s.sh":                 "#!/bin/sh\n(sleep 0.5; echo from the daemon) &\necho started it\n",
		"t.sh":                 "#!/bin/sh\nsleep 1\necho t is done\n",
	})
	started := time.Now()
	if _, err := b.apply(); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(started); took > 1800*time.Millisecond {
		t.Errorf("the steps waited %v for the daemon", took)
	}
	// The daemon wrote while t ran: its line is still s's.
	log := b.read("var/log/discobox/provision/f.log")
	if !strings.Contains(log, " s | from the daemon") || strings.Contains(log, " t | from the daemon") {
		t.Errorf("the daemon's line is not s's:\n%s", log)
	}
}

func TestRedactLine(t *testing.T) {
	//nolint:gosec // G101: made-up values, the lines redaction is tested on.
	for line, want := range map[string]string{
		"no url here token=abc": "no url here token=abc",
		"GET https://h.example/p?X-Amz-Signature=abc&X-Amz-Date=1 200": "GET https://h.example/p?X-Amz-Signature=REDACTED&X-Amz-Date=1 200",
		"git clone https://user:secret@github.com/o/r.git":             "git clone https://user:REDACTED@github.com/o/r.git",
		"https://user@github.com/o/r.git":                              "https://user@github.com/o/r.git",
		`fetch "https://x/y?github_token=t1&a=b#frag?sig=no"`:          `fetch "https://x/y?github_token=REDACTED&a=b#frag?sig=REDACTED"`,
		"https://x/y?Access_Token=t&KEY=k&keyboard=1&monkey=2":         "https://x/y?Access_Token=REDACTED&KEY=REDACTED&keyboard=1&monkey=2",
		"https://x/y?X%2DAmz%2DSignature=s":                            "https://x/y?X%2DAmz%2DSignature=REDACTED",
		"https://ghp_0123456789abcdefghij@github.com/o/r.git":          "https://REDACTED@github.com/o/r.git",
		"ssh://git@github.com/o/r.git":                                 "ssh://git@github.com/o/r.git",
		"https://app.example/cb#access_token=t&state=s":                "https://app.example/cb#access_token=REDACTED&state=s",
		"https://app.example/p#section-2":                              "https://app.example/p#section-2",
		"https://x/y#a?token=t":                                        "https://x/y#a?token=REDACTED",
		"https://app/#/cb?code=abc&state=s":                            "https://app/#/cb?code=REDACTED&state=s",
		"https://h/p?next=/x&token=t#/cb?code=c":                       "https://h/p?next=/x&token=REDACTED#/cb?code=REDACTED",
	} {
		if got := RedactLine(line); got != want {
			t.Errorf("RedactLine(%q) = %q, want %q", line, got, want)
		}
	}
}

// A tail is read from the log's end, not the whole of it, and its first line
// is whole wherever the window lands.
func TestLogReaderReadsATailFromTheEnd(t *testing.T) {
	restore := maxLogLine
	maxLogLine = 8
	t.Cleanup(func() { maxLogLine = restore })
	dir := t.TempDir()
	var b strings.Builder
	for i := range 2000 {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	if err := os.WriteFile(filepath.Join(dir, "f.log"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	reader := &LogReader{Dir: dir, Items: []string{"f"}}
	defer reader.Close()
	records, err := readRecords(reader, 3)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, record := range records {
		got = append(got, record.Text)
	}
	if strings.Join(got, ",") != "line 1997,line 1998,line 1999" {
		t.Fatalf("read %q", got)
	}
	if offset, _ := reader.cursors[0].file.Seek(0, io.SeekCurrent); offset != int64(b.Len()) {
		t.Fatalf("left at %d, want the end, %d", offset, b.Len())
	}
	whole := &LogReader{Dir: dir, Items: []string{"f"}}
	defer whole.Close()
	all, err := readRecords(whole, 0)
	if err != nil || len(all) != 2000 {
		t.Fatalf("every line: %d, %v", len(all), err)
	}
}

// A boot's wiring opens its run and its provisioning goes on in it, in the
// log the wiring wrote, neither rotated nor marked again however large it is;
// a run taken after the wiring's leaves its mark stale.
func TestABootIsOneRun(t *testing.T) {
	if bootID() == "" {
		t.Skip("no boot to name")
	}
	restore := maxLogSize
	maxLogSize = 10
	t.Cleanup(func() { maxLogSize = restore })
	b := newBox(t)
	b.runner.LogDir = "/var/log/discobox/provision"
	b.feature("f", map[string]string{
		provisionspec.FileName: "apiVersion: discobox.ai/provision/v1\nsteps:\n  - name: e\n    env: {vars: {F: one}}\n  - name: s\n    run: s.sh\n",
		"s.sh":                 "#!/bin/sh\necho hello\n",
	})
	features, err := provisionspec.Load(b.tree)
	if err != nil {
		t.Fatal(err)
	}
	wire := func() {
		t.Helper()
		if err := b.runner.Wire(context.Background(), features, Options{}); err != nil {
			t.Fatal(err)
		}
	}
	older := filepath.Join(b.root, "var/log/discobox/provision/f.log.1")
	// The boot wires twice, as a box's wire unit and its agent's start do,
	// each writing the env step to the log, which is past its size.
	wire()
	wire()
	b.mustApply()
	if run := b.runner.Records.Run(); run != 1 {
		t.Fatalf("run %d after a boot, want 1", run)
	}
	log := b.read("var/log/discobox/provision/f.log")
	if strings.Count(log, "# run ") != 1 || !strings.Contains(log, " 1 e # started") || !strings.Contains(log, " 1 s | hello") {
		t.Errorf("log:\n%s", log)
	}
	if _, err := os.Stat(older); err == nil {
		t.Error("the boot's provisioning rotated the log its wiring wrote")
	}
	// Another provisioning in the same boot, a person's, is a run of its
	// own, and rotates the log.
	b.mustApply()
	if run := b.runner.Records.Run(); run != 2 {
		t.Fatalf("run %d after a second, want 2", run)
	}
	if _, err := os.Stat(older); err != nil {
		t.Errorf("the second run did not rotate the log: %v", err)
	}
	// A wiring whose boot pass never began, then a reprovision: the
	// wiring's mark names a run that is no longer the latest, and the next
	// wiring takes a number of its own rather than writing into the retry's.
	wire()
	b.opts = Options{Retry: true}
	b.mustApply()
	wire()
	if run := b.runner.Records.Run(); run != 5 {
		t.Fatalf("run %d after a wiring, a retry and a wiring, want 5", run)
	}
}

// A run's lines are found wherever they are in the log, not only in its
// tail's window.
func TestLogReaderFindsARunAnywhere(t *testing.T) {
	restore := maxLogLine
	maxLogLine = 8
	t.Cleanup(func() { maxLogLine = restore })
	dir := t.TempDir()
	var b strings.Builder
	at := "2026-12-01T10:00:00.000Z"
	b.WriteString(at)
	b.WriteString(" 1 s | from run one\n")
	for i := range 2000 {
		fmt.Fprintf(&b, "%s 2 s | line %d\n", at, i)
	}
	if err := os.WriteFile(filepath.Join(dir, "f.log"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	reader := &LogReader{Dir: dir, Items: []string{"f"}, Run: 1}
	defer reader.Close()
	records, err := readRecords(reader, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].Text != "from run one" {
		t.Fatalf("run 1 read %+v", records)
	}
}

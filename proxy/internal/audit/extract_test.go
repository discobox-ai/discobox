package audit

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/modelusage"
	"github.com/discobox-ai/discobox/pkg/wsrecord"
	"gorm.io/gorm"
)

const usageSSE = "event: message_start\n" +
	`data: {"type":"message_start","message":{"id":"msg_1","model":"claude-opus-5-5","usage":{"input_tokens":10,"cache_creation_input_tokens":100,"cache_read_input_tokens":1000,"output_tokens":1}}}` + "\n\n" +
	"event: message_delta\n" +
	`data: {"type":"message_delta","usage":{"output_tokens":50}}` + "\n\n"

var anthropicRoutes = []modelusage.Route{{Hosts: []string{"api.anthropic.com"}, Paths: []string{"/v1/messages"}, Format: modelusage.FormatAnthropicMessages}}

func openUsageRecorder(t *testing.T) *Recorder {
	t.Helper()
	dir := t.TempDir()
	recorder, err := Open(context.Background(), filepath.Join(dir, "audit.db"), 64, true, Telemetry{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = recorder.Close() })
	recorder.ConfigureBodySpool(filepath.Join(dir, "spool"))
	recorder.ConfigureStreamSpool(filepath.Join(dir, "spool"), 64)
	recorder.StartUsage()
	return recorder
}

// recordModelResponse spools body as a response and records its exchange the
// way the proxy does: the format its client's routes give it, the hold taken
// before the spool closes.
func recordModelResponse(t *testing.T, r *Recorder, clientID, body string, header http.Header, secrets ...string) {
	t.Helper()
	record, spool, err := r.BeginBody(clientID, BodyKindResponse)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := spool.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	format := r.UsageFormat(clientID, http.MethodPost, "api.anthropic.com", "https://api.anthropic.com/v1/messages", false)
	if format != "" {
		r.HoldForUsage(record.File)
	}
	_ = spool.Close()
	if header == nil {
		header = http.Header{}
	}
	header.Set("Content-Type", "text/event-stream")
	r.RecordHTTP(HTTPEvent{
		Time:               time.Now().UTC(),
		ClientID:           clientID,
		Method:             http.MethodPost,
		URL:                "https://api.anthropic.com/v1/messages",
		Host:               "api.anthropic.com",
		Status:             http.StatusOK,
		ResponseHeaders:    header,
		ResponseBodyFile:   record.File,
		ResponseBodyFormat: record.Format,
		ResponseBodyBytes:  spool.Bytes(),
		SwappedSecretIDs:   secrets,
		UsageFormat:        format,
	})
}

func waitForUsage(t *testing.T, r *Recorder, clientID string, since time.Time, done func(ClientUsage) bool) ClientUsage {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		got, err := r.Usage(context.Background(), clientID, since)
		if err != nil {
			t.Fatal(err)
		}
		if done(got) {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("usage of %s never settled: %+v", clientID, got)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitForHTTPRows polls until clientID has want HTTP rows: the writer inserts a
// recorded event after RecordHTTP returns.
func waitForHTTPRows(t *testing.T, r *Recorder, clientID string, want int) []HTTPExchange {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		rows, err := r.ListHTTP(context.Background(), QueryOptions{ClientID: clientID})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == want {
			return rows
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s has %d http rows, want %d", clientID, len(rows), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func oneModel(requests int64) func(ClientUsage) bool {
	return func(u ClientUsage) bool { return len(u.Models) == 1 && u.Models[0].Requests == requests }
}

func TestExtractorRecordsAResponseAndItsRollup(t *testing.T) {
	r := openUsageRecorder(t)
	r.SetUsageRoutes(map[string][]modelusage.Route{"sbx-1": anthropicRoutes})
	start := time.Now().UTC().Add(-time.Second)
	recordModelResponse(t, r, "sbx-1", usageSSE, nil)
	recordModelResponse(t, r, "sbx-1", usageSSE, nil)
	got := waitForUsage(t, r, "sbx-1", start, oneModel(2))
	want := modelusage.Counts{Input: 20, CacheWrite: 200, CacheRead: 2000, Output: 100}
	if got.Models[0].Model != "claude-opus-5-5" || got.Models[0].Counts != want {
		t.Fatalf("rollup = %+v, want %+v", got.Models[0], want)
	}
	if got.SeriesID == "" {
		t.Fatal("no series ID")
	}
	if got.Task == nil || len(got.Task.Models) != 1 || got.Task.Models[0].Counts != want {
		t.Fatalf("task = %+v, want both responses", got.Task)
	}
	rows, err := r.ListHTTP(context.Background(), QueryOptions{ClientID: "sbx-1"})
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows = %d, %v", len(rows), err)
	}
	for _, row := range rows {
		if row.Usage.State != UsageStateRecorded || row.Usage.OutputTokens != 50 || row.Usage.Version != UsageExtractorVersion {
			t.Fatalf("row usage = %+v", row.Usage)
		}
		if r.heldForUsage(row.ResponseBodyFile) {
			t.Fatalf("%s still held after it was read", row.ResponseBodyFile)
		}
	}
	// A task begun after both is empty.
	later, err := r.Usage(context.Background(), "sbx-1", time.Now().UTC().Add(time.Second))
	if err != nil || len(later.Task.Models) != 0 {
		t.Fatalf("later task = %+v, %v", later.Task, err)
	}
}

// A route declared after the traffic reads what was recorded, and declaring it
// again reads nothing twice.
func TestExtractorBackPopulatesWhenRoutesChange(t *testing.T) {
	r := openUsageRecorder(t)
	recordModelResponse(t, r, "sbx-1", usageSSE, nil)
	waitForHTTPRows(t, r, "sbx-1", 1)
	if got, _ := r.Usage(context.Background(), "sbx-1", time.Time{}); len(got.Models) != 0 {
		t.Fatalf("usage before any route = %+v", got)
	}
	r.SetUsageRoutes(map[string][]modelusage.Route{"sbx-1": anthropicRoutes})
	waitForUsage(t, r, "sbx-1", time.Time{}, oneModel(1))
	// The same routes again change nothing; a route that no longer covers it
	// takes it back out.
	r.SetUsageRoutes(map[string][]modelusage.Route{"sbx-1": anthropicRoutes})
	r.SetUsageRoutes(map[string][]modelusage.Route{"sbx-1": {{Hosts: []string{"api.anthropic.com"}, Paths: []string{"/v1/complete"}, Format: modelusage.FormatAnthropicMessages}}})
	waitForUsage(t, r, "sbx-1", time.Time{}, func(u ClientUsage) bool { return len(u.Models) == 0 })
	r.SetUsageRoutes(map[string][]modelusage.Route{"sbx-1": anthropicRoutes})
	got := waitForUsage(t, r, "sbx-1", time.Time{}, oneModel(1))
	if got.Models[0].Output != 50 {
		t.Fatalf("rollup after back-population = %+v", got.Models[0])
	}
}

// A response whose recording is gone before it is read is unavailable, and
// counts nothing.
func TestExtractorMarksAReclaimedRecordingUnavailable(t *testing.T) {
	r := openUsageRecorder(t)
	recordModelResponse(t, r, "sbx-1", usageSSE, nil)
	rows := waitForHTTPRows(t, r, "sbx-1", 1)
	removeSpool(r.bodyDir, rows[0].ResponseBodyFile)
	r.SetUsageRoutes(map[string][]modelusage.Route{"sbx-1": anthropicRoutes})
	deadline := time.Now().Add(5 * time.Second)
	for {
		row, err := r.GetHTTP(context.Background(), rows[0].ID, "sbx-1")
		if err != nil {
			t.Fatal(err)
		}
		if row.Usage.State == UsageStateUnavailable {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("row usage = %+v, want unavailable", row.Usage)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got, _ := r.Usage(context.Background(), "sbx-1", time.Time{}); len(got.Models) != 0 {
		t.Fatalf("usage = %+v, want nothing counted", got)
	}
}

// The age sweep takes the rows and leaves the rollup; a purge takes both, and
// what is counted after it is a new series.
func TestRollupOutlivesTheSweepAndGoesWithAPurge(t *testing.T) {
	r := openUsageRecorder(t)
	r.SetUsageRoutes(map[string][]modelusage.Route{"sbx-1": anthropicRoutes})
	recordModelResponse(t, r, "sbx-1", usageSSE, nil)
	first := waitForUsage(t, r, "sbx-1", time.Time{}, oneModel(1))
	if _, err := r.Sweep(context.Background(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, err := r.Usage(context.Background(), "sbx-1", time.Now().Add(-time.Hour))
	if err != nil || len(got.Models) != 1 || got.Models[0].Output != 50 {
		t.Fatalf("usage after the sweep = %+v, %v; want the rollup kept", got, err)
	}
	if len(got.Task.Models) != 0 {
		t.Fatalf("task after the sweep = %+v, want no rows left to sum", got.Task)
	}
	if _, err := r.PurgeClient(context.Background(), "sbx-1"); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.Usage(context.Background(), "sbx-1", time.Time{}); len(got.Models) != 0 || got.SeriesID != "" {
		t.Fatalf("usage after the purge = %+v", got)
	}
	// The writer drops a purged client's rows for a day; past that, what is
	// counted is a new series.
	r.purged = nil
	recordModelResponse(t, r, "sbx-1", usageSSE, nil)
	again := waitForUsage(t, r, "sbx-1", time.Time{}, oneModel(1))
	if again.SeriesID == "" || again.SeriesID == first.SeriesID {
		t.Fatalf("series after the purge = %q, want a new one (was %q)", again.SeriesID, first.SeriesID)
	}
}

// A read of a client's usage sees its rollup and its series together: a count
// is never reported without the series it belongs to.
func TestUsageNeverReportsACountWithoutItsSeries(t *testing.T) {
	r := openUsageRecorder(t)
	for i := range 20 {
		clientID := fmt.Sprintf("sbx-%d", i)
		r.SetUsageRoutes(map[string][]modelusage.Route{clientID: anthropicRoutes})
		recordModelResponse(t, r, clientID, usageSSE, nil)
		deadline := time.Now().Add(10 * time.Second)
		for {
			got, err := r.Usage(context.Background(), clientID, time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Models) > 0 {
				if got.SeriesID == "" {
					t.Fatalf("usage of %s = %+v: a count with no series", clientID, got)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("usage of %s never counted", clientID)
			}
		}
	}
}

func TestExtractorKeepsTheNewestPlanPerSecret(t *testing.T) {
	r := openUsageRecorder(t)
	r.SetUsageRoutes(map[string][]modelusage.Route{"sbx-1": anthropicRoutes})
	header := http.Header{}
	header.Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.25")
	header.Set("Anthropic-Ratelimit-Unified-5h-Reset", "1796200000")
	recordModelResponse(t, r, "sbx-1", usageSSE, header, "sec_oauth")
	got := waitForUsage(t, r, "sbx-1", time.Time{}, func(u ClientUsage) bool { return len(u.Plans) == 1 })
	if got.Plans[0].SecretID != "sec_oauth" || len(got.Plans[0].Windows) != 1 || got.Plans[0].Windows[0].Utilization != 0.25 {
		t.Fatalf("plans = %+v", got.Plans)
	}
}

// A WebSocket connection's responses are recorded as its server sends them,
// before the connection ends, and reading its recording once it has ended
// counts none of them twice.
func TestExtractorRecordsWebSocketResponsesAsTheyCome(t *testing.T) {
	r := openUsageRecorder(t)
	routes := []modelusage.Route{{Hosts: []string{"chatgpt.com"}, Paths: []string{"/backend-api/codex/responses"}, Format: modelusage.FormatOpenAIResponses}}
	r.SetUsageRoutes(map[string][]modelusage.Route{"sbx-1": routes})
	format := r.UsageFormat("sbx-1", http.MethodGet, "chatgpt.com", "https://chatgpt.com/backend-api/codex/responses", true)
	if format != modelusage.FormatOpenAIResponses {
		t.Fatalf("UsageFormat = %q", format)
	}
	record, session, err := r.BeginUpgradeStream("sbx-1", "websocket", "", format)
	if err != nil {
		t.Fatal(err)
	}
	completed := `{"type":"response.completed","response":{"id":"resp_1","model":"gpt-5.5-codex","usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":900},"output_tokens":10}}}`
	session.RecordChunk(StreamClientToServer, maskedTextFrame([]byte(`{"type":"response.create"}`)))
	session.RecordChunk(StreamServerToClient, textFrame([]byte(`{"type":"response.created"}`)))
	session.RecordChunk(StreamServerToClient, textFrame([]byte(completed)))
	got := waitForUsage(t, r, "sbx-1", time.Time{}, oneModel(1))
	if got.Models[0].Input != 100 || got.Models[0].CacheRead != 900 {
		t.Fatalf("rollup while the connection is open = %+v", got.Models[0])
	}
	_ = session.Close()
	r.RecordHTTP(HTTPEvent{
		Time: time.Now().UTC(), ClientID: "sbx-1", Method: http.MethodGet, Status: http.StatusSwitchingProtocols,
		URL: "https://chatgpt.com/backend-api/codex/responses", Host: "chatgpt.com",
		Upgrade: true, UpgradeType: "websocket", StreamSessionID: record.SessionID, StreamFile: record.File, StreamFormat: wsrecord.Format,
		UsageFormat: format,
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		rows, _ := r.ListHTTP(context.Background(), QueryOptions{ClientID: "sbx-1"})
		if len(rows) == 1 && rows[0].Usage.State == UsageStateConnection {
			responses, err := r.ListWebSocketResponses(context.Background(), "sbx-1", record.SessionID)
			if err != nil || len(responses) != 1 || responses[0].Usage.ResponseID != "resp_1" {
				t.Fatalf("responses = %+v, %v", responses, err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("connection row never read: %+v", rows)
		}
		time.Sleep(10 * time.Millisecond)
	}
	got = waitForUsage(t, r, "sbx-1", time.Now().Add(-time.Hour), oneModel(1))
	if got.Models[0].Input != 100 {
		t.Fatalf("rollup after the connection's row was read = %+v", got.Models[0])
	}
	// The connection's own row is no request: the task holds the one
	// response, as the rollup does.
	if len(got.Task.Models) != 1 || got.Task.Models[0].Model != "gpt-5.5-codex" || got.Task.Models[0].Requests != 1 {
		t.Fatalf("task = %+v, want the one response alone", got.Task)
	}

	// A route no longer declared takes the responses out of the totals, and
	// the connection's row, never counted, takes nothing.
	r.SetUsageRoutes(map[string][]modelusage.Route{"sbx-1": {}})
	waitForUsage(t, r, "sbx-1", time.Time{}, func(u ClientUsage) bool { return len(u.Models) == 0 })
	var rollups []UsageRollup
	if err := r.db.Where("client_id = ?", "sbx-1").Find(&rollups).Error; err != nil {
		t.Fatal(err)
	}
	for _, rollup := range rollups {
		if rollup.Requests != 0 || rollup.InputTokens != 0 {
			t.Fatalf("rollup after the route went = %+v, want nothing left", rollups)
		}
	}
}

// A connection open longer than the retention has the rows of its oldest
// responses swept while its recording stays; reading the recording when the
// connection ends counts none of them again.
func TestReadingALongConnectionCountsNothingTheSweepTook(t *testing.T) {
	dir := t.TempDir()
	r, err := Open(context.Background(), filepath.Join(dir, "audit.db"), 64, true, Telemetry{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	r.ConfigureBodySpool(filepath.Join(dir, "spool"))
	r.ConfigureStreamSpool(filepath.Join(dir, "spool"), 64)
	const retention = 200 * time.Millisecond
	r.ConfigureRetention(retention)
	r.StartUsage()
	routes := []modelusage.Route{{Hosts: []string{"chatgpt.com"}, Paths: []string{"/backend-api/codex/responses"}, Format: modelusage.FormatOpenAIResponses}}
	r.SetUsageRoutes(map[string][]modelusage.Route{"sbx-1": routes})
	format := r.UsageFormat("sbx-1", http.MethodGet, "chatgpt.com", "https://chatgpt.com/backend-api/codex/responses", true)
	record, session, err := r.BeginUpgradeStream("sbx-1", "websocket", "", format)
	if err != nil {
		t.Fatal(err)
	}
	completed := `{"type":"response.completed","response":{"id":"resp_1","model":"gpt-5.5-codex","usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":900},"output_tokens":10}}}`
	session.RecordChunk(StreamServerToClient, textFrame([]byte(completed)))
	waitForUsage(t, r, "sbx-1", time.Time{}, oneModel(1))

	time.Sleep(2 * retention)
	if _, err := r.Sweep(context.Background(), time.Now().Add(-retention)); err != nil {
		t.Fatal(err)
	}
	if responses, _ := r.ListWebSocketResponses(context.Background(), "sbx-1", record.SessionID); len(responses) != 0 {
		t.Fatalf("the sweep left %d responses", len(responses))
	}
	_ = session.Close()
	r.RecordHTTP(HTTPEvent{
		Time: time.Now().UTC(), ClientID: "sbx-1", Method: http.MethodGet, Status: http.StatusSwitchingProtocols,
		URL: "https://chatgpt.com/backend-api/codex/responses", Host: "chatgpt.com",
		Upgrade: true, UpgradeType: "websocket", StreamSessionID: record.SessionID, StreamFile: record.File, StreamFormat: wsrecord.Format,
		UsageFormat: format,
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		rows, _ := r.ListHTTP(context.Background(), QueryOptions{ClientID: "sbx-1"})
		if len(rows) == 1 && rows[0].Usage.State == UsageStateConnection {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("connection row never read: %+v", rows)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got, _ := r.Usage(context.Background(), "sbx-1", time.Time{}); len(got.Models) != 1 || got.Models[0].Requests != 1 {
		t.Fatalf("usage after reading the connection = %+v, want the one response once", got.Models)
	}
}

func textFrame(payload []byte) []byte {
	return append(frameHead(payload, false), payload...)
}

func maskedTextFrame(payload []byte) []byte {
	head := frameHead(payload, true)
	key := []byte{1, 2, 3, 4}
	head = append(head, key...)
	masked := make([]byte, len(payload))
	for i, b := range payload {
		masked[i] = b ^ key[i%4]
	}
	return append(head, masked...)
}

func frameHead(payload []byte, masked bool) []byte {
	head := []byte{0x81}
	mask := byte(0)
	if masked {
		mask = 0x80
	}
	switch n := len(payload); {
	case n < 126:
		head = append(head, mask|byte(n))
	default:
		head = append(head, mask|126, byte(n>>8), byte(n))
	}
	return head
}

// A task's sums start where its reported start does: once the retention has
// passed the send, a record older than it is not counted, even while the
// sweep has not taken it yet, so the task does not shrink as the sweep runs.
func TestATasksSumsStartAtItsStartNotItsSend(t *testing.T) {
	dir := t.TempDir()
	r, err := Open(context.Background(), filepath.Join(dir, "audit.db"), 64, true, Telemetry{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	r.ConfigureBodySpool(filepath.Join(dir, "spool"))
	r.ConfigureStreamSpool(filepath.Join(dir, "spool"), 64)
	const retention = 200 * time.Millisecond
	r.ConfigureRetention(retention)
	r.StartUsage()
	r.SetUsageRoutes(map[string][]modelusage.Route{"sbx-1": anthropicRoutes})
	since := time.Now().UTC().Add(-time.Second)
	recordModelResponse(t, r, "sbx-1", usageSSE, nil)
	waitForUsage(t, r, "sbx-1", since, oneModel(1))

	time.Sleep(2 * retention)
	got, err := r.Usage(context.Background(), "sbx-1", since)
	if err != nil {
		t.Fatal(err)
	}
	if got.Task == nil || !got.Task.Start.After(since) {
		t.Fatalf("task = %+v, want its start moved to the retention", got.Task)
	}
	if len(got.Task.Models) != 0 {
		t.Fatalf("task = %+v, want nothing from before its start, swept or not", got.Task)
	}
}

// A task's sums read one client's records from the task's start by the
// client and creation time index, not every record the client has in
// retention: the query runs every report on the writer's one connection.
func TestTaskSumsReadByClientAndCreationTime(t *testing.T) {
	r := openUsageRecorder(t)
	for index, table := range map[string]any{"idx_http_exchanges_client_created": &HTTPExchange{}, "idx_websocket_responses_client_created": &WebSocketResponse{}} {
		query := r.db.ToSQL(func(tx *gorm.DB) *gorm.DB {
			var sums []struct{ Model string }
			return taskSums(tx, table, "sbx-1", time.Now().UTC()).Find(&sums)
		})
		var plan []struct {
			ID      int
			Parent  int
			NotUsed int
			Detail  string
		}
		if err := r.db.Raw("EXPLAIN QUERY PLAN " + query).Scan(&plan).Error; err != nil {
			t.Fatal(err)
		}
		found := false
		for _, step := range plan {
			found = found || strings.Contains(step.Detail, "USING INDEX "+index+" (client_id=? AND created_at>?)")
		}
		if !found {
			t.Errorf("plan for %s = %+v, want it to search %s by client and creation time", query, plan, index)
		}
	}
}

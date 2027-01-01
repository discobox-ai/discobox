package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/agentreport"
	"github.com/discobox-ai/discobox/pkg/agentsummary"
)

// listSandboxes reads a server's sandbox listing. Every command that lists
// sandboxes reads it here, so the rows are the same whichever server answered
// (ADR 27-01-01-612 §3): each has its pool and harness config, and the summary
// of its agent report.
//
// It asks for a compact listing unless params.Compact is already set, which
// only `ls --full` does, for the whole report. A server older than compact
// ignores the parameter, so its rows are reduced here by the function that the
// server uses (agentsummary.Compact).
func listSandboxes(ctx context.Context, client *apiclientgen.Client, params apiclientgen.ListSandboxesParams) ([]apimodel.Sandbox, error) {
	if !params.Compact.Set {
		params.Compact = apiclientgen.NewOptBool(true)
	}
	res, err := client.ListSandboxes(ctx, params)
	if err != nil {
		return nil, err
	}
	body, err := expectResponse[apimodel.ListSandboxesBody](res)
	if err != nil {
		return nil, err
	}
	embedListed(body)
	for i := range body.Sandboxes {
		row := &body.Sandboxes[i]
		// A server from before `name` leaves it to be worked out, partly from
		// the report that is reduced next.
		if !row.Name.IsSet() {
			row.Name.SetTo(sandboxName(*row))
		}
		if params.Compact.Value {
			agentsummary.Compact(row)
		} else if err := reduceListedReport(row); err != nil {
			return nil, err
		}
	}
	return body.Sandboxes, nil
}

// reduceListedReport leaves in a row's agent report what a server keeps of one
// (ADR 26-12-31-025 §2), when the server is an older one that sends the report
// whole, with the command lines of the box's processes. So `ls --full` prints
// the same of a box whichever server answered. Every whole report has ports, and
// a reduced one never does. A report without them is left as it came, so that
// this CLI prints what a later server adds to the reduced one.
func reduceListedReport(row *apimodel.Sandbox) error {
	report, ok := row.Runtime.AgentStatus.Get()
	if _, sentWhole := report["ports"]; !ok || !sentWhole {
		return nil
	}
	whole := make(map[string]json.RawMessage, len(report))
	for name, value := range report {
		whole[name] = json.RawMessage(value)
	}
	encoded, err := json.Marshal(whole)
	if err != nil {
		return fmt.Errorf("discobox %s: agent report: %w", row.ID, err)
	}
	reduced, err := agentreport.Reduce(encoded)
	if err != nil {
		return fmt.Errorf("discobox %s: agent report: %w", row.ID, err)
	}
	var kept apiclientgen.SandboxRuntimeAgentStatus
	if err := kept.UnmarshalJSON(reduced); err != nil {
		return fmt.Errorf("discobox %s: agent report: %w", row.ID, err)
	}
	row.Runtime.AgentStatus.SetTo(kept)
	return nil
}

// listSandboxSummaries is the project's listing with the agent report
// summarized: what a command reads that needs only row fields (ADR
// 26-12-07-683 §2).
func listSandboxSummaries(ctx context.Context, client *apiclientgen.Client, projectID string) ([]apimodel.Sandbox, error) {
	return listSandboxes(ctx, client, apiclientgen.ListSandboxesParams{
		ProjectId: projectID,
		View:      apiclientgen.NewOptListSandboxesView(apiclientgen.ListSandboxesViewSummary),
	})
}

// embedListed gives each row of a compact listing the pool and harness config
// its IDs name. An ID the listing has no entry for leaves the row without one, as a server
// embeds nothing for a pool or harness config it no longer has. Rows on one
// pool share what it points to, so no reader may change it in place.
func embedListed(body *apimodel.ListSandboxesBody) {
	pools := make(map[string]apimodel.Pool, len(body.Pools))
	for _, pool := range body.Pools {
		pools[pool.ID] = pool
	}
	configs := make(map[string]apimodel.HarnessConfig, len(body.HarnessConfigs))
	for _, config := range body.HarnessConfigs {
		configs[config.ID] = config
	}
	for i := range body.Sandboxes {
		row := &body.Sandboxes[i]
		if pool, ok := pools[row.PoolId.Or("")]; ok {
			row.Pool.SetTo(pool)
		}
		if config, ok := configs[row.Config.HarnessConfigId.Or("")]; ok {
			row.HarnessConfig.SetTo(config)
		}
	}
}

// listedPool and listedHarness are how `ls -o json` names a row's pool and
// harness config, in the form `discobox events` names them (ADR 27-01-01-612
// §5).
type listedPool struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type listedHarness struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// sandboxListRow is a listed sandbox as `ls -o json` prints it: with references
// in place of its pool and harness config, or with both whole when full, and
// with the name of its server when the listing spans more than one (server is
// empty when it does not).
func sandboxListRow(sandbox apimodel.Sandbox, server string, full bool) (json.RawMessage, error) {
	type field struct {
		name  string
		value any
	}
	var fields []field
	if server != "" {
		fields = append(fields, field{"server", server})
	}
	if !full {
		if pool, ok := sandbox.Pool.Get(); ok {
			fields = append(fields, field{"pool", listedPool{ID: pool.ID, Name: pool.Name}})
		}
		if config, ok := sandbox.HarnessConfig.Get(); ok {
			fields = append(fields, field{"harnessConfig", listedHarness{ID: config.ID, Slug: config.Slug, Name: config.Name}})
		}
		sandbox.Pool.Reset()
		sandbox.HarnessConfig.Reset()
	}
	// Through a pointer: the generated types encode themselves only from one,
	// and a value falls back to reflection that cannot encode an unset
	// optional field.
	body, err := json.Marshal(&sandbox)
	if err != nil {
		return nil, err
	}
	out := []byte{'{'}
	for _, field := range fields {
		value, err := json.Marshal(field.value)
		if err != nil {
			return nil, err
		}
		out = fmt.Appendf(out, "%q:%s,", field.name, value)
	}
	// A sandbox always has fields of its own (its id is required), so what
	// follows a comma is never the closing brace.
	return append(out, body[1:]...), nil
}

// sandboxListRows is sandboxListRow for each row, serverOf naming each row's server
// by its ID, or nil.
func sandboxListRows(sandboxes []apimodel.Sandbox, serverOf map[string]string, full bool) ([]json.RawMessage, error) {
	rows := make([]json.RawMessage, 0, len(sandboxes))
	for _, sandbox := range sandboxes {
		row, err := sandboxListRow(sandbox, serverOf[sandbox.ID], full)
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// fullFlagUsage is --full's help on the two commands that print a listing as
// JSON.
const fullFlagUsage = "With -o json, print each discobox's whole pool, harness config, and agent report"

// checkFullFlag refuses --full where it would change nothing.
func (a *App) checkFullFlag(full bool) error {
	if full && (a.output != "json" || a.quiet) {
		return fmt.Errorf("--full changes only the JSON output; add -o json, without -q")
	}
	return nil
}

// newestCreated is the order every listing prints its rows in.
func newestCreated(sandboxes []apimodel.Sandbox) []apimodel.Sandbox {
	return sortedByRecency(sandboxes, func(sandbox apimodel.Sandbox) time.Time { return sandbox.CreatedAt })
}

package cli

import (
	"context"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/tui"
)

// BoxSettings reads what the console's settings form edits, off the sandbox as
// `discobox admin box get` prints it.
func (d *apiDataSource) BoxSettings(ctx context.Context, sandboxID string) (tui.BoxSettings, error) {
	sandbox, err := getSandbox(ctx, d.client, d.projectID, sandboxID)
	if err != nil {
		return tui.BoxSettings{}, err
	}
	return tui.BoxSettings{
		// The form sends a name only when it is changed from this.
		Name:        terminalSafe(sandbox.Config.Name),
		HarnessID:   sandbox.Config.HarnessConfigId.Or(""),
		Egress:      windowEgress(sandbox.Egress.Value),
		DiscoboxAPI: sandbox.DiscoboxApi.Or(false),
	}, nil
}

// UpdateBox is `discobox admin box update` from the settings form: the form's
// answers as the sandboxChange the command's flags make, built into the
// request by the same body. The harness goes by its config ID, which the
// window holds, rather than through the selector --harness takes.
func (d *apiDataSource) UpdateBox(ctx context.Context, sandboxID string, update tui.BoxSettingsUpdate) error {
	defer d.changedBox(sandboxID)
	change := sandboxChange{
		name:            update.Name,
		harnessConfigID: update.Harness,
		egress:          egressChange{allow: update.EgressAllow, deny: update.EgressDeny, passthrough: update.EgressPassthrough},
		discoboxAPI:     update.DiscoboxAPI,
	}
	body, err := change.body(storedEgress(ctx, d.client, d.projectID, sandboxID))
	if err != nil {
		return err
	}
	res, err := d.client.UpdateSandbox(ctx, body, apiclientgen.UpdateSandboxParams{ProjectId: d.projectID, SandboxId: sandboxID})
	if err != nil {
		return err
	}
	_, err = expectResponse[apimodel.Sandbox](res)
	return err
}

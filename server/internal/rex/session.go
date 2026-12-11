package rex

import (
	"context"
	"os"
	"time"

	"github.com/google/uuid"

	"github.com/discobox-ai/discobox/server/internal/model"
)

const terminalCreator = "com.superlogical.terminal"

type session struct {
	ID        string `json:"session_id"`
	Label     string `json:"label"`
	sandboxID string
	revision  int64
}

func namedID(kind, id string) string {
	return kind + ":" + uuid.NewSHA1(uuid.NameSpaceURL, []byte("discobox-rex/"+kind+"/"+id)).String()
}

func (s session) blockID() string { return namedID("block", s.sandboxID) }

func (s session) block(hostID string) fields {
	return fields{
		"block_id": s.blockID(), "label": "Primary Terminal", "host_id": hostID,
		"creator_name": terminalCreator, "flavor": terminalCreator + ".shell",
	}
}

func (s session) placedBlock(hostID string) fields {
	block := s.block(hostID)
	block["placement"] = "placed"
	block["window_id"] = namedID("window", s.sandboxID)
	return block
}

func (s session) view(hostID string) fields {
	windowID := namedID("window", s.sandboxID)
	bounds := [4]int{0, 0, 1, 1}
	layer := fields{
		"layer_id": namedID("layer", s.sandboxID), "kind": "tiled", "bounds": bounds,
		"layout": fields{"rect": bounds, "block_id": s.blockID()},
		"blocks": []fields{s.block(hostID)},
	}
	window := fields{
		"window_id": windowID, "label": "Primary Terminal",
		"focused_block_id": s.blockID(), "layers": []fields{layer},
	}
	return fields{
		"session_id": s.ID, "label": s.Label, "revision": s.revision,
		"active_window_id": windowID, "windows": []fields{window},
	}
}

func (c *control) sessions(ctx context.Context) ([]session, error) {
	boxes, err := c.server.sandboxes.ListSandboxes(ctx, c.projectID, "", nil, nil, "")
	if err != nil {
		return nil, err
	}
	sessions := make([]session, 0, len(boxes))
	for _, box := range boxes {
		if box.DesiredState == model.DesiredStateArchived || box.DesiredState == model.DesiredStateDeleted ||
			box.State == model.SandboxStateArchived || box.State == model.SandboxStateDeleted {
			continue
		}
		// Rex uses a monotonically increasing view revision. The sandbox row
		// already changes when its displayed name does.
		revision := max(int64(0), box.UpdatedAt.UnixMilli())
		sessions = append(sessions, session{
			ID: namedID("session", box.ID), Label: box.ListedName(),
			sandboxID: box.ID, revision: revision,
		})
	}
	return sessions, nil
}

func (c *control) hostID() string {
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte("discobox-rex/project/"+c.projectID)).String()
}

func (c *control) sessionView(s session) fields {
	return fields{"session": s, "view": s.view(c.hostID())}
}

func (c *control) status(count int) fields {
	return fields{
		"pid": os.Getpid(), "instance_id": uuid.NewSHA1(uuid.NameSpaceURL, []byte(c.server.instance+"/"+c.projectID)).String(), "host_id": c.hostID(),
		"started_at": c.server.started.Format(time.RFC3339Nano), "exit_empty": false,
		"session_count": count, "api_revision": apiRevision,
		"config":    fields{"generation": 1, "hash": ""},
		"tailscale": fields{"state": "disabled", "allow_tailnet_members": false},
		"pairing":   fields{"state": "off"},
	}
}

func findSession(sessions []session, id string) (session, bool) {
	for _, candidate := range sessions {
		if candidate.ID == id {
			return candidate, true
		}
	}
	return session{}, false
}

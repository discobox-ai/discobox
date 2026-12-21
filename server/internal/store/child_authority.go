package store

import (
	"context"
	"fmt"
	"slices"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// ChildAuthority names one use of a child sandbox by its caller, whose
// authority a committed change can end. Write adds the egress policies a write
// is held to.
type ChildAuthority struct {
	ProjectID string
	CallerID  string
	TargetID  string
	Write     bool
}

// childAuthorityBatch is how many authorities one pair of queries reads. Each
// names at most two sandboxes and fourteen resources, which keeps a query well
// under the 32766 parameters SQLite allows.
const childAuthorityBatch = 500

// ChildAuthorityVersion is ChildAuthorityVersions for one authority.
func (s *Store) ChildAuthorityVersion(ctx context.Context, project, caller, target string, write bool) (string, error) {
	authority := ChildAuthority{ProjectID: project, CallerID: caller, TargetID: target, Write: write}
	versions, err := s.ChildAuthorityVersions(ctx, []ChildAuthority{authority})
	return versions[authority], err
}

// ChildAuthorityVersions reads the committed notifications each authority
// depends on, as a value that differs once any of them has changed. It reads
// the current-read handle, never a potentially lagging read replica. The keys
// follow the live sandboxes.
func (s *Store) ChildAuthorityVersions(ctx context.Context, authorities []ChildAuthority) (map[ChildAuthority]string, error) {
	db, err := s.getCurrentRead(ctx)
	if err != nil {
		return nil, err
	}
	versions := make(map[ChildAuthority]string, len(authorities))
	for batch := range slices.Chunk(authorities, childAuthorityBatch) {
		if err := readChildAuthorityVersions(db, batch, versions); err != nil {
			return nil, err
		}
	}
	return versions, nil
}

func readChildAuthorityVersions(db *gorm.DB, authorities []ChildAuthority, versions map[ChildAuthority]string) error {
	var ids []string
	for _, a := range authorities {
		ids = append(ids, a.CallerID, a.TargetID)
	}
	slices.Sort(ids)
	var rows []model.Sandbox
	if err := db.Select("id", "project_id", "pool_id", "harness_config_id").Where("id IN ?", slices.Compact(ids)).Find(&rows).Error; err != nil {
		return err
	}
	sandboxes := make(map[string]model.Sandbox, len(rows))
	for _, sb := range rows {
		sandboxes[sb.ID] = sb
	}
	keys := make(map[ChildAuthority][]string, len(authorities))
	var all []string
	for _, a := range authorities {
		keys[a] = childAuthorityKeys(a, sandboxes)
		all = append(all, keys[a]...)
	}
	slices.Sort(all)
	var notifications []struct {
		Resource string
		Version  int64
	}
	if err := db.Table("child_authority_versions").Where("resource IN ?", slices.Compact(all)).Find(&notifications).Error; err != nil {
		return err
	}
	current := make(map[string]int64, len(notifications))
	for _, n := range notifications {
		current[n.Resource] = n.Version
	}
	for a, resources := range keys {
		// A resource with no notification yet reads as 0; its first is 1.
		seen := make([]int64, len(resources))
		for i, resource := range resources {
			seen[i] = current[resource]
		}
		versions[a] = fmt.Sprint(resources, seen)
	}
	return nil
}

// childAuthorityKeys is the resources an authority depends on, in order.
func childAuthorityKeys(a ChildAuthority, sandboxes map[string]model.Sandbox) []string {
	keys := []string{"sandboxes/" + a.CallerID, "sandboxes/" + a.TargetID, "projects/" + a.ProjectID}
	for _, id := range []string{a.CallerID, a.TargetID} {
		sb, ok := sandboxes[id]
		if !ok || sb.ProjectID != a.ProjectID {
			continue
		}
		keys = append(keys, "pools/"+sb.PoolID)
		if sb.HarnessConfigID != nil {
			keys = append(keys, "harness_configs/"+*sb.HarnessConfigID)
		}
	}
	if a.Write {
		for _, key := range slices.Clone(keys) {
			keys = append(keys, "egress/"+key)
		}
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

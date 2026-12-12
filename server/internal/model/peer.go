package model

import (
	"time"
)

// Peer is a machine permitted to connect to this server (ADR 0095, enrolled iroh IDs). It is the
// managed half of the two authorization layers, beside the server-wide
// `<data dir>/authorized_ids` file, which is not a database resource and is
// what an operator falls back to when the API is what they are trying to
// reach.
//
// An enrollment is a trust record naming what the peer acts as (ADR
// 26-12-09-609 §1): a user, a project and a role. One with no user is an admin
// of the whole server acting as the default user, which every enrollment made
// before the three fields existed is, and what authorized_ids grants.
type Peer struct {
	// ID is the peer ID (ADR 0097 §1), stored in its compact form, and it is
	// the primary key. There is no generated identifier: the peer ID is
	// already unique and stable, and it is the exact string an operator pasted
	// and would find in authorized_ids. A second name for it would be the only
	// one that is not the address (ADR 0095 §2, enrolled iroh IDs).
	ID string `gorm:"primaryKey;type:text" json:"id" doc:"Peer ID"`

	Name string `gorm:"column:name;not null;type:text;default:''" json:"name,omitempty" doc:"Optional label for the enrollment"`
	// User is the name the peer acts as; peers naming the same user are one
	// principal. Empty acts as the server's default user, and is allowed only
	// for an admin of the whole server.
	User string `gorm:"column:user_name;not null;type:text;default:''" json:"user,omitempty"`
	// ProjectID is the one project the peer acts in; empty is the whole
	// server, allowed only for an admin.
	ProjectID string `gorm:"column:project_id;not null;type:text;default:''" json:"projectId,omitempty"`
	// Role is what the peer may do. The column's default is admin, so every
	// enrollment made before roles existed keeps the access it had (ADR
	// 26-12-09-609 §6).
	Role      PeerRole  `gorm:"column:role;not null;type:text;default:'admin'" json:"role" enum:"viewer,member,admin"`
	CreatedAt time.Time `json:"createdAt" doc:"Creation timestamp" format:"date-time"`
	UpdatedAt time.Time `json:"updatedAt" doc:"Last update timestamp" format:"date-time"`
}

func (Peer) TableName() string { return "peers" }

// PeerRole is what an enrolled peer may do (ADR 26-12-09-609 §3).
type PeerRole string

const (
	// PeerRoleViewer reads its project's boxes.
	PeerRoleViewer PeerRole = "viewer"
	// PeerRoleMember is a viewer that also creates boxes and uses the ones
	// it created.
	PeerRoleMember PeerRole = "member"
	// PeerRoleAdmin holds everything in its project, or the whole server
	// when it names none.
	PeerRoleAdmin PeerRole = "admin"
)

// Valid reports whether r is one of the roles.
func (r PeerRole) Valid() bool {
	switch r {
	case PeerRoleViewer, PeerRoleMember, PeerRoleAdmin:
		return true
	}
	return false
}

// PeerUserIDPrefix starts the user ID a named peer acts as. It is reserved to
// enrollments, so it never equals the default user or another kind of user ID.
const PeerUserIDPrefix = "peer:"

// UserID is the user ID the peer acts as, or empty when it acts as the
// server's default user.
func (p Peer) UserID() string {
	if p.User == "" {
		return ""
	}
	return PeerUserIDPrefix + p.User
}

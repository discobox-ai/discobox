package model

type OIDCIssuer struct {
	ID         string   `gorm:"primaryKey" json:"id"`
	URL        string   `gorm:"column:url;not null;uniqueIndex" json:"url"`
	Audience   string   `gorm:"not null" json:"audience"`
	Algorithms []string `gorm:"serializer:json;not null" json:"algorithms"`
	JWKS       string   `gorm:"column:jwks;not null" json:"jwks,omitempty"`
	Label      string   `json:"label,omitempty"`
	// Kind is who the issuer's tokens are: workloads, held to rules, or
	// people (ADR 26-12-14-049 §1). It is chosen when the issuer is added and
	// never changes. Empty, as a row written by an older server is, is
	// workloads.
	Kind string `gorm:"column:kind;not null;type:text;default:'workload'" json:"kind" enum:"workload,people"`
	// Impaired says why a people issuer is not safe to have now. It is not
	// stored: a listing works it out (ADR 26-12-14-049 §8).
	Impaired string `gorm:"-" json:"impaired,omitempty"`
}

// The kinds of OIDC issuer.
const (
	OIDCIssuerWorkload = "workload"
	OIDCIssuerPeople   = "people"
)

// People reports whether the issuer's tokens are people's.
func (i OIDCIssuer) People() bool { return i.Kind == OIDCIssuerPeople }

type OIDCRule struct {
	ID        string            `gorm:"primaryKey" json:"id"`
	IssuerID  string            `gorm:"not null;index" json:"issuerId"`
	Issuer    *OIDCIssuer       `gorm:"foreignKey:IssuerID;constraint:OnDelete:CASCADE" json:"-"`
	ProjectID string            `gorm:"not null;index" json:"projectId"`
	Project   *Project          `gorm:"foreignKey:ProjectID;constraint:OnDelete:CASCADE" json:"-"`
	Claims    map[string]string `gorm:"serializer:json;not null" json:"claims"`
	Label     string            `json:"label,omitempty"`
}

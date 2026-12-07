package model

type OIDCIssuer struct {
	ID         string   `gorm:"primaryKey" json:"id"`
	URL        string   `gorm:"column:url;not null;uniqueIndex" json:"url"`
	Audience   string   `gorm:"not null" json:"audience"`
	Algorithms []string `gorm:"serializer:json;not null" json:"algorithms"`
	JWKS       string   `gorm:"column:jwks;not null" json:"jwks,omitempty"`
	Label      string   `json:"label,omitempty"`
}

type OIDCRule struct {
	ID        string            `gorm:"primaryKey" json:"id"`
	IssuerID  string            `gorm:"not null;index" json:"issuerId"`
	Issuer    *OIDCIssuer       `gorm:"foreignKey:IssuerID;constraint:OnDelete:CASCADE" json:"-"`
	ProjectID string            `gorm:"not null;index" json:"projectId"`
	Project   *Project          `gorm:"foreignKey:ProjectID;constraint:OnDelete:CASCADE" json:"-"`
	Claims    map[string]string `gorm:"serializer:json;not null" json:"claims"`
	Label     string            `json:"label,omitempty"`
}

package model

import "time"

// DockerHubCredential is the Docker Hub account the catalog sync logs in
// with.
type DockerHubCredential struct {
	// Username is the Docker Hub user name.
	Username string `json:"username" example:"myaccount"`
	// Token is a personal access token of that user. Read-only scope is
	// enough.
	Token string `json:"token" example:"dckr_pat_..."`
}

// CredentialStatus tells whether a credential is registered. It never
// carries the secret part.
type CredentialStatus struct {
	// Registered is false when nothing is stored.
	Registered bool `json:"registered" example:"true"`
	// Username is the user name of the registered account.
	Username string `json:"username,omitempty" example:"myaccount"`
	// UpdatedAt is when the credential was last registered.
	UpdatedAt *time.Time `json:"updatedAt,omitempty" example:"2026-12-28T05:00:00Z"`
}

package identity

import "time"

type UserView struct {
	ID            string `json:"id"`
	Username      string `json:"username"`
	Status        string `json:"status"`
	InstanceAdmin bool   `json:"instanceAdmin"`
	AuthVersion   int64  `json:"authVersion"`
	TOTPEnabled   bool   `json:"totpEnabled"`
}

type TokenView struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Scopes     []string   `json:"scopes"`
	ExpiresAt  time.Time  `json:"expiresAt"`
	CreatedAt  time.Time  `json:"createdAt"`
	RevokedAt  *time.Time `json:"revokedAt,omitempty"`
	LastUsedAt *time.Time `json:"lastUsedAt,omitempty"`
}

type NewToken struct {
	Token     TokenView `json:"token"`
	Plaintext string    `json:"plaintext"`
}

type CreateTokenInput struct {
	Name      string
	Scopes    []string
	ExpiresAt time.Time
}

// CreatedUser is the result of instance-admin user provisioning: the new
// account has no password yet (password_hash IS NULL) and the one-time
// activation token is the only way to set the initial credential.
type CreatedUser struct {
	User            UserView  `json:"user"`
	ActivationToken string    `json:"activationToken"`
	ExpiresAt       time.Time `json:"expiresAt"`
}

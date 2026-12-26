// Package buildsecret 管理应用内的构建密钥；公开接口只返回元数据。
package buildsecret

import "time"

type CreateInput struct{ Name, Purpose, Value string }

// ReplaceInput carries the new plaintext value; the encrypted value is
// replaced in place on the single application_build_secrets row.
type ReplaceInput struct{ Value string }

// View is the public metadata projection. Values are never included.
type View struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Purpose    string    `json:"purpose"`
	Status     string    `json:"status"`
	Configured bool      `json:"configured"`
	CreatedAt  time.Time `json:"createdAt"`
	UpdatedAt  time.Time `json:"updatedAt"`
}
type Page struct {
	Items      []View `json:"items"`
	NextCursor string `json:"nextCursor,omitempty"`
}

// Ref captures the ID and server-resolved name. Dispatch reads the current value.
type Ref struct {
	SecretID string `json:"secretId"`
	Name     string `json:"name"`
}

// Material 仅用于已授权构建的受限worker执行传输，不能序列化到公共API或日志。
type Material struct {
	Name  string `json:"-"`
	Value []byte `json:"-"`
}

func (m *Material) Clear() { clear(m.Value); m.Value = nil }

// secretRecord maps the single application_build_secrets row. encrypted_value
// holds the ENC(v1.…) envelope; encryption/decryption goes through
// SecretBox.EncryptField/DecryptField with an AAD bound to the row identity.
type secretRecord struct {
	ID             string    `gorm:"column:id;primaryKey;autoIncrement"`
	WorkspaceID    string    `gorm:"column:workspace_id"`
	ApplicationID  string    `gorm:"column:application_id"`
	Name           string    `gorm:"column:name"`
	Purpose        string    `gorm:"column:purpose"`
	EncryptedValue string    `gorm:"column:encrypted_value"`
	Status         string    `gorm:"column:status"`
	CreatedAt      time.Time `gorm:"column:created_at"`
	UpdatedAt      time.Time `gorm:"column:updated_at"`
	CreatedBy      string    `gorm:"column:created_by;default:null"`
	UpdatedBy      string    `gorm:"column:updated_by;default:null"`
}

func (secretRecord) TableName() string { return "application_build_secrets" }

// aad binds the encrypted_value ciphertext to the owning workspace,
// application, and secret id so ciphertexts cannot be swapped across rows.
func aad(space, app, id string) string {
	return "workspace/" + space + "/application/" + app + "/build-secret/" + id
}

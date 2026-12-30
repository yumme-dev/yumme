package backup

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// clauseLocking is the row lock shared by every claim-time transition.
var clauseLocking = clause.Locking{Strength: "UPDATE"}

// signTransferToken seals one transfer grant with the instance SecretBox
// (AES-GCM; the identity AAD binds the ciphertext to this purpose) and
// encodes it as a base64url Bearer token. Verification therefore covers
// authenticity, integrity and confidentiality of the embedded coordinates.
func (s *Service) signTransferToken(claims transferClaims) (string, error) {
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("编码传输授权载荷失败: %w", err)
	}
	sealed, err := s.box.Encrypt(payload, transferTokenIdentity)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

// verifyTransferToken decodes and unseals a transfer grant, rejecting
// malformed, foreign-key, tampered or expired tokens with
// authorization.ErrInvalid so callers branch with errors.Is.
func (s *Service) verifyTransferToken(token string) (transferClaims, error) {
	var claims transferClaims
	invalid := func(reason string) (transferClaims, error) {
		return claims, fmt.Errorf("%w: 传输授权无效: %s", authorization.ErrInvalid, reason)
	}
	if token == "" || len(token) > 8192 {
		return invalid("令牌格式不合法")
	}
	sealed, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return invalid("令牌编码不合法")
	}
	payload, err := s.box.Decrypt(sealed, transferTokenIdentity)
	if err != nil {
		return invalid("令牌签名校验失败")
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return invalid("令牌载荷不合法")
	}
	if claims.ExpiresUnix <= 0 || time.Now().UTC().Unix() > claims.ExpiresUnix {
		return invalid("令牌已过期")
	}
	if claims.RecordID == "" || !store.ValidID(claims.RecordID) ||
		claims.WorkspaceID == "" || claims.DeploymentID == "" || claims.ApplicationID == "" {
		return invalid("令牌坐标不完整")
	}
	return claims, nil
}

// boundedReader streams body into the object store while refusing more than
// limit bytes: the over-limit read error surfaces inside Store.Put, so no
// visible object is ever left behind. An upload of exactly limit bytes still
// terminates cleanly.
type boundedReader struct {
	reader io.Reader
	limit  int64
	read   int64
}

func (b *boundedReader) Read(p []byte) (int, error) {
	if b.read == b.limit {
		// Probe one extra byte so exactly-at-limit uploads observe EOF while
		// anything larger fails before the object becomes visible.
		var probe [1]byte
		n, err := io.ReadFull(b.reader, probe[:])
		if n == 1 {
			return 0, errUploadTooLarge
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		return 0, io.EOF
	}
	if int64(len(p)) > b.limit-b.read {
		p = p[:b.limit-b.read]
	}
	n, err := b.reader.Read(p)
	b.read += int64(n)
	return n, err
}

// UploadTransfer streams one backup upload into the object store under a
// valid BACKUP grant: the DB row is verified in a short read transaction, the
// bytes stream to the frozen storage target strictly outside any DB transaction
// (optionally sealed with chunked AES-256-GCM), and a second short transaction
// locks the row to re-verify RUNNING state and pin the authoritative plaintext
// size, SHA-256 and ciphertext size. The pinned facts are the only completion
// authority: worker reports can never replace them.
func (s *Service) UploadTransfer(ctx context.Context, token string, body io.Reader) (UploadResult, error) {
	claims, err := s.verifyTransferToken(token)
	if err != nil {
		return UploadResult{}, err
	}
	if claims.Action != ActionBackup {
		return UploadResult{}, fmt.Errorf("%w: 传输授权不适用于备份上传", authorization.ErrInvalid)
	}
	if s.storageTargets == nil {
		return UploadResult{}, ErrUnavailable
	}
	var objectKey string
	var storageTargetID *string
	var isEncrypted bool
	if err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row backupRecord
		err := tx.First(&row, "id = ?", claims.RecordID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return authorization.ErrNotFound
		}
		if err != nil {
			return err
		}
		if row.WorkspaceID != claims.WorkspaceID || row.DeploymentID != claims.DeploymentID || row.ApplicationID != claims.ApplicationID || row.ObjectKey != claims.ObjectKey {
			return fmt.Errorf("%w: 传输授权与备份记录不匹配", authorization.ErrInvalid)
		}
		if row.State != StateRunning {
			return fmt.Errorf("%w: 备份任务不在执行中", authorization.ErrInvalid)
		}
		objectKey = row.ObjectKey
		storageTargetID = row.StorageTargetID
		isEncrypted = row.IsEncrypted
		return nil
	}); err != nil {
		return UploadResult{}, err
	}
	// Resolve the exact frozen target outside any database transaction so
	// large dumps never pin PostgreSQL connections or row locks.
	target, err := s.storageTargets.ResolveForWrite(ctx, storageTargetID)
	if err != nil {
		return UploadResult{}, err
	}
	defer target.Close()
	// Stream plaintext through the bounded reader (MaxBackupUploadBytes cap),
	// tee'd into the plaintext SHA-256 hasher; the counting reader owns the
	// exact plaintext byte count regardless of the ciphertext size.
	hasher := sha256.New()
	plainCounting := &boundedReader{reader: body, limit: MaxBackupUploadBytes}
	plainSource := io.TeeReader(plainCounting, hasher)
	var plainWritten, ciphertextWritten int64
	if isEncrypted {
		encReader, err := security.NewStreamEncryptReader(s.box, backupStreamAAD(claims.RecordID), plainSource)
		if err != nil {
			return UploadResult{}, err
		}
		ciphertextWritten, err = target.Store.Put(ctx, objectKey, encReader)
		if err != nil {
			return UploadResult{}, uploadPutError(err)
		}
		// Every byte that passed the bound was hashed exactly once: the
		// counter is the authoritative plaintext size of the stored archive.
		plainWritten = plainCounting.read
	} else {
		plainWritten, err = target.Store.Put(ctx, objectKey, plainSource)
		if err != nil {
			return UploadResult{}, uploadPutError(err)
		}
	}
	digest := hex.EncodeToString(hasher.Sum(nil))
	updates := map[string]any{
		"size_bytes": plainWritten,
		"sha256":     digest,
		// The pair CHECK pins ciphertext_size_bytes = 0 on plaintext backups.
		"ciphertext_size_bytes": ciphertextWritten,
	}
	if err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row backupRecord
		err := tx.Clauses(clauseLocking).First(&row, "id = ?", claims.RecordID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return authorization.ErrNotFound
		}
		if err != nil {
			return err
		}
		if row.State != StateRunning || row.ObjectKey != objectKey {
			return fmt.Errorf("%w: 备份任务不在执行中", authorization.ErrInvalid)
		}
		return tx.Model(&backupRecord{}).Where("id = ?", row.ID).Updates(updates).Error
	}); err != nil {
		// Best-effort cleanup of the orphaned upload if the task transitioned
		// out of RUNNING while streaming.
		_ = target.Store.Delete(ctx, objectKey)
		return UploadResult{}, err
	}
	return UploadResult{SizeBytes: plainWritten, SHA256: digest}, nil
}

// uploadPutError maps a failed object-store write: over-limit uploads are a
// caller error, everything else propagates verbatim.
func uploadPutError(err error) error {
	if errors.Is(err, errUploadTooLarge) {
		return fmt.Errorf("%w: %v", authorization.ErrInvalid, err)
	}
	return err
}

// openBackupPayload resolves the frozen storage target of a SUCCEEDED backup
// and opens its verified plaintext stream: raw object bytes, optionally
// decrypted through the chunked AEAD reader bound to the record id, then the
// one-chunk look-ahead reader that enforces the proxy-pinned size and digest
// before the final chunk is ever delivered. Close releases the raw reader and
// the resolved target exactly once.
func (s *Service) openBackupPayload(ctx context.Context, backup backupRecord) (io.ReadCloser, error) {
	if s.storageTargets == nil {
		return nil, ErrUnavailable
	}
	target, err := s.storageTargets.ResolveForRead(ctx, backup.StorageTargetID)
	if err != nil {
		return nil, err
	}
	raw, _, err := target.Store.Open(ctx, backup.ObjectKey)
	if err != nil {
		target.Close()
		return nil, err
	}
	var stream io.Reader = raw
	if backup.IsEncrypted {
		decrypted, err := security.NewStreamDecryptReader(s.box, backupStreamAAD(backup.ID), raw)
		if err != nil {
			_ = raw.Close()
			target.Close()
			return nil, err
		}
		stream = decrypted
	}
	verified := newVerifiedBackupReader(stream, backup.SizeBytes, backup.SHA256)
	return &payloadReader{stream: verified, closeFunc: func() {
		_ = raw.Close()
		target.Close()
	}}, nil
}

// OpenDownloadTransfer opens the backup payload of one RUNNING restore under
// a valid RESTORE grant. The referenced backup must be SUCCEEDED with a
// pinned digest; the caller closes the returned reader.
func (s *Service) OpenDownloadTransfer(ctx context.Context, token string) (io.ReadCloser, BackupView, error) {
	claims, err := s.verifyTransferToken(token)
	if err != nil {
		return nil, BackupView{}, err
	}
	if claims.Action != ActionRestore {
		return nil, BackupView{}, fmt.Errorf("%w: 传输授权不适用于恢复下载", authorization.ErrInvalid)
	}
	var backup backupRecord
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var restore restoreRecord
		err := tx.Clauses(clauseLocking).First(&restore, "id = ?", claims.RecordID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return authorization.ErrNotFound
		}
		if err != nil {
			return err
		}
		if restore.WorkspaceID != claims.WorkspaceID || restore.DeploymentID != claims.DeploymentID || restore.ApplicationID != claims.ApplicationID {
			return fmt.Errorf("%w: 传输授权与恢复任务不匹配", authorization.ErrInvalid)
		}
		if restore.State != StateRunning {
			return fmt.Errorf("%w: 恢复任务不在执行中", authorization.ErrInvalid)
		}
		err = tx.First(&backup, "id = ? AND workspace_id = ? AND application_id = ? AND deployment_id = ?", restore.BackupID, restore.WorkspaceID, restore.ApplicationID, restore.DeploymentID).Error
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("%w: 备份不存在或尚未完成，无法恢复", authorization.ErrInvalid)
			}
			return err
		}
		if backup.State != StateSucceeded || backup.ObjectKey == "" || backup.SHA256 == "" || backup.ObjectKey != claims.ObjectKey {
			return fmt.Errorf("%w: 备份不存在或尚未完成，无法恢复", authorization.ErrInvalid)
		}
		return nil
	})
	if err != nil {
		return nil, BackupView{}, err
	}
	reader, err := s.openBackupPayload(ctx, backup)
	if err != nil {
		return nil, BackupView{}, err
	}
	return reader, backupViewNamed(s.db, backup), nil
}

// OpenUserDownload streams a succeeded backup to an authorized workspace
// member. Requires runtime:read; the caller closes the returned reader.
func (s *Service) OpenUserDownload(ctx context.Context, p authorization.Principal, workspaceID, applicationID, deploymentID, backupID string) (io.ReadCloser, BackupView, error) {
	var backup backupRecord
	err := s.access.Authorize(ctx, p, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.ApplicationWithScope(tx, current, workspaceID, applicationID, authorization.RuntimeRead, authscope.ScopeAppSecret); err != nil {
			return err
		}
		if s.storageTargets == nil {
			return ErrUnavailable
		}
		if !store.ValidID(deploymentID) || !store.ValidID(backupID) {
			return authorization.ErrInvalid
		}
		err := tx.First(&backup, "id = ? AND workspace_id = ? AND application_id = ? AND deployment_id = ?", backupID, workspaceID, applicationID, deploymentID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return authorization.ErrNotFound
		}
		if err != nil {
			return err
		}
		if backup.State != StateSucceeded || backup.ObjectKey == "" {
			return fmt.Errorf("%w: 备份尚未完成，无法下载", authorization.ErrInvalid)
		}
		return audit.RecordWithMetadata(tx, current.UserID, "application.backup.download", "database_backup", backupID, &workspaceID, &applicationID, map[string]any{"deployment_id": deploymentID})
	})
	if err != nil {
		return nil, BackupView{}, err
	}
	reader, err := s.openBackupPayload(ctx, backup)
	if err != nil {
		return nil, BackupView{}, err
	}
	return reader, backupViewNamed(s.db, backup), nil
}

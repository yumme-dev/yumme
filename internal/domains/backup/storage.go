// Storage-target plumbing of the backup domain: the built-in-only fallback
// resolver, target id normalization, authoritative storage_targets row
// validation, display-name projection, the deterministic stream AAD and the
// one-chunk look-ahead verified download reader.
package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"strings"
	"sync"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/storage"
	"github.com/yumme-dev/yumme/internal/infra/objectstore"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
)

// backupStreamAAD binds every encrypted backup stream to its record id, so a
// ciphertext can never be decrypted under a different backup's identity even
// with the right key. The value is deterministic and must never change: it is
// the only place the stream identity is defined.
func backupStreamAAD(recordID string) string {
	return "database_backup:" + recordID
}

// encryptionVersionFor freezes the envelope version matching one
// is_encrypted decision so ck_database_backups_encryption_pair holds from the
// very first INSERT.
func encryptionVersionFor(encrypted bool) string {
	if encrypted {
		return security.StreamAEADVersionV1
	}
	return ""
}

// builtinStorageResolver wraps the legacy single object store into a
// builtin-only StorageResolver. It keeps Config.Store deployments working
// before the storage-target service is wired in (Wave 1C) and rejects every
// non-builtin target so external ids can never silently resolve to the wrong
// store.
type builtinStorageResolver struct {
	store objectstore.Store
}

// resolve normalizes the requested target and refuses everything that is not
// the built-in store.
func (r builtinStorageResolver) resolve(targetID *string) (storage.ResolvedTarget, error) {
	if targetID != nil && normalizeStorageTargetIDValue(*targetID) != "" {
		return storage.ResolvedTarget{}, fmt.Errorf("%w: 当前部署未接入外部存储目标", ErrUnavailable)
	}
	if r.store == nil {
		return storage.ResolvedTarget{}, ErrUnavailable
	}
	return storage.ResolvedTarget{
		ID:        storage.BuiltinTargetID,
		Name:      storage.BuiltinTargetID,
		IsBuiltin: true,
		Store:     r.store,
		Close:     func() {},
	}, nil
}

func (r builtinStorageResolver) ResolveForWrite(ctx context.Context, targetID *string) (storage.ResolvedTarget, error) {
	return r.resolve(targetID)
}

func (r builtinStorageResolver) ResolveForRead(ctx context.Context, targetID *string) (storage.ResolvedTarget, error) {
	return r.resolve(targetID)
}

// normalizeStorageTargetIDValue maps the public target selector onto the
// frozen database value: the built-in aliases ("", "0", "builtin") become the
// empty string (SQL NULL); a non-empty numeric id passes through trimmed.
func normalizeStorageTargetIDValue(targetID string) string {
	id := strings.TrimSpace(targetID)
	if id == "" || id == "0" || id == storage.BuiltinTargetID {
		return ""
	}
	return id
}

// normalizeStorageTargetID is the pointer form used when writing rows.
func normalizeStorageTargetID(targetID string) *string {
	if id := normalizeStorageTargetIDValue(targetID); id != "" {
		return &id
	}
	return nil
}

// storageTargetFacts is the minimal projection of one storage_targets row the
// backup domain may depend on: display name, encryption mode and status.
type storageTargetFacts struct {
	ID             string
	Name           string
	EncryptionMode string
	Status         string
}

// lockActiveStorageTarget validates a numeric target id and locks the
// storage_targets row (FOR UPDATE) while verifying it still exists and is
// ACTIVE, so a concurrently deleted or disabled target cannot strand new
// backups. Callers run this inside their own write transaction.
func lockActiveStorageTarget(tx *gorm.DB, targetID string) (storageTargetFacts, error) {
	if !store.ValidID(targetID) {
		return storageTargetFacts{}, fmt.Errorf("%w: 存储目标 ID 无效", authorization.ErrInvalid)
	}
	var row storageTargetFacts
	err := tx.Table("storage_targets").
		Clauses(clauseLocking).
		Select("id, name, encryption_mode, status").
		Where("id = ?", targetID).
		Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return storageTargetFacts{}, fmt.Errorf("%w: 存储目标不存在", authorization.ErrNotFound)
	}
	if err != nil {
		return storageTargetFacts{}, err
	}
	if row.Status != storage.StatusActive {
		return storageTargetFacts{}, fmt.Errorf("%w: %s", storage.ErrTargetDisabled, row.Name)
	}
	return row, nil
}

// encryptBackupsForTarget applies the encryption mode rule: REQUIRED-mode
// targets force encryption on and ignore an explicit false.
func encryptBackupsForTarget(requested bool, facts *storageTargetFacts) bool {
	if facts != nil && facts.EncryptionMode == storage.EncryptionRequired {
		return true
	}
	return requested
}

// storageTargetName resolves the display name of one frozen target id inside
// the caller's transaction. The builtin placeholder covers both SQL NULL and
// a row that vanished between write and read (display only, never fatal).
func storageTargetName(tx *gorm.DB, targetID *string) string {
	if targetID == nil {
		return storage.BuiltinTargetID
	}
	var row storageTargetFacts
	if err := tx.Table("storage_targets").Select("id, name").Where("id = ?", *targetID).Take(&row).Error; err != nil || strings.TrimSpace(row.Name) == "" {
		return *targetID
	}
	return row.Name
}

// storageTargetNames resolves display names for a batch of rows in one query.
func storageTargetNames(tx *gorm.DB, targetIDs []*string) map[string]string {
	names := map[string]string{storage.BuiltinTargetID: storage.BuiltinTargetID}
	ids := make([]string, 0, len(targetIDs))
	seen := map[string]bool{}
	for _, id := range targetIDs {
		if id == nil || seen[*id] {
			continue
		}
		seen[*id] = true
		ids = append(ids, *id)
	}
	if len(ids) == 0 {
		return names
	}
	var rows []storageTargetFacts
	if err := tx.Table("storage_targets").Select("id, name").Where("id IN ?", ids).Find(&rows).Error; err != nil {
		return names
	}
	for _, row := range rows {
		names[row.ID] = row.Name
	}
	return names
}

// verifiedBackupReader is the one-chunk (64 KiB) look-ahead verifying reader
// every backup download is wrapped in. It buffers the next plaintext chunk
// before emitting the previous one, so the final chunk of a stream is only
// handed to the caller after the source cleanly returned io.EOF — which for
// encrypted streams also means the AEAD final chunk authenticated and the
// trailing-bytes probe passed. At clean EOF the full plaintext must match the
// proxy-pinned size and SHA-256; any mismatch, truncation, trailing bytes,
// underlying read error or AEAD failure fails with security.ErrStreamCorrupt
// (wrapping the cause when it is not one already) before the last bytes leave
// the reader. A 0-byte archive still verifies the authenticated empty final
// chunk plus the digest on the first Read.
type verifiedBackupReader struct {
	src     io.Reader
	size    int64
	wantHex string
	hasher  hash.Hash

	buffer []byte
	ready  []byte // confirmed chunk awaiting delivery (bytes already hashed)
	staged []byte // chunk pulled from src, confirmed only by the next pull
	pulled int64  // total plaintext bytes pulled from src
	srcEOF bool   // clean EOF observed: staged (if any) is final and digest verified
	err    error
}

func newVerifiedBackupReader(src io.Reader, size int64, sha256Hex string) *verifiedBackupReader {
	return &verifiedBackupReader{src: src, size: size, wantHex: sha256Hex, hasher: sha256.New()}
}

// pull reads the next plaintext chunk, promoting the previously staged chunk
// to ready. A short read below one chunk proves the source ended: the digest
// and size of everything pulled must then match the pinned facts before the
// staged chunk may ever be delivered.
func (r *verifiedBackupReader) pull() {
	if r.err != nil || r.srcEOF {
		return
	}
	if r.buffer == nil {
		r.buffer = make([]byte, security.StreamChunkSize)
	}
	n, readErr := readPlainChunk(r.src, r.buffer)
	if readErr != nil {
		if errors.Is(readErr, security.ErrStreamCorrupt) {
			r.err = readErr
		} else {
			r.err = fmt.Errorf("%w: 读取备份流失败: %v", security.ErrStreamCorrupt, readErr)
		}
		return
	}
	if n > 0 {
		chunk := make([]byte, n)
		copy(chunk, r.buffer[:n])
		r.hasher.Write(chunk)
		r.pulled += int64(n)
		if r.staged != nil {
			r.ready = r.staged
		}
		r.staged = chunk
	}
	if n < len(r.buffer) {
		// Clean EOF observed; for encrypted streams the source returning EOF
		// also proves the AEAD final chunk authenticated and the trailing
		// probe passed.
		digest := hex.EncodeToString(r.hasher.Sum(nil))
		if r.pulled != r.size || digest != r.wantHex {
			r.err = fmt.Errorf("%w: 备份完整性校验失败（已读 %d 字节，期望 %d）", security.ErrStreamCorrupt, r.pulled, r.size)
			return
		}
		r.srcEOF = true
	}
}

func (r *verifiedBackupReader) Read(p []byte) (int, error) {
	for {
		if r.err != nil {
			return 0, r.err
		}
		if len(r.ready) == 0 {
			switch {
			case r.staged != nil:
				if r.srcEOF {
					// The staged chunk is the authenticated final chunk and
					// the whole stream verified; it may now be delivered.
					r.ready, r.staged = r.staged, nil
					continue
				}
				r.pull() // confirm the staged chunk before delivering it
			case r.srcEOF:
				return 0, io.EOF
			default:
				r.pull()
			}
			continue
		}
		if len(p) == 0 {
			return 0, nil
		}
		n := copy(p, r.ready)
		r.ready = r.ready[n:]
		return n, nil
	}
}

// readPlainChunk fills buffer completely or until a clean EOF, mirroring the
// chunk framing of the stream AEAD package: io.ErrUnexpectedEOF and other
// read errors surface as failures, and a source spinning on (0, nil) is cut
// off instead of looping forever.
func readPlainChunk(src io.Reader, buffer []byte) (int, error) {
	total := 0
	emptyReads := 0
	for total < len(buffer) {
		n, err := src.Read(buffer[total:])
		total += n
		if err != nil {
			if errors.Is(err, io.EOF) {
				return total, nil
			}
			return total, err
		}
		if n == 0 {
			if emptyReads++; emptyReads >= 100 {
				return total, io.ErrNoProgress
			}
			continue
		}
		emptyReads = 0
	}
	return total, nil
}

// payloadReader couples the verified stream with the lifecycle of its
// underlying object reader and resolved store: Close runs exactly once and
// releases both, whether the caller aborts mid-stream or reads to the end.
type payloadReader struct {
	stream    io.Reader
	closeFunc func()
	once      sync.Once
}

func (r *payloadReader) Read(p []byte) (int, error) { return r.stream.Read(p) }

// Close closes the raw object reader and the resolved target exactly once.
func (r *payloadReader) Close() error {
	r.once.Do(r.closeFunc)
	return nil
}

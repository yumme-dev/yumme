package storage

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/objectstore"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"gorm.io/gorm"
)

// builtinResolved builds the resolved view of the built-in store. Close is a
// no-op: the builtin store is shared process-wide infrastructure and is never
// closed by per-backup callers.
func (s *Service) builtinResolved() (ResolvedTarget, error) {
	if s.builtinStore == nil {
		return ResolvedTarget{}, fmt.Errorf("%w: 当前部署没有配置内置存储", objectstore.ErrUnavailable)
	}
	name := s.builtinInfo.Name
	if name == "" {
		name = BuiltinTargetID
	}
	return ResolvedTarget{ID: BuiltinTargetID, Name: name, IsBuiltin: true, EncryptionRequired: false, Store: s.builtinStore, Close: func() {}}, nil
}

// resolveExternal loads one external target and builds its live store. For
// write, DISABLED targets are refused; for read, both ACTIVE and DISABLED
// stay usable so historical backups remain restorable and deletable.
func (s *Service) resolveExternal(ctx context.Context, id string, forWrite bool) (ResolvedTarget, error) {
	if !store.ValidID(id) {
		return ResolvedTarget{}, invalid("存储目标 ID 无效")
	}
	var row targetRecord
	if err := store.WithFieldEncryption(s.db.WithContext(ctx), s.box).Take(&row, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ResolvedTarget{}, authorization.ErrNotFound
		}
		return ResolvedTarget{}, err
	}
	if forWrite && row.Status != StatusActive {
		return ResolvedTarget{}, fmt.Errorf("%w: %s", ErrTargetDisabled, row.Name)
	}
	credentials, err := s.parseCredentials(row)
	if err != nil {
		return ResolvedTarget{}, err
	}
	built, closeStore, err := s.buildTargetStore(ctx, row.Endpoint, row.Region, row.Bucket, row.Prefix, credentials.AccessKey, credentials.SecretKey, row.PathStyle)
	if err != nil {
		return ResolvedTarget{}, err
	}
	return ResolvedTarget{
		ID:                 row.ID,
		Name:               row.Name,
		IsBuiltin:          false,
		EncryptionRequired: row.EncryptionMode == EncryptionRequired,
		Store:              built,
		Close:              closeStore,
	}, nil
}

// normalizeTargetID maps nil/blank to the builtin id so policy rows with a
// NULL storage_target_id and callers without a preference both resolve to the
// built-in store.
func normalizeTargetID(targetID *string) string {
	if targetID == nil {
		return BuiltinTargetID
	}
	trimmed := strings.TrimSpace(*targetID)
	if trimmed == "" {
		return BuiltinTargetID
	}
	return trimmed
}

// ResolveForWrite returns a live store for writing a new backup. Builtin is
// always writable; external targets must be ACTIVE.
func (s *Service) ResolveForWrite(ctx context.Context, targetID *string) (ResolvedTarget, error) {
	id := normalizeTargetID(targetID)
	if id == BuiltinTargetID {
		return s.builtinResolved()
	}
	return s.resolveExternal(ctx, id, true)
}

// ResolveForRead returns a live store for reading/restoring/deleting an
// existing backup. DISABLED external targets stay readable by design.
func (s *Service) ResolveForRead(ctx context.Context, targetID *string) (ResolvedTarget, error) {
	id := normalizeTargetID(targetID)
	if id == BuiltinTargetID {
		return s.builtinResolved()
	}
	return s.resolveExternal(ctx, id, false)
}

package inventory

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/registryclient"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type RegistryProbeView struct {
	RegistryID string    `json:"registryId"`
	Revision   int64     `json:"revision"`
	CheckedAt  time.Time `json:"checkedAt"`
	registryclient.ProbeResult
}

// ProbeRegistry only checks control-plane HTTPS/auth and optional digest
// reads; it never writes verified_at. The worker-side real push and pull of
// the same probe artifact remains a necessary build-readiness condition.
func (s *Service) ProbeRegistry(ctx context.Context, p authorization.Principal, id string, expectedRevision int64, readReference string) (RegistryProbeView, error) {
	return s.probeRegistry(ctx, p, id, expectedRevision, readReference, registryclient.Config{AllowPrivate: true})
}
func (s *Service) probeRegistry(ctx context.Context, p authorization.Principal, id string, expectedRevision int64, readReference string, config registryclient.Config) (RegistryProbeView, error) {
	var snapshot registryRecord
	if expectedRevision < 1 {
		return RegistryProbeView{}, authorization.ErrInvalid
	}
	if err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		if err := tx.First(&snapshot, "id = ?", id).Error; err != nil {
			return missing(err)
		}
		if snapshot.Revision != expectedRevision {
			return authorization.ErrConflict
		}
		return nil
	}); err != nil {
		return RegistryProbeView{}, err
	}
	var password []byte
	if snapshot.EncryptedPassword != "" {
		plaintext, err := s.box.DecryptField(snapshot.EncryptedPassword, registryCredentialIdentity(id))
		if err != nil {
			return RegistryProbeView{}, fmt.Errorf("仓库凭据解密失败")
		}
		password = plaintext
	}
	defer clear(password)
	if readReference != "" {
		prefix := strings.TrimPrefix(snapshot.URL, "https://") + "/"
		if snapshot.RepositoryPrefix != "" {
			prefix += snapshot.RepositoryPrefix + "/"
		}
		if !strings.HasPrefix(readReference, prefix) {
			return RegistryProbeView{}, authorization.ErrInvalid
		}
	}
	config.URL = snapshot.URL
	config.Username = snapshot.Username
	config.Password = string(password)
	// The assembly-wired outbound policy applies unless the caller (tests)
	// supplied an explicit one; registryclient enforces Netguard strictly on
	// cross-host blob redirects regardless of AllowPrivate.
	if config.Netguard == nil {
		config.Netguard = s.netPolicy
	}
	client, err := registryclient.New(config)
	if err != nil {
		return RegistryProbeView{}, err
	}
	defer client.Close()
	// Network and TLS run outside the transaction; permissions and the config
	// revision are re-verified before the result commits.
	probe, probeErr := client.Probe(ctx, readReference)
	result := RegistryProbeView{RegistryID: id, Revision: snapshot.Revision, CheckedAt: time.Now().UTC(), ProbeResult: probe}
	err = s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		var latest registryRecord
		if err := tx.First(&latest, "id = ?", id).Error; err != nil {
			return missing(err)
		}
		if latest.Revision != snapshot.Revision {
			return authorization.ErrConflict
		}
		action := "instance.registry.probe"
		if probeErr != nil {
			action = "instance.registry.probe.failed"
		}
		return audit.Record(tx, current.UserID, action, "registry", id, nil, nil)
	})
	if err != nil {
		return RegistryProbeView{}, err
	}
	return result, probeErr
}

// MaterializeRegistryCredential reads the registry's current username and
// decrypts its password inside the caller's transaction. The caller must have
// completed its own system-task ownership checks first; there is no
// credential versioning anymore, the live registries row is authoritative.
func (s *Service) MaterializeRegistryCredential(tx *gorm.DB, registryID string) (RegistryCredential, error) {
	var registry registryRecord
	if err := tx.First(&registry, "id = ?", registryID).Error; err != nil {
		return RegistryCredential{}, missing(err)
	}
	var password []byte
	if registry.EncryptedPassword != "" {
		plaintext, err := s.box.DecryptField(registry.EncryptedPassword, registryCredentialIdentity(registry.ID))
		if err != nil {
			return RegistryCredential{}, fmt.Errorf("仓库凭据解密失败")
		}
		password = plaintext
	}
	return RegistryCredential{URL: registry.URL, Username: registry.Username, Password: password}, nil
}

// VerifyRegistry verifies the registry's live credentials and marks verified:
// the real network/auth probe (with the optional reference read) must pass
// entirely before verified_at/verified_revision are written in-transaction;
// any failure closes off without marking. Build and deployment gate on that
// mark. Updating credentials resets the mark and requires re-verification.
func (s *Service) VerifyRegistry(ctx context.Context, p authorization.Principal, id string, expectedRevision int64, readReference string) (RegistryView, RegistryProbeView, bool, error) {
	return s.verifyRegistry(ctx, p, id, expectedRevision, readReference, registryclient.Config{AllowPrivate: true})
}

func (s *Service) verifyRegistry(ctx context.Context, p authorization.Principal, id string, expectedRevision int64, readReference string, config registryclient.Config) (RegistryView, RegistryProbeView, bool, error) {
	view, probeErr := s.probeRegistry(ctx, p, id, expectedRevision, readReference, config)
	if probeErr != nil {
		// Request-level errors (conflict/invalid/not-found/denied) return as
		// transport errors; probe failures (network/auth/read) are the
		// verification result itself: fail closed with ok=false.
		if errors.Is(probeErr, authorization.ErrConflict) || errors.Is(probeErr, authorization.ErrInvalid) ||
			errors.Is(probeErr, authorization.ErrNotFound) || errors.Is(probeErr, authorization.ErrDenied) {
			return RegistryView{}, view, false, probeErr
		}
		return RegistryView{}, view, false, nil
	}
	// Fail closed: network/auth must pass; a given read reference must really
	// be read.
	ok := view.NetworkReachable && view.AuthenticationAccepted && (readReference == "" || view.ReadVerified)
	if !ok {
		return RegistryView{}, view, false, nil
	}
	err := s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		var latest registryRecord
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&latest, "id = ?", id).Error; err != nil {
			return missing(err)
		}
		if latest.Revision != view.Revision {
			return authorization.ErrConflict
		}
		now := time.Now().UTC()
		if err := tx.Model(&latest).Updates(map[string]any{"verified_at": now, "verified_revision": latest.Revision}).Error; err != nil {
			return err
		}
		return audit.Record(tx, current.UserID, "instance.registry.verify", "registry", id, nil, nil)
	})
	if err != nil {
		return RegistryView{}, view, false, err
	}
	registry, err := s.GetRegistry(ctx, p, id)
	if err != nil {
		return RegistryView{}, view, true, err
	}
	return registry, view, true, nil
}

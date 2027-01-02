package enrollment

import (
	"context"
	"crypto/x509"
	"errors"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"gorm.io/gorm"
)

// Rotate's current certificate must come from the same verified mTLS
// connection; certificates self-reported in the request body are rejected.
// The old certificate is revoked in the same transaction so replaying it
// cannot rotate again; the new certificate only inherits the database worker
// identity.
func (s *Service) Rotate(ctx context.Context, current *x509.Certificate, csrPEM []byte) (result IssuedCertificate, err error) {
	request, err := parseCSR(csrPEM)
	if err != nil {
		return result, err
	}
	var revoked Identity
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if current == nil || current.SerialNumber == nil {
			return ErrPeer
		}
		var lookup certificateRecord
		if err := tx.First(&lookup, "serial = ?", current.SerialNumber.Text(16)).Error; err != nil {
			return peerError(err)
		}
		cluster, err := lockedCluster(tx, lookup.ClusterID)
		if err != nil {
			return err
		}
		old, err := s.verify(tx, current)
		if err != nil {
			return err
		}
		now := s.now()
		if old.NotAfter.Sub(now) > RotationWindow {
			return ErrRotationEarly
		}
		serial := old.Serial
		value, issued, err := s.issue(cluster, request, now, &serial)
		if err != nil {
			return err
		}
		if err := tx.Model(&certificateRecord{}).Where("serial = ? AND revoked_at IS NULL", old.Serial).Update("revoked_at", now).Error; err != nil {
			return err
		}
		if err := tx.Create(&value).Error; err != nil {
			return err
		}
		if err := s.recordCertificateAudit(tx, value, "worker.certificate.rotate"); err != nil {
			return err
		}
		revoked, result = identity(old), issued
		return nil
	})
	if err == nil && s.onRevoke != nil {
		s.onRevoke(revoked)
	}
	return result, err
}

func (s *Service) RevokeCertificate(ctx context.Context, principal authorization.Principal, serial string) error {
	var revoked Identity
	err := s.access.Do(ctx, principal, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		var value certificateRecord
		if err := tx.First(&value, "serial = ?", serial).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrNotFound
			}
			return err
		}
		if _, err := lockedCluster(tx, value.ClusterID); err != nil {
			return err
		}
		if err := tx.First(&value, "serial = ?", serial).Error; err != nil {
			return err
		}
		revoked = identity(value)
		if value.RevokedAt != nil {
			return nil
		}
		if err := tx.Model(&value).Update("revoked_at", s.now()).Error; err != nil {
			return err
		}
		return audit.Record(tx, current.UserID, "instance.cluster.certificate.revoke", "cluster", value.ClusterID, nil, nil)
	})
	if err == nil && s.onRevoke != nil {
		s.onRevoke(revoked)
	}
	return err
}

// EnableCluster never revives old credentials and never resets cluster_uid;
// moving to a different host requires a brand new cluster identity. After the
// status is restored a fresh registration token and a real readiness report
// are still required.
func (s *Service) EnableCluster(ctx context.Context, principal authorization.Principal, clusterID string) error {
	if !store.ValidID(clusterID) {
		return authorization.ErrInvalid
	}
	return s.access.Do(ctx, principal, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		cluster, err := lockedCluster(tx, clusterID)
		if err != nil {
			return err
		}
		if cluster.Status != "DISABLED" {
			return authorization.ErrConflict
		}
		canonicalID := cluster.ID
		now := s.now()
		// Fail closed for any prior state: a historically unhooks-disabled
		// path must not let enabling revive old certificates.
		if err := tx.Model(&certificateRecord{}).Where("cluster_id = ? AND revoked_at IS NULL", canonicalID).Update("revoked_at", now).Error; err != nil {
			return err
		}
		if err := tx.Model(&model.OneTimeToken{}).Where("purpose = ? AND target_id = ? AND consumed_at IS NULL AND revoked_at IS NULL", model.TokenPurposeWorkerRegister, canonicalID).Update("revoked_at", now).Error; err != nil {
			return err
		}
		if err := tx.Model(&clusterRecord{}).Where("id = ?", canonicalID).Updates(map[string]any{"status": "ACTIVE", "revision": gorm.Expr("revision + 1"), "updated_at": now, "connected_at": nil, "build_ready": false, "runtime_ready": false, "ingress_ready": false, "metrics_ready": false, "readiness_reason": "集群已启用，需要重新登记并验证原集群身份"}).Error; err != nil {
			return err
		}
		return audit.Record(tx, current.UserID, "instance.cluster.enable", "cluster", canonicalID, nil, nil)
	})
}

// DisableCluster revokes every credential and outstanding registration token in
// the database first, then notifies the connection layer to close streams
// after the commit. Flipping the cluster back to ACTIVE never restores revoked
// certificates; a new registration token must be generated.
func (s *Service) DisableCluster(ctx context.Context, principal authorization.Principal, clusterID string) error {
	if !store.ValidID(clusterID) {
		return authorization.ErrInvalid
	}
	var revoked []Identity
	err := s.access.Do(ctx, principal, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		cluster, err := lockedCluster(tx, clusterID)
		if err != nil {
			return err
		}
		canonicalID := cluster.ID
		now := s.now()
		var certificates []certificateRecord
		if err := tx.Where("cluster_id = ? AND revoked_at IS NULL", canonicalID).Find(&certificates).Error; err != nil {
			return err
		}
		for _, value := range certificates {
			revoked = append(revoked, identity(value))
		}
		if err := tx.Model(&certificateRecord{}).Where("cluster_id = ? AND revoked_at IS NULL", canonicalID).Update("revoked_at", now).Error; err != nil {
			return err
		}
		if err := tx.Model(&model.OneTimeToken{}).Where("purpose = ? AND target_id = ? AND consumed_at IS NULL AND revoked_at IS NULL", model.TokenPurposeWorkerRegister, canonicalID).Update("revoked_at", now).Error; err != nil {
			return err
		}
		if err := tx.Model(&clusterRecord{}).Where("id = ?", canonicalID).Updates(map[string]any{"status": "DISABLED", "revision": gorm.Expr("revision + 1"), "updated_at": now, "connected_at": nil, "build_ready": false, "runtime_ready": false, "ingress_ready": false, "metrics_ready": false, "readiness_reason": "集群已停用，登记证书已撤销"}).Error; err != nil {
			return err
		}
		return audit.Record(tx, current.UserID, "instance.cluster.disable", "cluster", canonicalID, nil, nil)
	})
	if err == nil && s.onRevoke != nil {
		for _, value := range revoked {
			s.onRevoke(value)
		}
	}
	return err
}

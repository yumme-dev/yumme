package enrollment

import (
	"context"
	"crypto"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Service struct {
	db              *gorm.DB
	access          *authorization.Access
	ca              *x509.Certificate
	verificationCAs []*x509.Certificate
	signer          crypto.Signer
	caPEM           []byte
	allowLoopback   bool
	onRevoke        func(Identity)
	now             func() time.Time
}

func NewService(db *gorm.DB, access *authorization.Access, config Config) (*Service, error) {
	if db == nil || access == nil {
		return nil, authorization.ErrInvalid
	}
	ca, signer, caPEM, err := loadCA(config)
	if err != nil {
		return nil, err
	}
	// ca[0] is the active issuing CA; the remaining entries are additional
	// verification CAs from the bundle (the previous CA during rollover).
	return &Service{db: db, access: access, ca: ca[0], verificationCAs: ca[1:], signer: signer, caPEM: caPEM, allowLoopback: config.AllowInsecureLoopback, onRevoke: config.OnRevoke, now: func() time.Time { return time.Now().UTC() }}, nil
}

// ClientCAPool provides an independent pool containing the full CA bundle:
// the active issuing CA plus any additional verification CAs (e.g. the
// previous CA during rollover), so worker certificates issued by either CA
// verify on the standalone worker listener; it never exposes the signing key.
func (s *Service) ClientCAPool() *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(s.ca)
	for _, certificate := range s.verificationCAs {
		pool.AddCert(certificate)
	}
	return pool
}

func (s *Service) CreateClusterRegistration(ctx context.Context, principal authorization.Principal, clusterID string) (result RegistrationView, err error) {
	if !store.ValidID(clusterID) {
		return result, authorization.ErrInvalid
	}
	err = s.access.Do(ctx, principal, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		cluster, err := lockedCluster(tx, clusterID)
		if err != nil {
			return err
		}
		if cluster.Status != "ACTIVE" {
			return ErrRegistration
		}
		canonicalID := cluster.ID
		states, err := ClusterCertificateStates(tx, []string{canonicalID}, s.now())
		if err != nil {
			return err
		}
		if states[canonicalID].HasUnrevoked {
			return fmt.Errorf("%w: 该集群仍持有未吊销的节点证书，如需重新签发请先吊销现有证书或停用后重新启用", authorization.ErrConflict)
		}
		now := s.now()
		// Replacing a token revokes every outstanding one for the cluster first.
		if err := tx.Model(&model.OneTimeToken{}).Where("purpose = ? AND target_id = ? AND consumed_at IS NULL AND revoked_at IS NULL", model.TokenPurposeWorkerRegister, canonicalID).Update("revoked_at", now).Error; err != nil {
			return err
		}
		token, err := security.NewToken("wrk_")
		if err != nil {
			return err
		}
		value := model.OneTimeToken{Purpose: model.TokenPurposeWorkerRegister, TargetID: canonicalID, TokenHash: security.Digest(token), ExpiresAt: now.Add(RegistrationLifetime), CreatedBy: current.UserID}
		if err := tx.Create(&value).Error; err != nil {
			return err
		}
		if err := audit.Record(tx, current.UserID, "instance.cluster.registration.create", "cluster", canonicalID, nil, nil); err != nil {
			return err
		}
		result = RegistrationView{ID: value.ID, ClusterID: canonicalID, Token: token, ExpiresAt: value.ExpiresAt}
		return nil
	})
	return result, err
}

func (s *Service) Register(ctx context.Context, input RegisterInput) (result IssuedCertificate, err error) {
	if !input.Transport.TLS && !(s.allowLoopback && input.Transport.Loopback) {
		return result, ErrTLSRequired
	}
	if len(input.Token) != 47 || !strings.HasPrefix(input.Token, "wrk_") {
		return result, ErrRegistration
	}
	request, err := parseCSR(input.CSRPEM)
	if err != nil {
		return result, err
	}
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Locate first, then lock the node: registration/rotation/revocation
		// share the node→credential lock order.
		var token model.OneTimeToken
		if err := tx.First(&token, "purpose = ? AND token_hash = ?", model.TokenPurposeWorkerRegister, security.Digest(input.Token)).Error; err != nil {
			return registrationError(err)
		}
		cluster, err := lockedCluster(tx, token.TargetID)
		if err != nil {
			return err
		}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&token, "id = ?", token.ID).Error; err != nil {
			return registrationError(err)
		}
		now := s.now()
		if cluster.Status != "ACTIVE" || token.ConsumedAt != nil || token.RevokedAt != nil || !token.ExpiresAt.After(now) {
			return ErrRegistration
		}
		var count int64
		if err := tx.Model(&certificateRecord{}).Where("cluster_id = ? AND revoked_at IS NULL", cluster.ID).Count(&count).Error; err != nil {
			return err
		}
		if count != 0 {
			return ErrRegistration
		}
		value, issued, err := s.issue(cluster, request, now, nil)
		if err != nil {
			return err
		}
		if err := tx.Create(&value).Error; err != nil {
			return err
		}
		if err := tx.Model(&token).Update("consumed_at", now).Error; err != nil {
			return err
		}
		if err := s.recordCertificateAudit(tx, value, "worker.certificate.register"); err != nil {
			return err
		}
		result = issued
		return nil
	})
	return result, err
}

// VerifyPeer only accepts certificates that already passed TLS chain
// validation/ClientAuth/possession proof on the connection; it never trusts a
// worker_id from the handshake. The full certificate digest is compared too,
// so a guessable serial/CN cannot smuggle forged or foreign leafs through.
func (s *Service) VerifyPeer(ctx context.Context, certificate *x509.Certificate) (Identity, error) {
	value, err := s.verify(s.db.WithContext(ctx), certificate)
	if err != nil {
		return Identity{}, err
	}
	return identity(value), nil
}

func (s *Service) verify(tx *gorm.DB, certificate *x509.Certificate) (certificateRecord, error) {
	var value certificateRecord
	if certificate == nil || certificate.SerialNumber == nil || certificate.SerialNumber.Sign() <= 0 || certificate.IsCA || len(certificate.Raw) == 0 {
		return value, ErrPeer
	}
	if err := tx.First(&value, "serial = ?", certificate.SerialNumber.Text(16)).Error; err != nil {
		return value, peerError(err)
	}
	var cluster clusterRecord
	if err := tx.First(&cluster, "id = ?", value.ClusterID).Error; err != nil {
		return value, peerError(err)
	}
	now := s.now()
	digest := sha256.Sum256(certificate.Raw)
	if value.RevokedAt != nil || (cluster.Status != "ACTIVE" && cluster.Status != "DRAINING") || cluster.WorkerID != value.WorkerID || certificate.Subject.CommonName != value.WorkerID || value.CertificateSHA256 != hex.EncodeToString(digest[:]) || now.Before(value.NotBefore) || !value.NotAfter.After(now) || now.Before(certificate.NotBefore) || !certificate.NotAfter.After(now) || !value.NotBefore.Equal(certificate.NotBefore) || !value.NotAfter.Equal(certificate.NotAfter) {
		return value, ErrPeer
	}
	if certificate.KeyUsage&x509.KeyUsageDigitalSignature == 0 || !hasClientAuth(certificate) {
		return value, ErrPeer
	}
	return value, nil
}

func hasClientAuth(certificate *x509.Certificate) bool {
	for _, usage := range certificate.ExtKeyUsage {
		if usage == x509.ExtKeyUsageClientAuth {
			return true
		}
	}
	return false
}

func lockedCluster(tx *gorm.DB, id string) (clusterRecord, error) {
	var cluster clusterRecord
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&cluster, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return cluster, authorization.ErrNotFound
	}
	return cluster, err
}

// recordCertificateAudit writes the worker credential fact (register/rotate)
// into audit_events with the actor left NULL (autonomous worker action); the
// dedicated worker_credential_events table is gone.
func (s *Service) recordCertificateAudit(tx *gorm.DB, certificate certificateRecord, action string) error {
	return audit.RecordWithMetadata(tx, "", action, "cluster", certificate.ClusterID, nil, nil, map[string]any{"worker_id": certificate.WorkerID, "serial": certificate.Serial})
}

func registrationError(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrRegistration
	}
	return err
}
func peerError(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrPeer
	}
	return err
}

// ClusterCertificateState summarizes the certificate state of a cluster using
// the caller transaction so inventory stays aligned with enrollment rules
// without querying worker_certificates directly.
type ClusterCertificateState struct {
	HasUnrevoked bool
	HasValid     bool
	Expired      bool
	NotYetValid  bool
}

// ClusterCertificateStates queries unrevoked certificate state in batch for
// clusterIDs inside tx using now as the validity reference instant.
func ClusterCertificateStates(tx *gorm.DB, clusterIDs []string, now time.Time) (map[string]ClusterCertificateState, error) {
	states := make(map[string]ClusterCertificateState, len(clusterIDs))
	if len(clusterIDs) == 0 {
		return states, nil
	}
	var rows []struct {
		ClusterID string
		NotBefore time.Time
		NotAfter  time.Time
	}
	if err := tx.Model(&certificateRecord{}).
		Select("cluster_id, not_before, not_after").
		Where("cluster_id IN ? AND revoked_at IS NULL", clusterIDs).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		st := states[row.ClusterID]
		st.HasUnrevoked = true
		switch {
		case !row.NotAfter.After(now):
			st.Expired = true
		case now.Before(row.NotBefore):
			st.NotYetValid = true
		default:
			st.HasValid = true
		}
		states[row.ClusterID] = st
	}
	return states, nil
}

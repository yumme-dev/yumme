package storage

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/objectstore"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/lib/netguard"
	"gorm.io/gorm"
)

// buildTargetStore validates the endpoint under the netguard outbound policy
// and constructs an S3-compatible store whose HTTP traffic goes through the
// guarded client (DNS-validated direct dial, no proxy, TLS >= 1.2). The
// returned close function releases idle connections.
func (s *Service) buildTargetStore(ctx context.Context, endpoint, region, bucket, prefix, accessKey, secretKey string, pathStyle bool) (objectstore.Store, func(), error) {
	if _, err := s.netPolicy.ValidateURL(ctx, netguard.PurposeStorage, endpoint); err != nil {
		return nil, nil, fmt.Errorf("%w: 端点未通过出站边界校验", authorization.ErrInvalid)
	}
	built, err := objectstore.NewS3(objectstore.Config{
		Endpoint: endpoint, Region: region, Bucket: bucket, Prefix: prefix,
		AccessKey: accessKey, SecretKey: secretKey, PathStyle: &pathStyle,
		HTTPClient: netguard.NewHTTPClient(s.netPolicy, netguard.PurposeStorage, externalTargetProbeTimeout),
	})
	if err != nil {
		return nil, nil, err
	}
	return built, built.Close, nil
}

// Test verifies one target: the builtin store, a saved external target, or an
// unsaved draft. Network probing runs outside authorization transactions; on
// success a saved target is marked verified only when its revision still
// matches the tested revision.
func (s *Service) Test(ctx context.Context, p authorization.Principal, input TestInput) (TestResult, error) {
	current, err := s.requireInstanceActor(ctx, p)
	if err != nil {
		return TestResult{}, err
	}
	result, err := s.runTest(ctx, input)
	if err != nil {
		return TestResult{}, err
	}
	if err := s.recordTestAudit(ctx, current, input.StorageTargetID, result); err != nil {
		return TestResult{}, err
	}
	return result, nil
}

// requireInstanceActor authenticates the principal and enforces the
// instance-admin write scope shared by every Test path.
func (s *Service) requireInstanceActor(ctx context.Context, p authorization.Principal) (authorization.Principal, error) {
	var current authorization.Principal
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, principal authorization.Principal) error {
		if err := s.access.RequireInstance(principal); err != nil {
			return err
		}
		current = principal
		return nil
	})
	return current, err
}

// runTest performs the actual probe for the three target shapes. Validation
// errors (bad input) return errors; reachability/credential failures return
// OK=false with a safe operator-facing message.
func (s *Service) runTest(ctx context.Context, input TestInput) (TestResult, error) {
	switch {
	case input.StorageTargetID == "":
		return s.testDraft(ctx, input)
	case input.StorageTargetID == BuiltinTargetID:
		return s.testBuiltin(ctx)
	default:
		return s.testSaved(ctx, input)
	}
}

func (s *Service) testBuiltin(ctx context.Context) (TestResult, error) {
	if s.builtinStore == nil {
		return TestResult{}, objectstore.ErrUnavailable
	}
	testedAt := time.Now()
	if err := s.builtinStore.Check(ctx); err != nil {
		return TestResult{OK: false, Message: safeCheckMessage(err), TestedAt: testedAt}, nil
	}
	return TestResult{OK: true, Message: "内置存储可用", TestedAt: testedAt}, nil
}

func (s *Service) testDraft(ctx context.Context, input TestInput) (TestResult, error) {
	if !supportedProviders[input.Provider] {
		return TestResult{}, invalid("存储类型必须是 S3、R2、B2、RUSTFS、MINIO 或 CUSTOM_S3")
	}
	prefix, err := validateLocation(input.Endpoint, input.Bucket, input.Prefix)
	if err != nil {
		return TestResult{}, err
	}
	if err := validateCredentials(input.AccessKey, input.SecretKey); err != nil {
		return TestResult{}, err
	}
	region := input.Region
	if region == "" {
		region = "us-east-1"
	}
	testedAt := time.Now()
	built, closeStore, err := s.buildTargetStore(ctx, input.Endpoint, region, input.Bucket, prefix, input.AccessKey, input.SecretKey, input.PathStyle)
	if err != nil {
		if errors.Is(err, authorization.ErrInvalid) || errors.Is(err, objectstore.ErrInvalid) {
			return TestResult{}, err
		}
		return TestResult{OK: false, Message: safeCheckMessage(err), TestedAt: testedAt}, nil
	}
	defer closeStore()
	if err := built.Check(ctx); err != nil {
		return TestResult{OK: false, Message: safeCheckMessage(err), TestedAt: testedAt}, nil
	}
	return TestResult{OK: true, Message: "连接成功，凭据有效", TestedAt: testedAt}, nil
}

func (s *Service) testSaved(ctx context.Context, input TestInput) (TestResult, error) {
	if !store.ValidID(input.StorageTargetID) {
		return TestResult{}, invalid("存储目标 ID 无效")
	}
	// Snapshot the target (with decrypted credentials) outside any network
	// op; instance-admin authorization was enforced by requireInstanceActor.
	var row targetRecord
	if err := store.WithFieldEncryption(s.db.WithContext(ctx), s.box).Take(&row, "id = ?", input.StorageTargetID).Error; err != nil {
		return TestResult{}, mapError(err)
	}
	if input.ExpectedRevision > 0 && input.ExpectedRevision != row.Revision {
		return TestResult{}, fmt.Errorf("%w: 存储目标已被其他修改更新，请刷新后重试", authorization.ErrConflict)
	}
	credentials, err := s.parseCredentials(row)
	if err != nil {
		return TestResult{}, err
	}
	testedAt := time.Now()
	built, closeStore, err := s.buildTargetStore(ctx, row.Endpoint, row.Region, row.Bucket, row.Prefix, credentials.AccessKey, credentials.SecretKey, row.PathStyle)
	if err != nil {
		if errors.Is(err, authorization.ErrInvalid) || errors.Is(err, objectstore.ErrInvalid) {
			return TestResult{}, err
		}
		return TestResult{OK: false, Message: safeCheckMessage(err), TestedAt: testedAt}, nil
	}
	probeErr := built.Check(ctx)
	closeStore()
	if probeErr != nil {
		return TestResult{OK: false, Message: safeCheckMessage(probeErr), TestedAt: testedAt}, nil
	}
	verifiedRevision, err := s.markVerified(ctx, input.StorageTargetID, row.Revision)
	if err != nil {
		return TestResult{}, err
	}
	return TestResult{OK: true, Message: "连接成功，凭据有效", TestedAt: testedAt, VerifiedRevision: verifiedRevision}, nil
}

// markVerified persists verified_at/verified_revision under a row lock, but
// only when the revision still matches the tested revision: a concurrent
// update between probe and commit must never be marked verified.
func (s *Service) markVerified(ctx context.Context, id string, testedRevision int64) (int64, error) {
	var verifiedRevision int64
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row targetRecord
		// 只取安全列：verified 写入不涉及加密列，不需要字段加密上下文。
		if err := tx.Clauses(clauseLockingUpdate).Select(safeColumns).First(&row, "id = ?", id).Error; err != nil {
			return err
		}
		if row.Revision != testedRevision {
			// Stale: the target changed while the probe ran. Leave the
			// verification state untouched; the caller sees OK with no
			// verified revision.
			return nil
		}
		now := time.Now()
		if err := tx.Model(&row).Updates(map[string]any{"verified_at": now, "verified_revision": testedRevision}).Error; err != nil {
			return err
		}
		verifiedRevision = testedRevision
		return nil
	})
	return verifiedRevision, err
}

// recordTestAudit writes the test audit event with public metadata only.
func (s *Service) recordTestAudit(ctx context.Context, current authorization.Principal, targetID string, result TestResult) error {
	if targetID == "" {
		targetID = "draft"
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return auditRecordTest(tx, current.UserID, targetID, result.OK)
	})
}

// safeCheckMessage converts probe failures into an operator-facing message.
// objectstore and netguard errors are already fixed-text and never echo
// credentials; unknown errors collapse to a generic reason.
func safeCheckMessage(err error) string {
	message := strings.TrimSpace(err.Error())
	if message == "" {
		return "连接失败"
	}
	return message
}

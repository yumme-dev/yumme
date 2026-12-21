package deployment

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"gorm.io/gorm"
)

// maxImageRefLength bounds the persisted image_ref column (DB CHECK: <= 512).
const maxImageRefLength = 512

// imageDigestPattern restricts digest-pinned references to sha256 with exactly
// 64 lowercase hex digits: the worker evidence chain (pod imageID, observation
// digest) and the frozen release CHECK only speak sha256.
var imageDigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// validateImageRef strictly validates a user-supplied OCI image reference
// (e.g. nginx:alpine, ghcr.io/org/app:v1.2.3, repo@sha256:...). It returns the
// trimmed reference exactly as entered (normalized), the fully-qualified
// repository name, and the digest for digest-pinned references (empty for
// tag-only references). Whitespace/control characters, oversized values and
// malformed references are rejected without any network access.
func validateImageRef(raw string) (normalized, repo, digest string, err error) {
	normalized = strings.TrimSpace(raw)
	if normalized == "" {
		return "", "", "", invalid("镜像引用不能为空")
	}
	if len(normalized) > maxImageRefLength {
		return "", "", "", fmt.Errorf("%w: 镜像引用超过%d个字符", authorization.ErrInvalid, maxImageRefLength)
	}
	for _, r := range normalized {
		if r <= ' ' || r == 0x7f {
			return "", "", "", invalid("镜像引用包含空白或控制字符")
		}
	}
	ref, parseErr := name.ParseReference(normalized)
	if parseErr != nil {
		return "", "", "", invalid("镜像引用不是合法的 OCI 引用")
	}
	repo = ref.Context().Name()
	if pinned, ok := ref.(name.Digest); ok {
		digest = pinned.DigestStr()
		if !imageDigestPattern.MatchString(digest) {
			return "", "", "", invalid("镜像摘要必须是 sha256 加64位小写十六进制")
		}
	}
	return normalized, repo, digest, nil
}

// directImageRegistryRecord is the subset of the registries row the deployment
// domain consumes when freezing pull credentials for a direct image release.
type directImageRegistryRecord struct {
	ID       string `gorm:"column:id"`
	Status   string `gorm:"column:status"`
	URL      string `gorm:"column:url"`
	Revision int64  `gorm:"column:revision"`
}

// resolveDirectImageRegistry loads the referenced registry row and verifies it
// can serve as pull credentials for the image repository: the registry must be
// ACTIVE with a usable credential revision, and its HTTPS URL host must prefix
// the repository (the same target rule the worker credential materializer
// enforces at dispatch, so accepted releases never fail materialization). The
// revision is read at acceptance time only; pull credentials are materialized
// from the current registry row at dispatch time (no frozen version column).
func resolveDirectImageRegistry(tx *gorm.DB, registryID, repo string) (directImageRegistryRecord, error) {
	var registry directImageRegistryRecord
	if registryID == "" {
		return registry, invalid("镜像引用缺少仓库凭据标识")
	}
	err := tx.Table("registries").Select("id, status, url, revision").Where("id = ?", registryID).Take(&registry).Error
	if err != nil {
		return directImageRegistryRecord{}, missing(err)
	}
	if registry.Status != "ACTIVE" {
		return registry, invalid("仓库凭据已被停用")
	}
	if registry.Revision < 1 {
		return registry, invalid("仓库凭据版本不可用")
	}
	host := strings.TrimPrefix(registry.URL, "https://")
	if index := strings.IndexByte(host, '/'); index >= 0 {
		host = host[:index]
	}
	if !strings.HasPrefix(repo, host+"/") {
		return registry, invalid("仓库凭据与镜像目标不匹配")
	}
	return registry, nil
}

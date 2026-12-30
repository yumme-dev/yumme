package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/build"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/infra/registryclient"
	"github.com/yumme-dev/yumme/internal/lib/netguard"
	"gorm.io/gorm"
)

// artifactReader 只按登记仓库的当前凭据访问原始仓库，网络访问在数据库事务之外；
// 默认不允许跨主机认证，白名单只能由实例装配配置注入。
// 凭据不再有版本：registries 行的当前口令即事实，修改口令后旧派发不再可用。
type artifactReader struct {
	db          *gorm.DB
	inventory   *inventory.Service
	authHosts   map[string][]string
	deniedHosts []string
	// netPolicy 是实例装配固化的出口网络策略：跨主机 blob 重定向目标由它单独
	// 裁决（nil 即默认 fail-closed：仅公网 HTTPS）。
	netPolicy *netguard.Policy
}

// testRegistryTLS lets white-box tests in this package trust the self-signed
// certificate of a local mock registry; production leaves it nil so the system
// certificate pool applies unchanged.
var testRegistryTLS *tls.Config

func (r *artifactReader) read(ctx context.Context, registryID, repository, digest, platform string) (registryclient.Artifact, error) {
	var credential inventory.RegistryCredential
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		credential, err = r.inventory.MaterializeRegistryCredential(tx, registryID)
		return err
	})
	if err != nil {
		return registryclient.Artifact{}, err
	}
	defer credential.Clear()
	origin, err := url.Parse(credential.URL)
	if err != nil || origin.Scheme != "https" || !strings.HasPrefix(repository, origin.Host+"/") {
		return registryclient.Artifact{}, registryclient.ErrInvalid
	}
	client, err := registryclient.New(registryclient.Config{URL: credential.URL, Username: credential.Username, Password: string(credential.Password), AllowPrivate: true, AllowedAuthHosts: r.authHosts[registryID], DeniedHosts: r.deniedHosts, TLSConfig: testRegistryTLS, Netguard: r.netPolicy})
	if err != nil {
		return registryclient.Artifact{}, err
	}
	defer client.Close()
	return client.Verify(ctx, repository+"@"+digest, platform)
}

type buildArtifactVerifier struct{ reader *artifactReader }

func (v buildArtifactVerifier) Verify(ctx context.Context, in build.VerificationRequest) (build.VerificationResult, error) {
	artifact, err := v.reader.read(ctx, in.RegistryID, in.Repository, in.Digest, in.Platform)
	if err != nil {
		// 只有明确不可运行/摘要错误才永久失败；网络暂不可用保留待验证以供后台重试。
		if errors.Is(err, registryclient.ErrDigest) || errors.Is(err, registryclient.ErrManifest) || errors.Is(err, registryclient.ErrPlatform) || errors.Is(err, registryclient.ErrInvalid) || errors.Is(err, registryclient.ErrUnsafeTarget) {
			return build.VerificationResult{}, build.ErrVerification
		}
		return build.VerificationResult{}, err
	}
	return build.VerificationResult{Repository: artifact.Repository, Digest: artifact.Digest, Platform: artifact.Platform}, nil
}

// delete deletes a digest-pinned manifest from the registered registry using
// the same short credential transaction and guarded client construction as
// read; the network call itself runs outside any database transaction.
func (r *artifactReader) delete(ctx context.Context, registryID, repository, digest string) error {
	var credential inventory.RegistryCredential
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		credential, err = r.inventory.MaterializeRegistryCredential(tx, registryID)
		return err
	})
	if errors.Is(err, authorization.ErrNotFound) {
		// The registry row is already gone: nothing is left to delete remotely,
		// so the DB row may converge to PRUNED.
		return nil
	}
	if err != nil {
		return err
	}
	defer credential.Clear()
	origin, err := url.Parse(credential.URL)
	if err != nil || origin.Scheme != "https" || !strings.HasPrefix(repository, origin.Host+"/") {
		return registryclient.ErrInvalid
	}
	client, err := registryclient.New(registryclient.Config{URL: credential.URL, Username: credential.Username, Password: string(credential.Password), AllowPrivate: true, AllowedAuthHosts: r.authHosts[registryID], DeniedHosts: r.deniedHosts, TLSConfig: testRegistryTLS, Netguard: r.netPolicy})
	if err != nil {
		return err
	}
	defer client.Close()
	if err := client.DeleteManifest(ctx, repository+"@"+digest); err != nil {
		if errors.Is(err, registryclient.ErrDeleteUnsupported) {
			return build.ErrArtifactDeleteUnsupported
		}
		return err
	}
	return nil
}

// buildArtifactDeleter adapts artifactReader to the build domain's
// ArtifactDeleter interface for the registry GC loop.
type buildArtifactDeleter struct{ reader *artifactReader }

func (d buildArtifactDeleter) Delete(ctx context.Context, registryID, repository, digest string) error {
	return d.reader.delete(ctx, registryID, repository, digest)
}

type deploymentArtifactVerifier struct{ reader *artifactReader }

func (v deploymentArtifactVerifier) Verify(ctx context.Context, in deployment.ArtifactSnapshot) error {
	_, err := v.reader.read(ctx, in.RegistryID, in.Repository, in.Digest, in.Platform)
	if err != nil {
		// 与构建侧核验同一分类（见 buildArtifactVerifier）：明确不可运行（摘要/
		// manifest/平台不符、目标被拒、配置非法）与登记仓库缺失属永久失效，
		// 仓库暂不可用等网络错误保持暂态；自动发布据此区分终态关停与退避重试，
		// 手动发布统一按不可受理呈现（transport 与 ErrVerification 同映射）。
		if errors.Is(err, registryclient.ErrDigest) || errors.Is(err, registryclient.ErrManifest) || errors.Is(err, registryclient.ErrPlatform) || errors.Is(err, registryclient.ErrInvalid) || errors.Is(err, registryclient.ErrUnsafeTarget) || errors.Is(err, authorization.ErrNotFound) {
			return fmt.Errorf("%w: %v", deployment.ErrArtifactInvalid, err)
		}
		return deployment.ErrVerification
	}
	return nil
}

package server

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"net/url"
	"strings"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/build"
	"github.com/yumme-dev/yumme/internal/domains/buildsecret"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/domains/enrollment"
	"github.com/yumme-dev/yumme/internal/domains/gitsource"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/domains/source"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"github.com/yumme-dev/yumme/internal/transport"
	"github.com/yumme-dev/yumme/internal/transport/workergateway"
	"gorm.io/gorm"
)

// workerMaterials 只由 mTLS 网关调用；数据库中重新读取冻结的引用，不信任传入命令中的材料。
type workerMaterials struct {
	db        *gorm.DB
	box       *security.SecretBox
	source    *source.Service
	secrets   *buildsecret.Service
	inventory *inventory.Service
	gitsource *gitsource.Service
	baseURL   string
}

func (m *workerMaterials) MaterializeBuild(ctx context.Context, identity enrollment.Identity, dispatch build.Dispatch) (result workergateway.BuildMaterial, err error) {
	if dispatch.Command != "RUN" || identity.ClusterID != dispatch.ClusterID || identity.WorkerID != dispatch.WorkerID {
		return result, authorization.ErrDenied
	}
	err = m.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		frozen, err := build.FrozenBuildMaterialForGrant(tx, dispatch.WorkspaceID, dispatch.ApplicationID, dispatch.BuildID)
		if err != nil {
			return err
		}
		if dispatch.RegistryID != frozen.RegistryID || dispatch.Repository != frozen.Repository {
			return authorization.ErrDenied
		}
		credential, err := m.inventory.MaterializeRegistryCredential(tx, frozen.RegistryID)
		if err != nil {
			return err
		}
		if err = validateCredentialTarget(credential.URL, frozen.Repository); err != nil {
			credential.Clear()
			return err
		}
		result.Registry = &platformv1.WorkerRegistryCredential{Origin: credential.URL, Username: credential.Username, Password: credential.Password}
		if dispatch.SourceType == build.SourceTypeGit {
			// GIT builds carry no source_build_grant: the worker clones the
			// repository itself, so resolve the saved Git source credentials
			// instead of a snapshot download URL. The pinned commit travels on
			// the dispatch, never from a concurrent row update.
			credentials, err := m.gitsource.ResolveForBuild(ctx, dispatch.WorkspaceID, dispatch.ApplicationID)
			if err != nil {
				return err
			}
			if credentials.RepoURL != dispatch.GitRepoURL || dispatch.GitBranch == "" {
				return authorization.ErrConflict
			}
			result.GitSource = &platformv1.WorkerGitSource{RepoUrl: dispatch.GitRepoURL, Branch: dispatch.GitBranch, CommitSha: dispatch.GitCommitSHA, Username: credentials.Username, Token: []byte(credentials.Token)}
		} else {
			grant, err := m.source.GrantForBuild(tx, m.box, build.WorkerIdentity{ClusterID: identity.ClusterID, WorkerID: identity.WorkerID, CertificateSerial: identity.Serial}, dispatch.AttemptID)
			if err != nil {
				return err
			}
			if grant.BuildID != dispatch.BuildID || grant.WorkspaceID != dispatch.WorkspaceID || grant.ApplicationID != dispatch.ApplicationID || grant.SHA256 != dispatch.SourceSHA256 {
				return authorization.ErrDenied
			}
			result.Source = &platformv1.WorkerSourceGrant{Url: strings.TrimRight(m.baseURL, "/") + transport.BuildSourceGrantDownloadPath, Token: grant.Token, Sha256: "sha256:" + grant.SHA256, ExpiresUnix: grant.ExpiresAt.Unix()}
		}
		// 密钥引用随构建冻结在 builds.config_snapshot；这里按引用物化当前值，
		// 停用不追溯已在途的构建。
		refs := make([]buildsecret.Ref, 0, len(dispatch.Config.SecretRefs))
		for _, secretRef := range dispatch.Config.SecretRefs {
			refs = append(refs, buildsecret.Ref{SecretID: secretRef.SecretID, Name: secretRef.Name})
		}
		values, err := m.secrets.Materialize(tx, frozen.WorkspaceID, frozen.ApplicationID, refs)
		if err != nil {
			return err
		}
		for _, secretRef := range dispatch.Config.SecretRefs {
			value, ok := values[secretRef.SecretID]
			if !ok {
				return authorization.ErrNotFound
			}
			result.Secrets = append(result.Secrets, &platformv1.WorkerBuildSecret{Name: secretRef.Name, Value: []byte(value)})
		}
		return nil
	})
	if err != nil {
		if result.Registry != nil {
			clear(result.Registry.Password)
		}
		for _, secret := range result.Secrets {
			clear(secret.Value)
		}
		return workergateway.BuildMaterial{}, err
	}
	return result, nil
}

// MaterializeDeployment 在应用操作行锁内重新验证 generation、节点和已登记证书；
// 即使调用方传入过期派发或伪造仓库，也只能读取关联 release 的冻结凭据。
func (m *workerMaterials) MaterializeDeployment(ctx context.Context, identity enrollment.Identity, certificate *x509.Certificate, dispatch deployment.Dispatch) (result *platformv1.WorkerRegistryCredential, err error) {
	if certificate == nil || certificate.SerialNumber == nil || certificate.SerialNumber.Text(16) != identity.Serial || len(certificate.Raw) == 0 || dispatch.Action == deployment.Stop {
		return nil, authorization.ErrDenied
	}
	certHash := sha256.Sum256(certificate.Raw)
	err = m.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// 顺序与 ClaimPending、撤销证书及停止操作一致，提交前不可放开身份锁。
		worker := deployment.WorkerIdentity{ClusterID: identity.ClusterID, WorkerID: identity.WorkerID, CertificateSerial: identity.Serial, CertificateSHA256: hex.EncodeToString(certHash[:])}
		if err := deployment.AuthenticateWorkerTx(tx, worker); err != nil {
			return err
		}
		if err := deployment.LockActiveApplicationForDispatch(tx, dispatch.WorkspaceID, dispatch.ApplicationID); err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrDenied
			}
			return err
		}
		frozen, err := deployment.FrozenDeploymentForDispatch(tx, dispatch, worker, hex.EncodeToString(certHash[:]))
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return authorization.ErrDenied
		}
		if err != nil {
			return err
		}
		if dispatch.Action != frozen.Action || dispatch.Placement.ClusterID != identity.ClusterID || dispatch.Placement.WorkerID != identity.WorkerID || dispatch.Artifact.RegistryID != frozen.RegistryID || dispatch.Artifact.Repository != frozen.Repository || dispatch.Artifact.Digest != frozen.Digest || dispatch.Artifact.Platform != frozen.Platform {
			return authorization.ErrDenied
		}
		if frozen.RegistryID == "" {
			// Public direct-image release: no registry credential exists and
			// none may be materialized; the worker pulls the public image
			// without pull credentials.
			return nil
		}
		credential, err := m.inventory.MaterializeRegistryCredential(tx, frozen.RegistryID)
		if err != nil {
			return err
		}
		if err := validateCredentialTarget(credential.URL, frozen.Repository); err != nil {
			credential.Clear()
			return err
		}
		result = &platformv1.WorkerRegistryCredential{Origin: credential.URL, Username: credential.Username, Password: credential.Password}
		return nil
	})
	if err != nil {
		if result != nil {
			clear(result.Password)
		}
		return nil, err
	}
	return result, nil
}

func validateCredentialTarget(origin, repository string) error {
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") || !strings.HasPrefix(repository, parsed.Host+"/") {
		return errors.New("仓库凭据与冻结镜像目标不匹配")
	}
	return nil
}

var _ workergateway.BuildMaterializer = (*workerMaterials)(nil)
var _ workergateway.DeploymentMaterializer = (*workerMaterials)(nil)

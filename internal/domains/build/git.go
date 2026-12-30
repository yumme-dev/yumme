package build

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// gitCommitSHA accepts an optional short/full lowercase hex commit SHA.
var gitCommitRE = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

const (
	maxGitRepoURLBytes = 1024
	maxGitBranchBytes  = 255
)

// GitBuildInput requests a build whose source is cloned from a Git repository
// instead of an uploaded snapshot. The worker performs the shallow clone at
// dispatch time; the control plane never fetches the repository itself.
type GitBuildInput struct {
	RepoURL                string `json:"repoUrl"`
	Branch                 string `json:"branch"`
	CommitSHA              string `json:"commitSha"`
	AutoDeploy             bool   `json:"autoDeploy"`
	RuntimeConfigRevision  int64  `json:"runtimeConfigRevision"`
	ExpectedPolicyRevision int64  `json:"expectedPolicyRevision"`
	IdempotencyKey         string `json:"idempotencyKey"`
	// DisableCache 跳过本次构建的 BuildKit 注册表缓存（受理时冻结进配置快照）。
	DisableCache bool `json:"disableCache,omitempty"`
}

// validateOptionalGitProvenance validates optional Git branch and commit SHA
// metadata attached to snapshot builds.
func validateOptionalGitProvenance(branch, commitSHA string) error {
	if branch != "" && (len(branch) > maxGitBranchBytes || !utf8.ValidString(branch) || strings.ContainsAny(branch, " \t\r\n\x00") || strings.Contains(branch, "..") || strings.HasPrefix(branch, "-")) {
		return authorization.ErrInvalid
	}
	if commitSHA != "" && !gitCommitRE.MatchString(commitSHA) {
		return authorization.ErrInvalid
	}
	return nil
}

// validateGitBuildInput enforces GitBuildInput invariants before any database
// work: an http(s) repo URL without embedded credentials, a safe branch name,
// an optional commit SHA, and the usual idempotency/policy revision bounds.
func validateGitBuildInput(in GitBuildInput) error {
	if in.RepoURL == "" || len(in.RepoURL) > maxGitRepoURLBytes || !utf8.ValidString(in.RepoURL) || strings.ContainsAny(in.RepoURL, " \t\r\n\x00") {
		return authorization.ErrInvalid
	}
	parsed, err := url.Parse(in.RepoURL)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" || parsed.User != nil || strings.Contains(parsed.Host, "@") {
		return authorization.ErrInvalid
	}
	if in.Branch == "" {
		return authorization.ErrInvalid
	}
	if err := validateOptionalGitProvenance(in.Branch, in.CommitSHA); err != nil {
		return err
	}
	if in.ExpectedPolicyRevision < 1 || (!in.AutoDeploy && in.RuntimeConfigRevision != 0) || !store.ValidIdempotencyKey(in.IdempotencyKey) {
		return authorization.ErrInvalid
	}
	return nil
}

// latestGitConfig reads the newest saved build config revision; applications
// without any saved config build with the default context.
func latestGitConfig(tx *gorm.DB, ws, app string) (Config, int64, error) {
	var record configRecord
	err := tx.Where("workspace_id = ? AND application_id = ?", ws, app).Order("revision DESC").Take(&record).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return Config{Context: "."}, 0, nil
	}
	if err != nil {
		return Config{}, 0, err
	}
	return record.Spec, record.Revision, nil
}

// resolveGitMethod freezes the build method for a Git build: an explicitly
// configured Dockerfile is authoritative; otherwise the method stays empty and
// the worker detects Dockerfile vs Railpack from the cloned repository.
func resolveGitMethod(c Config) Config {
	if c.Dockerfile != "" {
		c.Method = MethodDockerfile
		return c
	}
	c.Method = ""
	return c
}

// resolveAutoDeployRevision validates the requested runtime config revision,
// or auto-selects the latest confirmed one when requested is zero so webhook
// callers do not need to know the current revision.
func (s *Service) resolveAutoDeployRevision(tx *gorm.DB, ws, app string, requested int64) (int64, error) {
	revision, confirmed, err := s.latestRevision(tx, ws, app)
	if err != nil {
		return 0, err
	}
	if revision == 0 {
		// Application has no runtime config revision yet; mirror ErrNotFound semantics.
		return 0, authorization.ErrNotFound
	}
	if requested != 0 && requested != revision {
		return 0, authorization.ErrConflict
	}
	if !confirmed {
		return 0, invalid("运行配置尚未确认")
	}
	return revision, nil
}

// CreateGitBuild accepts a GIT build: the worker clones RepoURL at Branch
// (optionally pinned to CommitSHA) during dispatch instead of pulling a source
// snapshot. Requires BuildWrite, plus DeploymentWrite and ConfigRead when
// auto-deploying. Snapshot builds (CreateBuild) are unaffected.
//
// The acceptance runs under a shared (non-exclusive) Access lock: creating a
// build freezes facts but does not mutate user/workspace/application RBAC
// roles or credentials, so it must not queue behind exclusive permission
// mutations. Application-level serialization still holds via the application
// row lock and the idempotency key below.
func (s *Service) CreateGitBuild(ctx context.Context, p authorization.Principal, ws, app string, in GitBuildInput) (View, error) {
	var out View
	if err := validateGitBuildInput(in); err != nil {
		return out, err
	}
	raw, _ := json.Marshal(struct {
		App   string
		Input GitBuildInput
	}{app, in})
	fingerprint := hash(raw)
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		actions := []authorization.Action{authorization.BuildWrite}
		if in.AutoDeploy {
			actions = append(actions, authorization.DeploymentWrite, authorization.ConfigRead)
		}
		for _, action := range actions {
			if _, _, err := s.access.Application(tx, current, ws, app, action); err != nil {
				return err
			}
		}
		// Serialize cross-application requests sharing the same actor/idempotency key.
		key, _ := json.Marshal([]string{ws, current.UserID, in.IdempotencyKey})
		if err := lockIdempotencyKey(tx, string(key)); err != nil {
			return err
		}
		resultID, replayed, err := store.LookupIdempotencyKey(tx, ws, current.UserID, idempotencyActionCreateGit, in.IdempotencyKey, fingerprint)
		if err != nil {
			if errors.Is(err, store.ErrIdempotencyConflict) {
				return authorization.ErrConflict
			}
			return err
		}
		if replayed {
			var previous buildRecord
			if err := tx.First(&previous, "workspace_id = ? AND application_id = ? AND id = ?", ws, app, resultID).Error; err != nil {
				return missing(err)
			}
			out, err = s.view(tx, previous)
			return err
		}
		var application model.Application
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&application, "workspace_id = ? AND id = ? AND status = ?", ws, app, model.ResourceActive).Error; err != nil {
			return missing(err)
		}
		if in.AutoDeploy {
			if err := lockDefaultEnvironment(tx); err != nil {
				return err
			}
		}
		config, configRev, err := latestGitConfig(tx, ws, app)
		if err != nil {
			return err
		}
		// Method resolution differs from snapshot builds: without a configured
		// Dockerfile the worker detects Dockerfile vs Railpack after cloning,
		// so the frozen method stays empty here (never pre-set to RAILPACK).
		config = resolveGitMethod(config)
		// disable_cache 只作用于本次构建，受理时冻结进配置快照。
		if in.DisableCache {
			config.DisableCache = true
		}
		config, err = validateConfig(config)
		if err != nil {
			return err
		}
		config.SecretRefs, err = s.resolveSecrets(tx, ws, app, config.SecretRefs)
		if err != nil {
			return err
		}
		var runtimeRevision *int64
		if in.AutoDeploy {
			revision, err := s.resolveAutoDeployRevision(tx, ws, app, in.RuntimeConfigRevision)
			if err != nil {
				return err
			}
			runtimeRevision = &revision
		}
		policyRevision, registryID, execution, err := prepareExecution(tx, app, in.ExpectedPolicyRevision)
		if err != nil {
			return err
		}
		// Queue collapse mirrors snapshot acceptance: older QUEUED builds of
		// the same application are superseded; occupied builds are untouched.
		if err := supersedeQueuedBuilds(tx, ws, app, current.UserID); err != nil {
			return err
		}
		id, err := store.NextID(tx, "builds")
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		// ClusterID stays NULL while QUEUED: late binding assigns the cluster
		// when a ready worker claims the shared queue. The frozen platform is
		// the one resolved from the execution snapshot's cluster, never the
		// amd64 default.
		record := buildRecord{ID: id, WorkspaceID: ws, ApplicationID: app, ActorID: current.UserID, ActorAuthVersion: current.AuthVersion, SourceType: SourceTypeGit, SourceSnapshotID: nil, SourceSHA256: "", GitRepoURL: in.RepoURL, GitBranch: in.Branch, GitCommitSHA: in.CommitSHA, ConfigRevision: configRev, ConfigSnapshot: config, PolicyRevision: policyRevision, ClusterID: nil, RegistryID: registryID, Repository: execution.ImageRepository, Platform: execution.Platform, RuntimeConfigRevision: runtimeRevision, State: Queued, DesiredState: "RUN", Version: 1, CreatedAt: now, UpdatedAt: now, DeadlineAt: now.Add(time.Hour)}
		if record.RuntimeConfigRevision != nil {
			if err := freezeAutoDeployment(tx, &record); err != nil {
				return err
			}
		}
		if err := tx.Create(&record).Error; err != nil {
			return err
		}
		if err := store.RecordIdempotencyKey(tx, ws, current.UserID, idempotencyActionCreateGit, in.IdempotencyKey, fingerprint, id, store.DefaultIdempotencyTTL); err != nil {
			return err
		}
		if err := audit.Record(tx, current.UserID, "build.create_git", "build", id, &ws, &app); err != nil {
			return err
		}
		out, err = s.view(tx, record)
		return err
	})
	if err != nil {
		return View{}, err
	}
	return out, nil
}

package build

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"gorm.io/gorm"
)

func gitInput(key string) GitBuildInput {
	return GitBuildInput{
		RepoURL:                "https://github.com/org/repo.git",
		Branch:                 "main",
		CommitSHA:              "1234567890abcdef1234567890abcdef12345678",
		ExpectedPolicyRevision: 1,
		IdempotencyKey:         key,
	}
}

func TestCreateGitBuildLifecycleAndDispatch(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	b, err := e.service.CreateGitBuild(ctx, e.admin, "201", "301", gitInput("git-one"))
	if err != nil {
		t.Fatal(err)
	}
	if b.SourceType != SourceTypeGit || b.GitRepoURL != "https://github.com/org/repo.git" || b.GitBranch != "main" || b.GitCommitSHA != "1234567890abcdef1234567890abcdef12345678" {
		t.Fatal(b)
	}
	if b.SourceSnapshotID != "" {
		t.Fatal("git build must not reference a snapshot:", b)
	}
	// Method stays empty when no Dockerfile is configured: the worker detects
	// Dockerfile vs Railpack after cloning.
	if b.Config.Method != "" || b.Config.Context != "." {
		t.Fatal(b.Config)
	}
	var row struct {
		SourceType       string  `gorm:"column:source_type"`
		SourceSnapshotID *string `gorm:"column:source_snapshot_id"`
		SourceSHA256     string  `gorm:"column:source_sha256"`
		GitRepoURL       string  `gorm:"column:git_repo_url"`
	}
	if err := e.db.Table("builds").Select("source_type", "source_snapshot_id", "source_sha256", "git_repo_url").Where("id = ?", b.ID).Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.SourceType != "GIT" || row.SourceSnapshotID != nil || row.SourceSHA256 != "" || row.GitRepoURL == "" {
		t.Fatal(row)
	}
	var audits int64
	if err := e.db.Table("audit_events").Where("action = ? AND object_id = ?", "build.create_git", b.ID).Count(&audits).Error; err != nil || audits != 1 {
		t.Fatal(audits, err)
	}
	// Claim dispatches the Git provenance and skips the snapshot gate.
	d := claim(t, e)
	if d.BuildID != b.ID {
		t.Fatal(d)
	}
	if d.SourceType != SourceTypeGit || d.GitRepoURL != "https://github.com/org/repo.git" || d.GitBranch != "main" || d.GitCommitSHA != "1234567890abcdef1234567890abcdef12345678" || d.SourceSnapshotID != "" {
		t.Fatal(d)
	}
	// Get and List surface the same provenance.
	got := get(t, e, b.ID)
	if got.SourceType != SourceTypeGit || got.GitBranch != "main" {
		t.Fatal(got)
	}
	page, err := e.service.List(ctx, e.admin, "201", "301", 20, "")
	if err != nil || len(page.Items) != 1 || page.Items[0].SourceType != SourceTypeGit {
		t.Fatal(page, err)
	}
}

func TestCreateGitBuildConfigMethodFreezing(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	// Explicit Dockerfile freezes MethodDockerfile for the Git build.
	revision, err := e.service.SaveConfig(ctx, e.admin, "201", "301", 0, Config{Dockerfile: "Dockerfile"})
	if err != nil || revision != 1 {
		t.Fatal(revision, err)
	}
	b, err := e.service.CreateGitBuild(ctx, e.admin, "201", "301", gitInput("git-dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	if b.ConfigRevision != revision || b.Config.Method != MethodDockerfile || b.Config.Dockerfile != "Dockerfile" {
		t.Fatal(b.Config)
	}
	// A second application without saved config keeps the empty method.
	other, err := e.service.CreateGitBuild(ctx, e.admin, "201", "302", gitInput("git-auto"))
	if err != nil {
		t.Fatal(err)
	}
	if other.Config.Method != "" {
		t.Fatal(other.Config)
	}
}

func TestCreateGitBuildAutoDeployRevisionResolution(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	in := gitInput("git-autodeploy")
	in.AutoDeploy = true
	// No runtime config at all.
	if _, err := e.service.CreateGitBuild(ctx, e.admin, "201", "301", in); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatal(err)
	}
	// Unconfirmed latest revision is rejected.
	envID := defaultEnvID(t, e)
	target := testkit.DeploymentID(t, e.db, "301", envID, "default")
	mustExec(t, e.db, "INSERT INTO runtime_config_revisions (id, workspace_id, application_id, environment_id, revision, confirmed, spec, created_by, deployment_id) VALUES ('601', '201', '301', ?, 1, FALSE, '{}', '102', ?)", envID, target)
	if _, err := e.service.CreateGitBuild(ctx, e.admin, "201", "301", in); err == nil {
		t.Fatal("unconfirmed runtime config accepted")
	}
	mustExec(t, e.db, "UPDATE runtime_config_revisions SET confirmed=TRUE WHERE id='601'")
	testkit.SeedServingDatabase(t, e.db, target)
	mustExec(t, e.db, "UPDATE application_runtime_states SET generation=4 WHERE deployment_id=?", target)
	// RuntimeConfigRevision 0 auto-resolves to the latest confirmed revision.
	b, err := e.service.CreateGitBuild(ctx, e.admin, "201", "301", in)
	if err != nil {
		t.Fatal(err)
	}
	if b.RuntimeConfigRevision == nil || *b.RuntimeConfigRevision != 1 {
		t.Fatal(b)
	}
	var pinned buildRecord
	if err := e.db.Take(&pinned, "id=?", b.ID).Error; err != nil {
		t.Fatal(err)
	}
	if pinned.DeploymentID == nil || *pinned.DeploymentID != target || pinned.ExpectedServingRelease == nil ||
		pinned.ExpectedRuntimeGeneration == nil || *pinned.ExpectedRuntimeGeneration != 4 {
		t.Fatal("auto-deploy did not pin the deployment, serving release and generation")
	}
	// An explicit stale revision conflicts.
	stale := in
	stale.IdempotencyKey = "git-stale"
	stale.RuntimeConfigRevision = 2
	if _, err := e.service.CreateGitBuild(ctx, e.admin, "201", "301", stale); !errors.Is(err, authorization.ErrConflict) {
		t.Fatal(err)
	}
	// The explicit matching revision is accepted.
	stale.RuntimeConfigRevision = 1
	if _, err := e.service.CreateGitBuild(ctx, e.admin, "201", "301", stale); err != nil {
		t.Fatal(err)
	}
}

func TestCreateGitBuildValidationAndAuthorization(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	bad := []GitBuildInput{
		{RepoURL: "", Branch: "main", ExpectedPolicyRevision: 1, IdempotencyKey: "k"},
		{RepoURL: "ftp://github.com/org/repo", Branch: "main", ExpectedPolicyRevision: 1, IdempotencyKey: "k"},
		{RepoURL: "https://user:pass@github.com/org/repo", Branch: "main", ExpectedPolicyRevision: 1, IdempotencyKey: "k"},
		{RepoURL: "https://github.com/org/repo x", Branch: "main", ExpectedPolicyRevision: 1, IdempotencyKey: "k"},
		{RepoURL: "https://github.com/org/repo", Branch: "", ExpectedPolicyRevision: 1, IdempotencyKey: "k"},
		{RepoURL: "https://github.com/org/repo", Branch: "..", ExpectedPolicyRevision: 1, IdempotencyKey: "k"},
		{RepoURL: "https://github.com/org/repo", Branch: "-branch", ExpectedPolicyRevision: 1, IdempotencyKey: "k"},
		{RepoURL: "https://github.com/org/repo", Branch: "main", CommitSHA: "ZZZ", ExpectedPolicyRevision: 1, IdempotencyKey: "k"},
		{RepoURL: "https://github.com/org/repo", Branch: "main", CommitSHA: "ABCDEF1", ExpectedPolicyRevision: 1, IdempotencyKey: "k"},
		{RepoURL: "https://github.com/org/repo", Branch: "main", ExpectedPolicyRevision: 0, IdempotencyKey: "k"},
		{RepoURL: "https://github.com/org/repo", Branch: "main", ExpectedPolicyRevision: 1, IdempotencyKey: ""},
		{RepoURL: "https://github.com/org/repo", Branch: "main", ExpectedPolicyRevision: 1, IdempotencyKey: "k", RuntimeConfigRevision: 3},
	}
	for i, in := range bad {
		if _, err := e.service.CreateGitBuild(ctx, e.admin, "201", "301", in); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("case %d: err=%v", i, err)
		}
	}
	// Viewer lacks BuildWrite; denial is surfaced as existence-hiding NotFound.
	if _, err := e.service.CreateGitBuild(ctx, e.viewer, "201", "301", gitInput("viewer-git")); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatal(err)
	}
	// Cross-workspace app is invisible.
	if _, err := e.service.CreateGitBuild(ctx, e.admin, "202", "301", gitInput("cross-git")); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatal(err)
	}
	// Viewer keeps BuildRead on app 301 and can view an existing git build there.
	b, err := e.service.CreateGitBuild(ctx, e.admin, "201", "301", gitInput("viewer-view"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.service.Get(ctx, e.viewer, "201", "301", b.ID); err != nil {
		t.Fatal(err)
	}
}

func TestCreateGitBuildIdempotency(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	first, err := e.service.CreateGitBuild(ctx, e.admin, "201", "301", gitInput("git-idem"))
	if err != nil {
		t.Fatal(err)
	}
	replay, err := e.service.CreateGitBuild(ctx, e.admin, "201", "301", gitInput("git-idem"))
	if err != nil || replay.ID != first.ID {
		t.Fatal(replay, err)
	}
	different := gitInput("git-idem")
	different.Branch = "dev"
	if _, err := e.service.CreateGitBuild(ctx, e.admin, "201", "301", different); !errors.Is(err, authorization.ErrConflict) {
		t.Fatal(err)
	}
	// Same key under another application conflicts on fingerprint.
	if _, err := e.service.CreateGitBuild(ctx, e.admin, "201", "302", gitInput("git-idem")); !errors.Is(err, authorization.ErrConflict) {
		t.Fatal(err)
	}
	// Snapshot builds sharing the idempotency key space stay isolated by actor+key lookup per fingerprint.
	in := input("shared-key")
	if _, err := e.service.CreateBuild(ctx, e.admin, "201", "301", in); err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotBuildsKeepWorkingWithNullableSnapshot(t *testing.T) {
	e := setup(t)
	b := create(t, e, "snapshot-still-works")
	if b.SourceType != SourceTypeSnapshot || b.SourceSnapshotID != "401" {
		t.Fatal(b)
	}
	d := claim(t, e)
	if d.SourceType != SourceTypeSnapshot || d.SourceSnapshotID != "401" || d.GitRepoURL != "" {
		t.Fatal(d)
	}
	var row struct {
		SourceType       string  `gorm:"column:source_type"`
		SourceSnapshotID *string `gorm:"column:source_snapshot_id"`
	}
	if err := e.db.Table("builds").Select("source_type", "source_snapshot_id").Where("id = ?", b.ID).Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.SourceType != "SNAPSHOT" || row.SourceSnapshotID == nil || *row.SourceSnapshotID != "401" {
		t.Fatal(row)
	}
}

func TestGitBuildIdempotencyByteLimit(t *testing.T) {
	e := setup(t)
	create := func(key string) (View, error) {
		return e.service.CreateGitBuild(context.Background(), e.admin, "201", "301", gitInput(key))
	}
	for _, key := range []string{strings.Repeat("a", 128), strings.Repeat("界", 42) + "ab"} {
		b, err := create(key)
		if err != nil {
			t.Fatal(err)
		}
		replay, err := create(key)
		if err != nil || replay.ID != b.ID {
			t.Fatalf("replay failed: %v", err)
		}
		if _, err := create(key + "c"); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("129-byte key: %v", err)
		}
	}
}

func TestGitProvenanceArtifactTagsAndWorkerCommitResolution(t *testing.T) {
	e := setup(t)
	ctx := context.Background()

	// 1. Manual Git build starts without commit SHA; worker reports resolved SHA on event.
	in := gitInput("git-manual-no-sha")
	in.Branch = "feature/login"
	in.CommitSHA = ""
	b, err := e.service.CreateGitBuild(ctx, e.admin, "201", "301", in)
	if err != nil {
		t.Fatal(err)
	}
	d := claim(t, e)
	wantInitialTag := "feature-login-b" + b.ID
	if d.Tag != wantInitialTag {
		t.Fatalf("dispatch tag = %q, want %q", d.Tag, wantInitialTag)
	}

	resolvedSHA := "abcdef1234567890abcdef1234567890abcdef12"
	if _, err := e.service.ApplyEvent(ctx, e.worker, Event{AttemptID: d.AttemptID, Seq: 1, Kind: "ACCEPTED", JobUID: "job-git-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.service.ApplyEvent(ctx, e.worker, Event{AttemptID: d.AttemptID, Seq: 2, Kind: "SUCCEEDED", JobUID: "job-git-1", Digest: "sha256:" + strings.Repeat("c", 64), GitCommitSHA: resolvedSHA}); err != nil {
		t.Fatal(err)
	}
	got := get(t, e, b.ID)
	wantResolvedTag := "feature-login-abcdef1-b" + b.ID
	if got.GitCommitSHA != resolvedSHA || got.Artifact == nil || got.Artifact.Tag != wantResolvedTag {
		t.Fatalf("resolved git build = %+v, artifact = %+v, want tag %q", got, got.Artifact, wantResolvedTag)
	}
	// Conflicting commit SHA on a subsequent non-terminal event must be rejected.
	if _, err := e.service.ApplyEvent(ctx, e.worker, Event{AttemptID: d.AttemptID, Seq: 3, Kind: "RUNNING", JobUID: "job-git-1", GitCommitSHA: "0000000000000000000000000000000000000000"}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("expected conflict on mismatched commit SHA, got: %v", err)
	}
	if err := e.service.VerifyArtifact(ctx, b.ID, verifier(func(_ context.Context, req VerificationRequest) (VerificationResult, error) {
		if req.Tag != wantResolvedTag {
			t.Fatalf("verify tag = %q, want %q", req.Tag, wantResolvedTag)
		}
		return VerificationResult{Repository: req.Repository, Digest: req.Digest, Platform: req.Platform}, nil
	})); err != nil {
		t.Fatal(err)
	}
	var verified VerifiedArtifact
	if err := e.db.Transaction(func(tx *gorm.DB) error {
		var err error
		verified, err = e.service.VerifiedArtifact(tx, "201", "301", b.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if verified.Tag != wantResolvedTag || verified.GitBranch != "feature/login" || verified.GitCommitSHA != resolvedSHA {
		t.Fatalf("verified artifact = %+v", verified)
	}

	// 2. Snapshot build accepts optional Git provenance and rejects invalid SHA or worker SHA override.
	snapIn := input("snapshot-with-git")
	snapIn.GitBranch = "release/v1"
	snapIn.GitCommitSHA = "1234567abcdef0"
	sb, err := e.service.CreateBuild(ctx, e.admin, "201", "301", snapIn)
	if err != nil {
		t.Fatal(err)
	}
	sd := claim(t, e)
	if sd.Tag != "release-v1-1234567-b"+sb.ID {
		t.Fatalf("snapshot dispatch tag = %q", sd.Tag)
	}
	if _, err := e.service.ApplyEvent(ctx, e.worker, Event{AttemptID: sd.AttemptID, Seq: 1, Kind: "ACCEPTED", JobUID: "job-snap-1", GitCommitSHA: "fedcba98765432"}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("expected conflict setting git commit SHA on SNAPSHOT build, got %v", err)
	}
}

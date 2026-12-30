package transport

import (
	"context"
	"net/http"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/build"
	"github.com/yumme-dev/yumme/internal/domains/gitsource"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"go.uber.org/zap"
)

// GitSourceHandler adapts the per-application Git source configuration and
// manual Git build triggers onto the public ConnectRPC surface. Tokens are
// write-only: responses never carry the stored credential or webhook secret
// (the webhook secret is returned exactly once on creation/rotation).
type GitSourceHandler struct {
	Sources *gitsource.Service
	Builds  *build.Service
	Log     *zap.Logger
}

func NewGitSourceHandler(sources *gitsource.Service, builds *build.Service, log *zap.Logger, opts ...connect.HandlerOption) (string, http.Handler) {
	// ReadMaxBytes matches every other Connect handler: a request body past
	// 1 MiB is rejected before decoding instead of being buffered whole.
	return platformv1connect.NewGitSourceServiceHandler(&GitSourceHandler{Sources: sources, Builds: builds, Log: log}, append(opts, connect.WithReadMaxBytes(1<<20), connect.WithCodec(StrictJSONCodec{}), connect.WithInterceptors(ValidationInterceptor()))...)
}

func gitSourceMessage(v gitsource.GitSource) *platformv1.GitSource {
	return &platformv1.GitSource{
		WorkspaceId: v.WorkspaceID, ApplicationId: v.ApplicationID, RepoUrl: v.RepoURL, Branch: v.Branch,
		AuthType: v.AuthType, Username: v.Username, HasToken: v.HasToken,
		AutoDeploy: v.AutoDeploy, WebhookEnabled: v.WebhookEnabled, WebhookUrl: v.WebhookURL,
		LastCommitSha: v.LastCommitSHA, LastTriggeredAt: optionalTimestamp(v.LastTriggeredAt), UpdatedAt: timestamp(v.UpdatedAt),
	}
}

func (h *GitSourceHandler) GetGitSource(ctx context.Context, r *connect.Request[platformv1.GetGitSourceRequest]) (*connect.Response[platformv1.GetGitSourceResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, RPCError(h.Log, e)
	}
	v, e := h.Sources.Get(ctx, p, r.Msg.WorkspaceId, r.Msg.ApplicationId)
	if e != nil {
		return nil, RPCError(h.Log, e)
	}
	response := &platformv1.GetGitSourceResponse{}
	if v != nil {
		response.Source = gitSourceMessage(*v)
	}
	return connect.NewResponse(response), nil
}

func (h *GitSourceHandler) SaveGitSource(ctx context.Context, r *connect.Request[platformv1.SaveGitSourceRequest]) (*connect.Response[platformv1.SaveGitSourceResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, RPCError(h.Log, e)
	}
	v, secret, e := h.Sources.Save(ctx, p, r.Msg.WorkspaceId, r.Msg.ApplicationId, gitsource.SaveInput{
		RepoURL: r.Msg.RepoUrl, Branch: r.Msg.Branch, AuthType: r.Msg.AuthType, Username: r.Msg.Username,
		Token: r.Msg.Token, AutoDeploy: r.Msg.AutoDeploy, WebhookEnabled: r.Msg.WebhookEnabled,
	})
	if e != nil {
		return nil, RPCError(h.Log, e)
	}
	return connect.NewResponse(&platformv1.SaveGitSourceResponse{Source: gitSourceMessage(v), WebhookSecret: secret}), nil
}

func (h *GitSourceHandler) DeleteGitSource(ctx context.Context, r *connect.Request[platformv1.DeleteGitSourceRequest]) (*connect.Response[platformv1.DeleteGitSourceResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, RPCError(h.Log, e)
	}
	if e := h.Sources.Delete(ctx, p, r.Msg.WorkspaceId, r.Msg.ApplicationId); e != nil {
		return nil, RPCError(h.Log, e)
	}
	return connect.NewResponse(&platformv1.DeleteGitSourceResponse{}), nil
}

func (h *GitSourceHandler) RotateWebhookSecret(ctx context.Context, r *connect.Request[platformv1.RotateWebhookSecretRequest]) (*connect.Response[platformv1.RotateWebhookSecretResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, RPCError(h.Log, e)
	}
	v, secret, e := h.Sources.RotateWebhookSecret(ctx, p, r.Msg.WorkspaceId, r.Msg.ApplicationId)
	if e != nil {
		return nil, RPCError(h.Log, e)
	}
	return connect.NewResponse(&platformv1.RotateWebhookSecretResponse{Source: gitSourceMessage(v), WebhookSecret: secret}), nil
}

// TriggerGitBuild starts a build from the saved Git repository. The saved
// branch is used unless the request overrides it; the webhook trigger time is
// recorded on success so the UI can show the last pushed commit.
func (h *GitSourceHandler) TriggerGitBuild(ctx context.Context, r *connect.Request[platformv1.TriggerGitBuildRequest]) (*connect.Response[platformv1.TriggerGitBuildResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, RPCError(h.Log, e)
	}
	source, e := h.Sources.Get(ctx, p, r.Msg.WorkspaceId, r.Msg.ApplicationId)
	if e != nil {
		return nil, RPCError(h.Log, e)
	}
	if source == nil {
		return nil, RPCError(h.Log, authorization.ErrNotFound)
	}
	branch := r.Msg.Branch
	if branch != "" {
		if e := gitsource.ValidateBranch(branch); e != nil {
			return nil, RPCError(h.Log, e)
		}
	} else {
		branch = source.Branch
	}
	commit := r.Msg.CommitSha
	if e := gitsource.ValidateCommitSHA(commit); e != nil {
		return nil, RPCError(h.Log, e)
	}
	key := r.Msg.IdempotencyKey
	if key == "" {
		generated, e := security.NewToken("git")
		if e != nil {
			return nil, RPCError(h.Log, e)
		}
		key = generated
	}
	v, e := h.Builds.CreateGitBuild(ctx, p, r.Msg.WorkspaceId, r.Msg.ApplicationId, build.GitBuildInput{
		RepoURL: source.RepoURL, Branch: branch, CommitSHA: commit,
		AutoDeploy: r.Msg.AutoDeploy, RuntimeConfigRevision: r.Msg.RuntimeConfigRevision,
		ExpectedPolicyRevision: r.Msg.ExpectedPolicyRevision, IdempotencyKey: key,
		DisableCache: r.Msg.GetDisableCache(),
	})
	if e != nil {
		return nil, buildError(h.Log, e)
	}
	if commit != "" {
		if e := h.Sources.RecordTrigger(ctx, r.Msg.WorkspaceId, r.Msg.ApplicationId, commit); e != nil {
			return nil, RPCError(h.Log, e)
		}
	}
	return connect.NewResponse(&platformv1.TriggerGitBuildResponse{Build: buildMessage(v)}), nil
}

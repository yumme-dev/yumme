package transport

import (
	"context"
	"errors"
	"net/http"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgconn"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/identity"
	"github.com/yumme-dev/yumme/internal/domains/session"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

type IdentityHandler struct {
	Service             *identity.Service
	Sessions            *session.Manager
	Log                 *zap.Logger
	DisableSystemStatus bool
}

func NewIdentityHandler(service *identity.Service, sessions *session.Manager, log *zap.Logger, opts ...connect.HandlerOption) (string, http.Handler) {
	return NewIdentityHandlerWithSystemStatus(service, sessions, log, false, opts...)
}

func NewIdentityHandlerWithSystemStatus(service *identity.Service, sessions *session.Manager, log *zap.Logger, disableSystemStatus bool, opts ...connect.HandlerOption) (string, http.Handler) {
	h := &IdentityHandler{Service: service, Sessions: sessions, Log: log, DisableSystemStatus: disableSystemStatus}
	return platformv1connect.NewIdentityServiceHandler(h, append(opts, connect.WithCodec(StrictJSONCodec{}), connect.WithReadMaxBytes(128<<10), connect.WithInterceptors(ValidationInterceptor()))...)
}

func ValidationInterceptor() connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if message, ok := req.Any().(proto.Message); ok && hasUnknown(message.ProtoReflect()) {
				return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("请求包含不允许的字段"))
			}
			return next(ctx, req)
		}
	}
}
func hasUnknown(message protoreflect.Message) bool {
	if len(message.GetUnknown()) != 0 {
		return true
	}
	unknown := false
	message.Range(func(field protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		if field.IsMap() {
			if field.MapValue().Message() != nil {
				value.Map().Range(func(_ protoreflect.MapKey, v protoreflect.Value) bool {
					unknown = hasUnknown(v.Message())
					return !unknown
				})
			}
		} else if field.IsList() {
			if field.Message() != nil {
				list := value.List()
				for i := 0; i < list.Len(); i++ {
					if hasUnknown(list.Get(i).Message()) {
						unknown = true
						return false
					}
				}
			}
		} else if field.Message() != nil {
			unknown = hasUnknown(value.Message())
		}
		return !unknown
	})
	return unknown
}

func userMessage(value identity.UserView) *platformv1.User {
	return &platformv1.User{Id: value.ID, Username: value.Username, Status: value.Status, InstanceAdmin: value.InstanceAdmin, AuthVersion: value.AuthVersion, TotpEnabled: value.TOTPEnabled}
}
func timestamp(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339Nano)
}
func optionalTimestamp(value *time.Time) string {
	if value == nil {
		return ""
	}
	return timestamp(*value)
}
func tokenMessage(value identity.TokenView) *platformv1.AccessToken {
	return &platformv1.AccessToken{Id: value.ID, Name: value.Name, ExpiresAt: timestamp(value.ExpiresAt), CreatedAt: timestamp(value.CreatedAt), RevokedAt: optionalTimestamp(value.RevokedAt), LastUsedAt: optionalTimestamp(value.LastUsedAt), Scopes: value.Scopes}
}

func RPCError(log *zap.Logger, err error) error {
	if err == nil {
		return nil
	}
	var pgError *pgconn.PgError
	var scopeErr authorization.ScopeDeniedError
	switch {
	case errors.Is(err, authorization.ErrUnauthenticated):
		return connect.NewError(connect.CodeUnauthenticated, errors.New("账号、密码或登录凭证无效"))
	case errors.Is(err, identity.ErrCredentials), errors.Is(err, session.ErrMFAChallengeInvalid):
		// Like csrf_invalid, this marker distinguishes supplied credential failures from expired sessions.
		cause := error(errors.New("账号、密码或登录凭证无效"))
		if errors.Is(err, session.ErrMFAChallengeInvalid) {
			cause = session.ErrMFAChallengeInvalid
		}
		cErr := connect.NewError(connect.CodeUnauthenticated, cause)
		cErr.Meta().Set("X-Yumme-Error", "invalid_credentials")
		return cErr
	case errors.Is(err, identity.ErrTOTPDisabled):
		return connect.NewError(connect.CodeFailedPrecondition, identity.ErrTOTPDisabled)
	case errors.As(err, &scopeErr):
		return connect.NewError(connect.CodePermissionDenied, scopeErr)
	case errors.Is(err, authorization.ErrDenied):
		return connect.NewError(connect.CodePermissionDenied, authorization.ErrDenied)
	case errors.Is(err, authorization.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, authorization.ErrNotFound)
	case errors.Is(err, authorization.ErrConflict):
		return connect.NewError(connect.CodeAborted, err)
	case errors.Is(err, authorization.ErrInvalid), errors.Is(err, security.ErrPassword):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, session.ErrRateLimited):
		return connect.NewError(connect.CodeResourceExhausted, session.ErrRateLimited)
	case errors.Is(err, session.ErrUnavailable):
		return connect.NewError(connect.CodeUnavailable, session.ErrUnavailable)
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, context.Canceled)
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, context.DeadlineExceeded)
	case errors.As(err, &pgError):
		// PostgreSQL detail可能带用户输入或敏感值，不返回或记录其原始文本。
		if pgError.Code == "23505" {
			return connect.NewError(connect.CodeAlreadyExists, errors.New("名称或记录已存在"))
		}
		if pgError.Code == "23514" || pgError.Code == "22P02" || pgError.Code == "22003" {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("输入不满足资源归属或格式要求"))
		}
		if log != nil {
			log.Error("数据库操作失败", zap.String("sqlstate", pgError.Code))
		}
	default:
		if log != nil {
			log.Error("产品接口内部操作失败", zap.String("type", "internal"))
		}
	}
	return connect.NewError(connect.CodeInternal, errors.New("控制面内部错误，请提供响应头 X-Trace-Id 中的追踪标识联系管理员"))
}

func (h *IdentityHandler) GetSession(ctx context.Context, _ *connect.Request[platformv1.GetSessionRequest]) (*connect.Response[platformv1.GetSessionResponse], error) {
	response := &platformv1.GetSessionResponse{CsrfToken: session.CSRFToken(ctx)}
	p, err := authorization.FromContext(ctx)
	if errors.Is(err, authorization.ErrUnauthenticated) {
		return connect.NewResponse(response), nil
	}
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	user, err := h.Service.Current(ctx, p)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	response.SystemStatusDisabled = h.DisableSystemStatus
	response.User = userMessage(user)
	return connect.NewResponse(response), nil
}
func (h *IdentityHandler) Login(ctx context.Context, req *connect.Request[platformv1.LoginRequest]) (*connect.Response[platformv1.LoginResponse], error) {
	if err := h.Sessions.AllowLogin(ctx, req.Msg.Username); err != nil {
		return nil, RPCError(h.Log, err)
	}
	user, p, mfaRequired, err := h.Service.VerifyCredentials(ctx, req.Msg.Username, req.Msg.Password)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	// Multi-factor accounts must not receive a session cookie here: the
	// second factor completes through VerifyLoginTOTP with the opaque challenge.
	if mfaRequired {
		challenge, err := h.Sessions.IssueMFAChallenge(ctx, user.ID, p.AuthVersion)
		if err != nil {
			return nil, RPCError(h.Log, err)
		}
		return connect.NewResponse(&platformv1.LoginResponse{MfaRequired: true, ChallengeToken: challenge}), nil
	}
	if err := h.Sessions.Establish(ctx, p); err != nil {
		return nil, RPCError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.LoginResponse{User: userMessage(user)}), nil
}
func (h *IdentityHandler) Logout(ctx context.Context, _ *connect.Request[platformv1.LogoutRequest]) (*connect.Response[platformv1.LogoutResponse], error) {
	if err := h.Sessions.Logout(ctx); err != nil {
		return nil, RPCError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.LogoutResponse{}), nil
}
func (h *IdentityHandler) ChangePassword(ctx context.Context, req *connect.Request[platformv1.ChangePasswordRequest]) (*connect.Response[platformv1.ChangePasswordResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	if err := h.Service.ChangePassword(ctx, p, req.Msg.OldPassword, req.Msg.NewPassword); err != nil {
		return nil, RPCError(h.Log, err)
	}
	if err := h.Sessions.Logout(ctx); err != nil {
		return nil, RPCError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.ChangePasswordResponse{}), nil
}

// CompletePasswordReset accepts both unified one-time token purposes:
// USER_ACTIVATE for newly provisioned accounts and PASSWORD_RESET for
// resets; the identity domain resolves the purpose from the token row.
func (h *IdentityHandler) CompletePasswordReset(ctx context.Context, req *connect.Request[platformv1.CompletePasswordResetRequest]) (*connect.Response[platformv1.CompletePasswordResetResponse], error) {
	if err := h.Sessions.AllowLogin(ctx, "one-time-token:"+security.Digest(req.Msg.Token)); err != nil {
		return nil, RPCError(h.Log, err)
	}
	if err := h.Service.CompletePasswordReset(ctx, req.Msg.Token, req.Msg.NewPassword); err != nil {
		return nil, RPCError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.CompletePasswordResetResponse{}), nil
}
func (h *IdentityHandler) ListAccessTokens(ctx context.Context, _ *connect.Request[platformv1.ListAccessTokensRequest]) (*connect.Response[platformv1.ListAccessTokensResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	values, err := h.Service.ListTokens(ctx, p)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	response := &platformv1.ListAccessTokensResponse{}
	for _, value := range values {
		response.Tokens = append(response.Tokens, tokenMessage(value))
	}
	return connect.NewResponse(response), nil
}
func (h *IdentityHandler) CreateAccessToken(ctx context.Context, req *connect.Request[platformv1.CreateAccessTokenRequest]) (*connect.Response[platformv1.CreateAccessTokenResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	var expires time.Time
	if req.Msg.ExpiresAt != "" {
		expires, err = time.Parse(time.RFC3339, req.Msg.ExpiresAt)
		if err != nil {
			return nil, RPCError(h.Log, authorization.ErrInvalid)
		}
	}
	value, err := h.Service.CreateToken(ctx, p, identity.CreateTokenInput{Scopes: req.Msg.Scopes, Name: req.Msg.Name, ExpiresAt: expires})
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.CreateAccessTokenResponse{Token: tokenMessage(value.Token), Plaintext: value.Plaintext}), nil
}
func (h *IdentityHandler) RevokeAccessToken(ctx context.Context, req *connect.Request[platformv1.RevokeAccessTokenRequest]) (*connect.Response[platformv1.RevokeAccessTokenResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	if err := h.Service.RevokeToken(ctx, p, req.Msg.TokenId); err != nil {
		return nil, RPCError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.RevokeAccessTokenResponse{}), nil
}
func (h *IdentityHandler) ListUsers(ctx context.Context, _ *connect.Request[platformv1.ListUsersRequest]) (*connect.Response[platformv1.ListUsersResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	values, err := h.Service.ListUsers(ctx, p)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	response := &platformv1.ListUsersResponse{}
	for _, value := range values {
		response.Users = append(response.Users, userMessage(value))
	}
	return connect.NewResponse(response), nil
}

// CreateUser provisions an account without a password and returns the
// one-time activation token exactly once; the invitee completes activation
// via CompletePasswordReset before the token expires.
func (h *IdentityHandler) CreateUser(ctx context.Context, req *connect.Request[platformv1.CreateUserRequest]) (*connect.Response[platformv1.CreateUserResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	value, err := h.Service.CreateUser(ctx, p, req.Msg.Username, req.Msg.InstanceAdmin)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.CreateUserResponse{User: userMessage(value.User), ActivationToken: value.ActivationToken, ExpiresAt: timestamp(value.ExpiresAt)}), nil
}
func (h *IdentityHandler) SetUserStatus(ctx context.Context, req *connect.Request[platformv1.SetUserStatusRequest]) (*connect.Response[platformv1.SetUserStatusResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	if err := h.Service.SetUserStatus(ctx, p, req.Msg.UserId, req.Msg.Status); err != nil {
		return nil, RPCError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.SetUserStatusResponse{}), nil
}
func (h *IdentityHandler) SetUserInstanceAdmin(ctx context.Context, req *connect.Request[platformv1.SetUserInstanceAdminRequest]) (*connect.Response[platformv1.SetUserInstanceAdminResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	if err := h.Service.SetUserInstanceAdmin(ctx, p, req.Msg.UserId, req.Msg.InstanceAdmin); err != nil {
		return nil, RPCError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.SetUserInstanceAdminResponse{}), nil
}
func (h *IdentityHandler) CreatePasswordReset(ctx context.Context, req *connect.Request[platformv1.CreatePasswordResetRequest]) (*connect.Response[platformv1.CreatePasswordResetResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	plain, err := h.Service.CreatePasswordReset(ctx, p, req.Msg.UserId)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.CreatePasswordResetResponse{Token: plain}), nil
}

// VerifyLoginTOTP completes the second login factor: the challenge token is
// peeked (not consumed) while the TOTP code is verified against the database;
// a wrong code burns one attempt (bounded), a valid code must then win the
// atomic consume race before a session is established.
func (h *IdentityHandler) VerifyLoginTOTP(ctx context.Context, req *connect.Request[platformv1.VerifyLoginTOTPRequest]) (*connect.Response[platformv1.VerifyLoginTOTPResponse], error) {
	if err := h.Sessions.RejectBearer(ctx); err != nil {
		return nil, RPCError(h.Log, err)
	}
	if err := h.Sessions.AllowLogin(ctx, "mfa:"+security.Digest(req.Msg.ChallengeToken)); err != nil {
		return nil, RPCError(h.Log, err)
	}
	userID, authVersion, err := h.Sessions.PeekMFAChallenge(ctx, req.Msg.ChallengeToken)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	user, p, err := h.Service.VerifyLoginTOTPWithConsume(ctx, userID, authVersion, req.Msg.Code, func(ctx context.Context) error {
		_, _, err := h.Sessions.ConsumeMFAChallenge(ctx, req.Msg.ChallengeToken)
		return err
	})
	if err != nil {
		if errors.Is(err, identity.ErrCredentials) {
			// Best effort: losing the Redis failure record must not shadow the
			// credentials error the caller needs to see.
			if _, failErr := h.Sessions.FailMFAChallenge(ctx, req.Msg.ChallengeToken); failErr != nil && h.Log != nil {
				h.Log.Warn("记录二次验证失败次数失败", zap.Error(failErr))
			}
		}
		return nil, RPCError(h.Log, err)
	}
	if err := h.Sessions.Establish(ctx, p); err != nil {
		return nil, RPCError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.VerifyLoginTOTPResponse{User: userMessage(user)}), nil
}

// requireSessionPrincipal resolves the browser-session principal and rejects
// Bearer credentials before any TOTP self-service mutation runs.
func (h *IdentityHandler) requireSessionPrincipal(ctx context.Context) (authorization.Principal, error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return authorization.Principal{}, err
	}
	if err := h.Sessions.RejectBearer(ctx); err != nil {
		return authorization.Principal{}, err
	}
	return p, nil
}

func (h *IdentityHandler) BeginTOTPSetup(ctx context.Context, _ *connect.Request[platformv1.BeginTOTPSetupRequest]) (*connect.Response[platformv1.BeginTOTPSetupResponse], error) {
	p, err := h.requireSessionPrincipal(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	setup, err := h.Service.BeginTOTPSetup(ctx, p, "Yumme")
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.BeginTOTPSetupResponse{Secret: setup.Secret, OtpauthUrl: setup.OTPAuthURL, ExpiresAt: timestamp(setup.ExpiresAt)}), nil
}
func (h *IdentityHandler) ConfirmTOTPSetup(ctx context.Context, req *connect.Request[platformv1.ConfirmTOTPSetupRequest]) (*connect.Response[platformv1.ConfirmTOTPSetupResponse], error) {
	p, err := h.requireSessionPrincipal(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	user, err := h.Service.ConfirmTOTPSetup(ctx, p, req.Msg.Code)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.ConfirmTOTPSetupResponse{User: userMessage(user)}), nil
}

// DisableTOTP re-establishes the caller's current browser session with the
// refreshed principal (new auth_version) so this tab stays signed in while
// every other device and token is revoked by the version bump.
func (h *IdentityHandler) DisableTOTP(ctx context.Context, req *connect.Request[platformv1.DisableTOTPRequest]) (*connect.Response[platformv1.DisableTOTPResponse], error) {
	p, err := h.requireSessionPrincipal(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	user, refreshed, err := h.Service.DisableTOTP(ctx, p, req.Msg.Password)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	if err := h.Sessions.Establish(ctx, refreshed); err != nil {
		return nil, RPCError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.DisableTOTPResponse{User: userMessage(user)}), nil
}
func (h *IdentityHandler) ResetUserTOTP(ctx context.Context, req *connect.Request[platformv1.ResetUserTOTPRequest]) (*connect.Response[platformv1.ResetUserTOTPResponse], error) {
	p, err := h.requireSessionPrincipal(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	user, err := h.Service.ResetUserTOTP(ctx, p, req.Msg.UserId, req.Msg.Password)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.ResetUserTOTPResponse{User: userMessage(user)}), nil
}

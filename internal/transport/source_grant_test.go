package transport

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/source"
	"github.com/yumme-dev/yumme/internal/lib/security"
)

type fakeGrantOpener struct {
	err  error
	data string
}

func (f fakeGrantOpener) OpenBuildGrant(context.Context, *security.SecretBox, string) (io.ReadCloser, source.BuildGrant, error) {
	if f.err != nil {
		return nil, source.BuildGrant{}, f.err
	}
	return io.NopCloser(strings.NewReader(f.data)), source.BuildGrant{Size: int64(len(f.data)), SHA256: "digest"}, nil
}

// grantResponse records the response and accepts the write deadline the
// handler sets (httptest.ResponseRecorder does not support it; the handler
// would treat that as a transfer service outage).
type grantResponse struct {
	*httptest.ResponseRecorder
}

func (grantResponse) SetWriteDeadline(time.Time) error { return nil }

func requestBuildGrant(t *testing.T, opener buildGrantOpener, path, authorization string) grantResponse {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, path, nil)
	if authorization != "" {
		request.Header.Set("Authorization", authorization)
	}
	recorder := grantResponse{httptest.NewRecorder()}
	NewBuildGrantHandler(opener, nil).ServeHTTP(recorder, request)
	return recorder
}

// Source archives live on network storage: storage failures must stay
// distinct from authorization failures so builds get an actionable cause
// instead of misleading "invalid grant" triage; authorization failures keep
// returning 401 without leaking reasons.
func TestBuildGrantHandlerSeparatesStorageFailureFromAuthorizationFailure(t *testing.T) {
	for _, test := range []struct {
		name   string
		err    error
		status int
	}{
		{"存储不可用", source.ErrUnavailable, http.StatusServiceUnavailable},
		{"授权无效", authorization.ErrUnauthenticated, http.StatusUnauthorized},
		{"授权记录不存在", authorization.ErrNotFound, http.StatusUnauthorized},
		{"客户端已取消", context.Canceled, http.StatusUnauthorized},
	} {
		t.Run(test.name, func(t *testing.T) {
			recorder := requestBuildGrant(t, fakeGrantOpener{err: test.err}, BuildSourceGrantDownloadPath, "Bearer token")
			if recorder.Code != test.status {
				t.Fatalf("状态码=%d，期待 %d", recorder.Code, test.status)
			}
			if strings.Contains(recorder.Body.String(), test.err.Error()) && !errors.Is(test.err, source.ErrUnavailable) {
				t.Fatalf("响应不得带出内部错误文本: %q", recorder.Body.String())
			}
		})
	}
	ok := requestBuildGrant(t, fakeGrantOpener{data: "archive-bytes"}, BuildSourceGrantDownloadPath, "Bearer token")
	if ok.Code != http.StatusOK || ok.Body.String() != "archive-bytes" || ok.Header().Get("X-Source-SHA256") != "digest" {
		t.Fatalf("正常下载=%d %q", ok.Code, ok.Body.String())
	}
}

// The stateless grant download only accepts exactly one Bearer header on the
// shared URL contract path; query strings, Range and missing tokens fail
// closed with 401.
func TestBuildGrantHandlerRejectsMalformedRequests(t *testing.T) {
	t.Run("范围请求", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodGet, BuildSourceGrantDownloadPath, nil)
		request.Header.Set("Authorization", "Bearer token")
		request.Header.Set("Range", "bytes=0-99")
		recorder := grantResponse{httptest.NewRecorder()}
		NewBuildGrantHandler(fakeGrantOpener{data: "archive-bytes"}, nil).ServeHTTP(recorder, request)
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("状态码=%d，期待 401", recorder.Code)
		}
	})
	for _, test := range []struct {
		name          string
		path          string
		authorization string
	}{
		{"缺少令牌", BuildSourceGrantDownloadPath, ""},
		{"携带查询串", BuildSourceGrantDownloadPath + "?x=1", "Bearer token"},
		{"非Bearer凭证", BuildSourceGrantDownloadPath, "Basic token"},
	} {
		t.Run(test.name, func(t *testing.T) {
			recorder := requestBuildGrant(t, fakeGrantOpener{}, test.path, test.authorization)
			if recorder.Code != http.StatusUnauthorized && recorder.Code != http.StatusBadRequest {
				t.Fatalf("状态码=%d，期待 401", recorder.Code)
			}
		})
	}
	nonGet := httptest.NewRequest(http.MethodPost, BuildSourceGrantDownloadPath, nil)
	recorder := grantResponse{httptest.NewRecorder()}
	NewBuildGrantHandler(fakeGrantOpener{}, nil).ServeHTTP(recorder, nonGet)
	if recorder.Code != http.StatusMethodNotAllowed {
		t.Fatalf("非GET=%d，期待 405", recorder.Code)
	}
	if BuildSourceGrantDownloadPath != "/transfer/source-grants/download" {
		t.Fatalf("共享URL契约变更需同步w10b/w10e: %q", BuildSourceGrantDownloadPath)
	}
}

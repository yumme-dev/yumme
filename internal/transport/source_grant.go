package transport

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/source"
	"github.com/yumme-dev/yumme/internal/lib/security"
)

// buildGrantOpener is the minimal capability the download handler needs;
// *source.Service implements it and tests can substitute a fake.
type buildGrantOpener interface {
	OpenBuildGrant(ctx context.Context, box *security.SecretBox, token string) (io.ReadCloser, source.BuildGrant, error)
}

// BuildSourceGrantDownloadPath is the mount point controlplane wiring must
// use for the stateless build source grant download (shared URL contract);
// register it as method-prefixed "GET " + path on a Go 1.22+ ServeMux.
const BuildSourceGrantDownloadPath = "/transfer/source-grants/download"

// BuildGrantHandler serves stateless build source grant downloads on the same
// HTTPS site as the transfer entry. It reads only the Bearer token in the
// Authorization header — no browser session, no query string, no Range — and
// never leaks task or host paths. Tokens are HMAC-signed by the instance
// SecretBox; validity of the underlying build/attempt/node facts is re-checked
// at download time inside source.Service.OpenBuildGrant.
type BuildGrantHandler struct {
	service buildGrantOpener
	box     *security.SecretBox
}

func NewBuildGrantHandler(service buildGrantOpener, box *security.SecretBox) *BuildGrantHandler {
	return &BuildGrantHandler{service: service, box: box}
}

func (h *BuildGrantHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	auth := r.Header.Values("Authorization")
	if len(auth) != 1 || !strings.HasPrefix(auth[0], "Bearer ") || r.URL.RawQuery != "" || r.URL.ForceQuery || r.Header.Get("Range") != "" {
		http.Error(w, "源码授权无效", http.StatusUnauthorized)
		return
	}
	reader, grant, err := h.service.OpenBuildGrant(r.Context(), h.box, strings.TrimPrefix(auth[0], "Bearer "))
	if err != nil {
		// Source archives live on network storage: storage failures must stay
		// distinct from authorization failures, so 503 marks a temporary
		// outage instead of misleading builds into "invalid grant" triage;
		// invalid, expired and revoked grants all return 401 without reason.
		if errors.Is(err, source.ErrUnavailable) {
			http.Error(w, "源码存储不可用", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "源码授权无效或不可用", http.StatusUnauthorized)
		return
	}
	defer reader.Close()
	if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(10 * time.Minute)); err != nil {
		http.Error(w, "传输服务不可用", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Length", strconv.FormatInt(grant.Size, 10))
	w.Header().Set("X-Source-SHA256", grant.SHA256)
	_, _ = io.CopyN(w, reader, grant.Size)
}

package transport

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/backup"
	"github.com/yumme-dev/yumme/internal/lib/catalog"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"go.uber.org/zap"
)

// Backup grant routes serve worker dump/restore payloads under short-lived
// HMAC/AEAD transfer grants. The paths must stay identical to the dispatch's
// TransferPath, so the worker needs no per-instance configuration beyond the
// public base URL already embedded in transfer_url.
const (
	BackupGrantUploadPath   = "/transfer/backup-grants/upload"
	BackupGrantDownloadPath = "/transfer/backup-grants/download"
)

// BackupGrantHandler 用自校验 Bearer 令牌承载 worker 与对象存储之间的备份
// 负载传输：无浏览器会话、无查询串、无 Range，令牌在领域服务内重新校验
// 记录状态与坐标。上传流式写入对象存储并钉住大小与 SHA-256，下载流式回放。
type BackupGrantHandler struct {
	service *backup.Service
}

func NewBackupGrantHandler(service *backup.Service) *BackupGrantHandler {
	return &BackupGrantHandler{service: service}
}

func (h *BackupGrantHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	switch {
	case r.Method == http.MethodPut && r.URL.Path == BackupGrantUploadPath:
		h.upload(w, r)
	case r.Method == http.MethodGet && r.URL.Path == BackupGrantDownloadPath:
		h.download(w, r)
	default:
		w.Header().Set("Allow", "PUT "+BackupGrantUploadPath+", GET "+BackupGrantDownloadPath)
		http.Error(w, "备份传输路由不匹配", http.StatusMethodNotAllowed)
	}
}

// backupGrantToken 读取唯一的 Bearer 凭证：出现查询串、Range 或非 Bearer
// 授权一律拒绝，避免令牌经 URL 或缓存键泄漏。
func backupGrantToken(r *http.Request) (string, bool) {
	auth := r.Header.Values("Authorization")
	if len(auth) != 1 || !strings.HasPrefix(auth[0], "Bearer ") || r.URL.RawQuery != "" || r.URL.ForceQuery || r.Header.Get("Range") != "" {
		return "", false
	}
	token := strings.TrimPrefix(auth[0], "Bearer ")
	return token, token != ""
}

func (h *BackupGrantHandler) upload(w http.ResponseWriter, r *http.Request) {
	token, ok := backupGrantToken(r)
	if !ok {
		http.Error(w, "备份传输授权无效", http.StatusUnauthorized)
		return
	}
	deadline := time.Now().Add(backupDeadline)
	controller := http.NewResponseController(w)
	if err := controller.SetReadDeadline(deadline); err != nil {
		http.Error(w, "备份传输服务不可用", http.StatusServiceUnavailable)
		return
	}
	if err := controller.SetWriteDeadline(deadline); err != nil {
		http.Error(w, "备份传输服务不可用", http.StatusServiceUnavailable)
		return
	}
	defer r.Body.Close()
	r.Body = http.MaxBytesReader(w, r.Body, backup.MaxBackupUploadBytes)
	result, err := h.service.UploadTransfer(r.Context(), token, r.Body)
	if err != nil {
		writeBackupGrantError(w, err)
		return
	}
	body, err := json.Marshal(backupUploadResult{SizeBytes: result.SizeBytes, SHA256: result.SHA256})
	if err != nil {
		http.Error(w, "备份传输服务不可用", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// backupUploadResult is the exact upload receipt the worker compares against
// its local digest before reporting success.
type backupUploadResult struct {
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
}

func (h *BackupGrantHandler) download(w http.ResponseWriter, r *http.Request) {
	token, ok := backupGrantToken(r)
	if !ok {
		http.Error(w, "备份传输授权无效", http.StatusUnauthorized)
		return
	}
	controller := http.NewResponseController(w)
	if err := controller.SetWriteDeadline(time.Now().Add(backupDeadline)); err != nil {
		http.Error(w, "备份传输服务不可用", http.StatusServiceUnavailable)
		return
	}
	reader, view, err := h.service.OpenDownloadTransfer(r.Context(), token)
	if err != nil {
		writeBackupGrantError(w, err)
		return
	}
	defer reader.Close()
	// Pre-read the first chunk before committing to HTTP 200: a corrupt
	// header, wrong key or small corrupt archive surfaces here and fails as a
	// clean 500 instead of a 200 followed by a broken body.
	first, readErr := readFirstChunk(reader)
	if readErr != nil {
		http.Error(w, "备份负载校验失败", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Backup-SHA256", view.SHA256)
	w.Header().Set("Content-Length", strconv.FormatInt(view.SizeBytes, 10))
	w.WriteHeader(http.StatusOK)
	streamBackupBody(w, reader, first)
}

// readFirstChunk consumes up to one chunk (64 KiB) of the verified backup
// stream before any HTTP header is written. io.EOF / io.ErrUnexpectedEOF mean
// the archive simply ended inside the first chunk (including a 0-byte
// archive) and are clean; any other error is a verification failure.
func readFirstChunk(reader io.Reader) ([]byte, error) {
	first := make([]byte, security.StreamChunkSize)
	n, err := io.ReadFull(reader, first)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, err
	}
	return first[:n], nil
}

// streamBackupBody writes the pre-verified first chunk and copies the rest.
// A mid-stream verification failure (truncation, trailing bytes, AEAD or
// digest mismatch) panics with http.ErrAbortHandler so the server aborts the
// connection: the client observes a broken transfer, never a complete 200
// response over corrupted bytes.
func streamBackupBody(w http.ResponseWriter, reader io.Reader, first []byte) {
	if len(first) > 0 {
		if _, err := w.Write(first); err != nil {
			panic(http.ErrAbortHandler)
		}
	}
	if _, err := io.Copy(w, reader); err != nil {
		panic(http.ErrAbortHandler)
	}
}

func writeBackupGrantError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, authorization.ErrInvalid), errors.Is(err, authorization.ErrUnauthenticated):
		// 无效、过期或被篡改的授权统一按 401 返回且不区分原因，避免给
		// 持有旧令牌的调用方任何可枚举信息。
		http.Error(w, "备份传输授权无效", http.StatusUnauthorized)
	case errors.Is(err, authorization.ErrNotFound):
		http.Error(w, "备份记录不存在", http.StatusNotFound)
	case errors.Is(err, backup.ErrUnavailable):
		http.Error(w, "对象存储不可用", http.StatusServiceUnavailable)
	default:
		http.Error(w, "备份传输服务暂不可用", http.StatusInternalServerError)
	}
}

// backupFileExtension 与领域内对象键扩展名保持一致，浏览器下载保持可识别
// 的文件名；未知引擎回退 bin。
func backupFileExtension(engine string) string {
	switch engine {
	case catalog.BackupEnginePostgres:
		return "dump"
	case catalog.BackupEngineMySQL:
		return "sql.gz"
	case catalog.BackupEngineRedis:
		return "redis.gz"
	default:
		return "bin"
	}
}

// UserBackupDownloadHandler serves successful backups through TransferMiddleware.
// The domain service checks runtime:read and deployment ownership for each request.
func UserBackupDownloadHandler(service *backup.Service, log *zap.Logger) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /transfer/w/{workspace}/apps/{application}/deployments/{deployment}/backups/{backup}", func(w http.ResponseWriter, r *http.Request) {
		p, err := authorization.FromContext(r.Context())
		if err != nil {
			writeUserBackupError(w, log, err)
			return
		}
		controller := http.NewResponseController(w)
		if err := controller.SetWriteDeadline(time.Now().Add(backupDeadline)); err != nil {
			writeUserBackupError(w, log, backup.ErrUnavailable)
			return
		}
		reader, view, err := service.OpenUserDownload(r.Context(), p, r.PathValue("workspace"), r.PathValue("application"), r.PathValue("deployment"), r.PathValue("backup"))
		if err != nil {
			writeUserBackupError(w, log, err)
			return
		}
		defer reader.Close()
		// Same first-chunk gate as the grant route: verification failures
		// return a clean 500 before any 200 header is sent.
		first, readErr := readFirstChunk(reader)
		if readErr != nil {
			writeUserBackupError(w, log, readErr)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="backup-%s.%s"`, view.ID, backupFileExtension(view.Engine)))
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Backup-SHA256", view.SHA256)
		w.Header().Set("Content-Length", strconv.FormatInt(view.SizeBytes, 10))
		w.WriteHeader(http.StatusOK)
		streamBackupBody(w, reader, first)
	})
	return mux
}

// writeUserBackupError 把备份域错误按 /transfer 语义映射为 HTTP 状态码，
// 掩盖规则与源码下载一致：无权访问统一按 not_found 掩盖存在性。
func writeUserBackupError(w http.ResponseWriter, log *zap.Logger, err error) {
	rpc := BackupError(log, err)
	code := connect.CodeOf(rpc)
	status := http.StatusInternalServerError
	switch code {
	case connect.CodeUnauthenticated:
		status = http.StatusUnauthorized
	case connect.CodePermissionDenied:
		if errors.Is(err, authorization.ErrScopeDenied) {
			status = http.StatusForbidden
		} else {
			status = http.StatusNotFound
		}
	case connect.CodeNotFound:
		status = http.StatusNotFound
	case connect.CodeInvalidArgument:
		status = http.StatusBadRequest
	case connect.CodeFailedPrecondition, connect.CodeAborted:
		status = http.StatusConflict
	case connect.CodeUnavailable:
		status = http.StatusServiceUnavailable
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, rpc.Error(), status)
}

package transport

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/backup"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/security"
)

func httptestNewServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server
}

func authorizationContext(p authorization.Principal) context.Context {
	return authorization.WithPrincipal(context.Background(), p)
}

// principalUserServer injects the principal server-side: a client-side
// request context never reaches the server handler.
func principalUserServer(t *testing.T, env backupTestEnv, p authorization.Principal) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env.userHandle.ServeHTTP(w, r.WithContext(authorization.WithPrincipal(r.Context(), p)))
	}))
	t.Cleanup(server.Close)
	return server
}

func corruptTime() time.Time { return time.Now() }

// backupObjectKey reads the object key the proto contract never exposes.
func backupObjectKey(t *testing.T, env backupTestEnv, id string) string {
	t.Helper()
	var row struct {
		ObjectKey string
	}
	if err := env.db.Table("database_backups").Select("object_key").Where("id = ?", id).Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row.ObjectKey
}

// succeedEncryptedBackup walks the full public flow with encryption enabled:
// 受理（显式加密）→ 领取 → 上传路由流式写入（服务端加密）→ 完成回执。
func succeedEncryptedBackup(t *testing.T, env backupTestEnv, payload []byte) *platformv1.BackupRecord {
	t.Helper()
	ctx := context.Background()
	encrypt := true
	queued, err := env.client.CreateBackup(ctx, connect.NewRequest(&platformv1.CreateBackupRequest{
		WorkspaceId: "201", ApplicationId: "301",
		DeploymentId:   testkit.DeploymentID(t, env.db, "301", "", "default"),
		EncryptBackups: &encrypt,
	}))
	if err != nil || queued.Msg.Backup.State != backup.StateQueued {
		t.Fatalf("受理加密备份: %v %+v", err, queued.Msg.GetBackup())
	}
	dispatches, err := env.service.ClaimPending(ctx, env.cluster.ID, 4)
	if err != nil || len(dispatches) != 1 {
		t.Fatalf("领取加密备份: %v %+v", err, dispatches)
	}
	uploadThroughGrantHandler(t, env, dispatches[0].TransferToken, payload)
	if err := env.service.CompleteTask(ctx, env.cluster.ID, backup.TaskCompletion{RecordID: dispatches[0].RecordID, Action: backup.ActionBackup, OK: true}); err != nil {
		t.Fatalf("完成加密备份: %v", err)
	}
	listed, err := env.client.ListBackups(ctx, connect.NewRequest(&platformv1.ListBackupsRequest{
		WorkspaceId: "201", ApplicationId: "301",
		DeploymentId: testkit.DeploymentID(t, env.db, "301", "", "default"),
	}))
	if err != nil || len(listed.Msg.Backups) != 1 {
		t.Fatalf("备份列表: %v %+v", err, listed.Msg.GetBackups())
	}
	record := listed.Msg.Backups[0]
	if !record.GetIsEncrypted() || record.GetEncryptionVersion() != security.StreamAEADVersionV1 || record.GetCiphertextSizeBytes() <= 0 {
		t.Fatalf("加密元数据不完整: %+v", record)
	}
	return record
}

func TestEncryptedBackupDownloadRoundTrip(t *testing.T) {
	env := backupTestSetup(t)
	ctx := context.Background()
	payload := bytes.Repeat([]byte("encrypted-payload!"), 6000) // multi-chunk
	record := succeedEncryptedBackup(t, env, payload)

	// The stored object is ciphertext: it never equals the plaintext.
	objectKey := backupObjectKey(t, env, record.Id)
	stored, ok := env.memory.Data(objectKey)
	if !ok || bytes.Equal(stored, payload) || int64(len(stored)) != record.CiphertextSizeBytes {
		t.Fatalf("存储对象与密文元数据不匹配 ok=%v stored=%d cipher=%d", ok, len(stored), record.CiphertextSizeBytes)
	}

	// 恢复下载走授权路由：解密 + 校验后逐字节一致。
	restore, err := env.client.CreateRestore(ctx, connect.NewRequest(&platformv1.CreateRestoreRequest{
		WorkspaceId: "201", ApplicationId: "301",
		DeploymentId: testkit.DeploymentID(t, env.db, "301", "", "default"),
		BackupId:     record.Id, Confirmation: "one",
	}))
	if err != nil || restore.Msg.Restore.State != backup.StateQueued {
		t.Fatalf("受理恢复: %v %+v", err, restore.Msg.GetRestore())
	}
	restoreDispatches, err := env.service.ClaimPending(ctx, env.cluster.ID, 4)
	if err != nil || len(restoreDispatches) != 1 {
		t.Fatalf("领取恢复: %v %+v", err, restoreDispatches)
	}
	grants := httptestNewServer(t, NewBackupGrantHandler(env.service))
	downloadRequest, err := http.NewRequest(http.MethodGet, grants.URL+BackupGrantDownloadPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	downloadRequest.Header.Set("Authorization", "Bearer "+restoreDispatches[0].TransferToken)
	response, err := grants.Client().Do(downloadRequest)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("授权下载: %d %v", response.StatusCode, err)
	}
	if !bytes.Equal(body, payload) {
		t.Fatalf("解密负载不匹配: %d", len(body))
	}
	if response.Header.Get("Content-Length") != "108000" || response.Header.Get("X-Backup-SHA256") == "" {
		t.Fatalf("下载头不完整: %+v", response.Header)
	}
	if err := env.service.CompleteTask(ctx, env.cluster.ID, backup.TaskCompletion{RecordID: restoreDispatches[0].RecordID, Action: backup.ActionRestore, OK: true}); err != nil {
		t.Fatal(err)
	}

	// 用户下载同样解密校验（principal 必须在服务端注入）。
	userServer := principalUserServer(t, env, env.root)
	userRequest, _ := http.NewRequest(http.MethodGet, userServer.URL+"/transfer/w/201/apps/301/deployments/"+testkit.DeploymentID(t, env.db, "301", "", "default")+"/backups/"+record.Id, nil)
	userResponse, err := userServer.Client().Do(userRequest)
	if err != nil {
		t.Fatal(err)
	}
	userBody, err := io.ReadAll(userResponse.Body)
	_ = userResponse.Body.Close()
	if err != nil || userResponse.StatusCode != http.StatusOK {
		t.Fatalf("用户下载: %d %v", userResponse.StatusCode, err)
	}
	if !bytes.Equal(userBody, payload) {
		t.Fatalf("用户下载负载不匹配: %d", len(userBody))
	}
}

func TestDownloadCorruptArchiveFailsCleanly(t *testing.T) {
	env := backupTestSetup(t)
	ctx := context.Background()
	payload := []byte("small-corrupt-archive") // < 64 KiB
	record := succeedEncryptedBackup(t, env, payload)

	// Flip one bit: the archive fails verification on the very first chunk.
	objectKey := backupObjectKey(t, env, record.Id)
	stored, ok := env.memory.Data(objectKey)
	if !ok {
		t.Fatal("对象缺失")
	}
	corrupt := bytes.Clone(stored)
	corrupt[10] ^= 0xFF
	env.memory.PutRaw(objectKey, corrupt, corruptTime())

	// 授权路由：首块前失败必须以干净的 500 返回，不出现 200 头。
	if _, err := env.client.CreateRestore(ctx, connect.NewRequest(&platformv1.CreateRestoreRequest{
		WorkspaceId: "201", ApplicationId: "301",
		DeploymentId: testkit.DeploymentID(t, env.db, "301", "", "default"),
		BackupId:     record.Id, Confirmation: "one",
	})); err != nil {
		t.Fatalf("受理恢复: %v", err)
	}
	restoreDispatches, err := env.service.ClaimPending(ctx, env.cluster.ID, 4)
	if err != nil || len(restoreDispatches) != 1 {
		t.Fatalf("领取恢复: %v %+v", err, restoreDispatches)
	}
	grants := httptestNewServer(t, NewBackupGrantHandler(env.service))
	downloadRequest, _ := http.NewRequest(http.MethodGet, grants.URL+BackupGrantDownloadPath, nil)
	downloadRequest.Header.Set("Authorization", "Bearer "+restoreDispatches[0].TransferToken)
	response, err := grants.Client().Do(downloadRequest)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusInternalServerError {
		t.Fatalf("损坏归档未按 500 拒绝: %d %s", response.StatusCode, string(body))
	}

	// 用户路由同样返回 500。
	if err := env.service.CompleteTask(ctx, env.cluster.ID, backup.TaskCompletion{RecordID: restoreDispatches[0].RecordID, Action: backup.ActionRestore, OK: true}); err != nil {
		t.Fatal(err)
	}
	userServer := principalUserServer(t, env, env.root)
	userRequest, _ := http.NewRequest(http.MethodGet, userServer.URL+"/transfer/w/201/apps/301/deployments/"+testkit.DeploymentID(t, env.db, "301", "", "default")+"/backups/"+record.Id, nil)
	userResponse, err := userServer.Client().Do(userRequest)
	if err != nil {
		t.Fatal(err)
	}
	_, readErr := io.ReadAll(userResponse.Body)
	_ = userResponse.Body.Close()
	if userResponse.StatusCode != http.StatusInternalServerError {
		t.Fatalf("用户路由损坏归档未按 500 拒绝: %d (%v)", userResponse.StatusCode, readErr)
	}
}

func TestDownloadMidStreamCorruptionAborts(t *testing.T) {
	env := backupTestSetup(t)
	ctx := context.Background()
	payload := bytes.Repeat([]byte("mid-stream-corruption"), 10000) // 3 chunks
	record := succeedEncryptedBackup(t, env, payload)

	// Corrupt a byte inside the THIRD chunk: the first-chunk gate reads two
	// plaintext chunks (look-ahead), so the failure must live beyond them to
	// surface only mid-body.
	objectKey := backupObjectKey(t, env, record.Id)
	stored, ok := env.memory.Data(objectKey)
	if !ok {
		t.Fatal("对象缺失")
	}
	corrupt := bytes.Clone(stored)
	corrupt[150000] ^= 0xFF
	env.memory.PutRaw(objectKey, corrupt, corruptTime())

	if _, err := env.client.CreateRestore(ctx, connect.NewRequest(&platformv1.CreateRestoreRequest{
		WorkspaceId: "201", ApplicationId: "301",
		DeploymentId: testkit.DeploymentID(t, env.db, "301", "", "default"),
		BackupId:     record.Id, Confirmation: "one",
	})); err != nil {
		t.Fatalf("受理恢复: %v", err)
	}
	restoreDispatches, err := env.service.ClaimPending(ctx, env.cluster.ID, 4)
	if err != nil || len(restoreDispatches) != 1 {
		t.Fatalf("领取恢复: %v %+v", err, restoreDispatches)
	}
	grants := httptestNewServer(t, NewBackupGrantHandler(env.service))
	downloadRequest, _ := http.NewRequest(http.MethodGet, grants.URL+BackupGrantDownloadPath, nil)
	downloadRequest.Header.Set("Authorization", "Bearer "+restoreDispatches[0].TransferToken)
	response, err := grants.Client().Do(downloadRequest)
	if err != nil {
		t.Fatal(err)
	}
	// 首块之后校验失败：连接必须被中止，客户端永远收不到完整 200 响应。
	body, readErr := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("中途损坏应先收到 200 头: %d", response.StatusCode)
	}
	if readErr == nil {
		t.Fatalf("中途损坏未中止连接: 收到完整 %d 字节", len(body))
	}
	if int64(len(body)) >= record.SizeBytes {
		t.Fatalf("中止前收到的字节过多: %d >= %d", len(body), record.SizeBytes)
	}
}

func TestBackupCreateWithStorageTargetMapping(t *testing.T) {
	env := backupTestSetup(t)
	ctx := context.Background()
	encrypt := false
	queued, err := env.client.CreateBackup(ctx, connect.NewRequest(&platformv1.CreateBackupRequest{
		WorkspaceId: "201", ApplicationId: "301",
		DeploymentId:    testkit.DeploymentID(t, env.db, "301", "", "default"),
		StorageTargetId: "builtin", // alias normalizes to the built-in store
		EncryptBackups:  &encrypt,
	}))
	if err != nil {
		t.Fatalf("受理内置备份: %v", err)
	}
	if queued.Msg.Backup.StorageTargetId != "" || queued.Msg.Backup.StorageTargetName != "builtin" || queued.Msg.Backup.IsEncrypted {
		t.Fatalf("内置目标映射: %+v", queued.Msg.Backup)
	}
	// SaveBackupPolicy maps the new fields through to the view.
	saved, err := env.client.SaveBackupPolicy(ctx, connect.NewRequest(&platformv1.SaveBackupPolicyRequest{
		WorkspaceId: "201", ApplicationId: "301",
		DeploymentId: testkit.DeploymentID(t, env.db, "301", "", "default"),
		Enabled:      false, CronExpr: backup.DefaultCronExpr, RetentionCount: 7,
		EncryptBackups: true,
	}))
	if err != nil || !saved.Msg.Policy.EncryptBackups || saved.Msg.Policy.StorageTargetName != "builtin" {
		t.Fatalf("策略映射: %v %+v", err, saved.Msg.GetPolicy())
	}
}

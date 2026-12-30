package build

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/victoria"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/lib/platform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var digestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// PLANNING 只出现在 Railpack 构建：识别源码并生成构建计划，位于准备源码与构建镜像之间。
var stages = map[string]int{"PREPARING_SOURCE": 1, "PLANNING": 2, "BUILDING": 3, "PUSHING": 4, "VERIFYING_ARTIFACT": 5}

func validateEvent(e Event) error {
	if e.AttemptID == "" || e.Seq < 1 || len(e.JobUID) > 200 || len(e.ErrorCode) > 128 || !utf8.ValidString(e.JobUID) || !utf8.ValidString(e.ErrorCode) || strings.ContainsAny(e.JobUID, "\x00\r\n") || strings.ContainsRune(e.ErrorCode, 0) {
		return authorization.ErrInvalid
	}
	switch e.Kind {
	case "ACCEPTED", "RUNNING", "STAGE", "SUCCEEDED", "FAILED", "STOPPED":
	default:
		return invalid("未知构建事件")
	}
	if e.Kind != "STOPPED" && e.JobUID == "" {
		return invalid("构建事件缺少 Job UID")
	}
	if e.Kind == "SUCCEEDED" && !digestRE.MatchString(e.Digest) {
		return invalid("产物 digest 非法")
	}
	if e.Digest != "" && !digestRE.MatchString(e.Digest) {
		return invalid("产物 digest 非法")
	}
	if e.Stage != "" && stages[e.Stage] == 0 {
		return invalid("未知构建阶段")
	}
	if e.GitCommitSHA != "" && !gitCommitRE.MatchString(e.GitCommitSHA) {
		return invalid("Git 提交 SHA 非法")
	}
	return nil
}

func releaseAttempt(a *attemptRecord, now time.Time) {
	a.StoppedAt = &now
	a.ReconcilingAt = nil
}

// recordArtifact updates the artifact facts stored directly on the build row.
// The first accepted digest freezes the artifact identity; a different digest
// for the same build is a conflict, and VERIFYING artifacts of stopped builds
// become RESIDUAL instead of reverting to empty.
func (s *Service) recordArtifact(tx *gorm.DB, b *buildRecord, digest, state string) error {
	if digest == "" {
		return nil
	}
	if b.ArtifactDigest != "" && b.ArtifactDigest != digest {
		return authorization.ErrConflict
	}
	if b.ArtifactDigest == "" {
		if err := tx.Model(&buildRecord{}).Where("id = ?", b.ID).Updates(map[string]any{"artifact_digest": digest, "artifact_state": state}).Error; err != nil {
			return err
		}
		b.ArtifactDigest = digest
		b.ArtifactState = state
		return nil
	}
	if state == "RESIDUAL" && b.ArtifactState == "VERIFYING" {
		if err := tx.Model(&buildRecord{}).Where("id = ?", b.ID).Update("artifact_state", state).Error; err != nil {
			return err
		}
		b.ArtifactState = state
	}
	return nil
}

// buildEventEntry marshals one accepted event into its VictoriaLogs entry.
// The entry is captured inside the caller's transaction and handed to
// WriteEvent AFTER that transaction commits, so the observability HTTP call
// never runs while build/attempt row locks are held.
func buildEventEntry(b buildRecord, a attemptRecord, e Event, now time.Time) (victoria.EventEntry, error) {
	payloadRaw, err := json.Marshal(e)
	if err != nil {
		return victoria.EventEntry{}, err
	}
	var payload map[string]any
	if err := json.Unmarshal(payloadRaw, &payload); err != nil {
		return victoria.EventEntry{}, err
	}
	return victoria.EventEntry{
		Stream:        victoria.StreamBuildEvent,
		WorkspaceID:   b.WorkspaceID,
		ApplicationID: b.ApplicationID,
		RefID:         a.ID,
		Seq:           e.Seq,
		Kind:          e.Kind,
		Payload:       payload,
		Timestamp:     now,
	}, nil
}

// ApplyEvent 的 SUCCEEDED/FAILED/STOPPED 表示 worker 已核实原 Job 及 Pod 停止。
// 网络失联或仅 buildctl 退出不构成这些确认，应继续 RECONCILING。
//
// Delivery deduplication uses build_attempts.event_seq +
// build_attempts.last_event_hash: e.Seq == a.EventSeq replays the recorded
// event when the payload hash matches (Duplicate) and conflicts otherwise;
// e.Seq < a.EventSeq is always a duplicate; only e.Seq == a.EventSeq+1
// advances the state machine and the stream.
//
// The event entry is captured inside the acceptance transaction and written
// to the stream AFTER the transaction commits: state facts persist first and
// no row locks are held during the observability HTTP call. A failed
// post-commit stream write returns an error so the worker retries the whole
// delivery; the exact-duplicate replay below then re-emits the same entry
// (key-idempotent upsert) to repair the stream.
func (s *Service) ApplyEvent(ctx context.Context, w WorkerIdentity, e Event) (Ack, error) {
	var ack Ack
	if err := validateEvent(e); err != nil {
		return ack, err
	}
	raw, _ := json.Marshal(e)
	payloadHash := hash(raw)
	var emit victoria.EventEntry
	emitCaptured := false
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		b, a, err := lockAttempt(tx, w, e.AttemptID)
		if err != nil {
			return err
		}
		if e.Seq == a.EventSeq {
			if a.LastEventHash != payloadHash {
				return authorization.ErrConflict
			}
			ack = Ack{Seq: e.Seq, Duplicate: true, State: b.State}
			// The accepted delivery committed its state earlier; its stream
			// write may have failed after that commit, so the replayed event
			// is re-emitted below to repair the stream.
			emit, err = buildEventEntry(b, a, e, time.Now().UTC())
			emitCaptured = err == nil
			return err
		}
		if e.Seq < a.EventSeq {
			ack = Ack{Seq: e.Seq, Duplicate: true, State: b.State}
			return nil
		}
		if e.Seq != a.EventSeq+1 {
			return ErrSequence
		}
		if a.JobUID != "" && e.JobUID != a.JobUID {
			return authorization.ErrConflict
		}
		if a.JobUID == "" && e.JobUID != "" {
			a.JobUID = e.JobUID
		}
		// 已观察执行的 Job 后来消失只能 FAILED/STOPPED，绝不在此生成新 UID。
		now := time.Now().UTC()
		a.EventSeq = e.Seq
		a.LastEventHash = payloadHash
		a.LastEventAt = &now
		if terminal(b.State) {
			// LOST 的迟到停止证明可释放原集群占用，但不能把历史终态改写为成功。
			if e.Kind == "STOPPED" || e.Kind == "FAILED" || e.Kind == "SUCCEEDED" {
				releaseAttempt(&a, now)
			}
			if err := s.recordArtifact(tx, &b, e.Digest, "RESIDUAL"); err != nil {
				return err
			}
		} else {
			if e.GitCommitSHA != "" {
				if b.SourceType != SourceTypeGit {
					return authorization.ErrConflict
				}
				if b.GitCommitSHA == "" || strings.HasPrefix(e.GitCommitSHA, b.GitCommitSHA) {
					b.GitCommitSHA = e.GitCommitSHA
				} else {
					return authorization.ErrConflict
				}
			}
			previousState := b.State
			switch e.Kind {
			case "ACCEPTED":
				if b.State == Reconciling && b.DesiredState == "RUN" {
					b.State = Starting
				}
				a.ReconcilingAt = nil
			case "RUNNING", "STAGE":
				if b.Stage == "VERIFYING_ARTIFACT" {
					return authorization.ErrConflict
				}
				if b.DesiredState == "CANCEL" {
					b.State = Canceling
				} else {
					b.State = Running
				}
				if e.Stage != "" {
					if stages[e.Stage] < stages[b.Stage] {
						return authorization.ErrConflict
					}
					b.Stage = e.Stage
				}
				a.ReconcilingAt = nil
			case "SUCCEEDED":
				releaseAttempt(&a, now)
				if b.DesiredState == "CANCEL" {
					if err := s.recordArtifact(tx, &b, e.Digest, "RESIDUAL"); err != nil {
						return err
					}
					state := Canceled
					if b.StopReason == "TIMEOUT" {
						state = TimedOut
					}
					b.State = state
					b.FinishedAt = &now
				} else {
					if err := s.recordArtifact(tx, &b, e.Digest, "VERIFYING"); err != nil {
						return err
					}
					b.State = Running
					b.Stage = "VERIFYING_ARTIFACT"
				}
			case "FAILED", "STOPPED":
				releaseAttempt(&a, now)
				if err := s.recordArtifact(tx, &b, e.Digest, "RESIDUAL"); err != nil {
					return err
				}
				if b.DesiredState == "CANCEL" {
					b.State = Canceled
					if b.StopReason == "TIMEOUT" {
						b.State = TimedOut
					}
				} else {
					b.State = Failed
					b.ErrorCode = e.ErrorCode
					if b.ErrorCode == "" {
						b.ErrorCode = "EXECUTION_FAILED"
					}
				}
				b.FinishedAt = &now
			}
			if err := saveBuild(tx, &b); err != nil {
				return err
			}
			// 首次进入 FAILED/TIMED_OUT 终态时在同一事务投递 outbox 事件；
			// CANCELED 与已终态的迟到事件绝不通知。
			if err := notifyBuildFailedIfTerminal(tx, &b, previousState); err != nil {
				return err
			}
		}
		if err := tx.Save(&a).Error; err != nil {
			return err
		}
		emit, err = buildEventEntry(b, a, e, now)
		if err != nil {
			return err
		}
		if err := audit.Record(tx, b.ActorID, "build.event."+e.Kind, "build", b.ID, &b.WorkspaceID, &b.ApplicationID); err != nil {
			return err
		}
		ack = Ack{Seq: e.Seq, State: b.State}
		emitCaptured = true
		return nil
	})
	if err != nil {
		return ack, err
	}
	if !emitCaptured {
		// Older duplicate (e.Seq < a.EventSeq): its stream entry was already
		// written when that event was accepted; nothing to repair.
		return ack, nil
	}
	// Zero DB locks are held here: the transaction has committed (or rolled
	// back), so the observability HTTP call cannot hold rows hostage. A
	// failed post-commit stream write is surfaced alone (the state
	// transition is safely persisted) and repaired by the exact-duplicate
	// replay path on the worker's retry.
	return ack, s.writeEvent(ctx, emit)
}

// writeEvent streams one captured event entry to the observability store
// with no database transaction or row lock held by this call path.
func (s *Service) writeEvent(ctx context.Context, entry victoria.EventEntry) error {
	return s.logs.WriteEvent(ctx, entry)
}

// ApplyLog persists one build log chunk through the VictoriaLogs facade.
// Delivery is idempotent by (attempt, seq): the observability store upserts
// the chunk key, so retries of the same chunk stay harmless and conflicting
// content resolves last-writer-wins inside the log store. Worker identity
// and attempt ownership are verified in a short read-only pass (no FOR
// UPDATE) that closes before the log store call: no PostgreSQL transaction
// or row lock is held while bytes stream to VictoriaLogs. No build/attempt
// column records log state anymore.
func (s *Service) ApplyLog(ctx context.Context, w WorkerIdentity, input LogInput) (Ack, error) {
	var ack Ack
	if input.Seq < 1 || len(input.Content) > MaxLogChunk {
		return ack, authorization.ErrInvalid
	}
	var b buildRecord
	var a attemptRecord
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := verifyWorker(tx, w); err != nil {
			return err
		}
		// Read-only ownership check: log delivery mutates no rows, so the
		// transaction only proves identity and captures the stream scope.
		if err := tx.Where("id = ? AND cluster_id = ? AND worker_id = ?", input.AttemptID, w.ClusterID, w.WorkerID).Take(&a).Error; err != nil {
			return missing(err)
		}
		if err := tx.First(&b, "id = ?", a.BuildID).Error; err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return ack, err
	}
	// The transaction has committed: the log write runs outside PostgreSQL.
	// BuildLogChunk.content 为 protobuf string 字段，要求合法 UTF-8；
	// 对任意非 UTF-8 构建输出或截断边界做替代收敛，防止写出非法载荷。
	if err := s.logs.WriteBuildLog(ctx, victoria.BuildLogEntry{
		WorkspaceID:   b.WorkspaceID,
		ApplicationID: b.ApplicationID,
		BuildID:       b.ID,
		AttemptID:     a.ID,
		Seq:           input.Seq,
		Content:       strings.ToValidUTF8(string(input.Content), "\uFFFD"),
		Timestamp:     time.Now().UTC(),
	}); err != nil {
		return ack, err
	}
	ack = Ack{Seq: input.Seq, State: b.State}
	return ack, nil
}

// VerifyArtifact 网络验证在事务外；提交时再次锁 build，保证取消先提交时不能成功。
// Artifact facts live on the build row (artifact_state/artifact_verified_at).
func (s *Service) VerifyArtifact(ctx context.Context, id string, v ArtifactVerifier) error {
	if v == nil {
		return authorization.ErrInvalid
	}
	var b buildRecord
	if err := s.db.WithContext(ctx).First(&b, "id = ?", id).Error; err != nil {
		return missing(err)
	}
	if b.ArtifactState != "VERIFYING" {
		return nil
	}
	req := VerificationRequest{BuildID: b.ID, RegistryID: b.RegistryID, Repository: b.Repository, Tag: naming.ArtifactTag(b.ID, b.GitBranch, b.GitCommitSHA), Digest: b.ArtifactDigest, Platform: b.Platform}
	result, verifyErr := v.Verify(ctx, req)
	if verifyErr != nil && !errors.Is(verifyErr, ErrVerification) {
		return verifyErr
	}
	// The artifact must match the build's own frozen platform (amd64 or
	// arm64): a linux/arm64 verified artifact succeeds on an arm64 build,
	// while any unsupported platform string fails the verification.
	valid := verifyErr == nil && result.Repository == req.Repository && result.Digest == req.Digest && result.Platform == req.Platform && platform.Supported(req.Platform)
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current buildRecord
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&current, "id = ?", id).Error; err != nil {
			return err
		}
		if current.ArtifactState != "VERIFYING" {
			return nil
		}
		if terminal(current.State) || current.DesiredState == "CANCEL" {
			if err := tx.Model(&current).Update("artifact_state", "RESIDUAL").Error; err != nil {
				return err
			}
			return nil
		}
		now := time.Now().UTC()
		updates := map[string]any{"artifact_state": "INVALID", "state": Failed, "error_code": "ARTIFACT_VERIFICATION_FAILED", "finished_at": &now}
		if valid {
			updates = map[string]any{"artifact_state": "VERIFIED", "artifact_verified_at": &now, "state": Succeeded, "error_code": "", "finished_at": &now}
		}
		if err := tx.Model(&current).Updates(updates).Error; err != nil {
			return err
		}
		if !valid {
			// 核验失败属于构建失败终态：在同一事务内投递 outbox 事件。
			current.State = Failed
			current.ErrorCode = "ARTIFACT_VERIFICATION_FAILED"
			if err := enqueueBuildFailedNotification(tx, current); err != nil {
				return err
			}
		}
		return audit.Record(tx, current.ActorID, "build.artifact.verify", "build", current.ID, &current.WorkspaceID, &current.ApplicationID)
	})
}

// VerifyPending 逐条核验待验证产物。单个产物失败（仓库暂不可用、manifest 缺失等）
// 只记入汇总继续下一条，不结束整轮：失败记录保留 VERIFYING 由下一轮重试，
// 其余产物照常推进，避免一条坏记录阻塞整个核验批次。
func (s *Service) VerifyPending(ctx context.Context, v ArtifactVerifier, limit int) error {
	if limit < 1 || limit > 100 {
		return authorization.ErrInvalid
	}
	var records []buildRecord
	if err := s.db.WithContext(ctx).Where("artifact_state = 'VERIFYING'").Order("created_at, id").Limit(limit).Find(&records).Error; err != nil {
		return err
	}
	var failures []error
	for _, b := range records {
		if err := s.VerifyArtifact(ctx, b.ID, v); err != nil {
			failures = append(failures, fmt.Errorf("build %s: %w", b.ID, err))
		}
	}
	return errors.Join(failures...)
}

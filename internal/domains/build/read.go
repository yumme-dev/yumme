package build

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/victoria"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// CleanupBuildClusters lists execution clusters once all builds have finished.
func (s *Service) CleanupBuildClusters(tx *gorm.DB, ws, app string) ([]string, error) {
	var pending int64
	if err := tx.Model(&buildRecord{}).Where("workspace_id = ? AND application_id = ? AND state NOT IN ?", ws, app, []string{Succeeded, Failed, Canceled, TimedOut, Lost}).Count(&pending).Error; err != nil {
		return nil, err
	}
	if pending != 0 {
		return nil, fmt.Errorf("%w: 等待应用构建结束", authorization.ErrConflict)
	}
	if err := tx.Model(&attemptRecord{}).Where("workspace_id = ? AND application_id = ? AND stopped_at IS NULL", ws, app).Count(&pending).Error; err != nil {
		return nil, err
	}
	if pending != 0 {
		return nil, fmt.Errorf("%w: 等待 worker 确认构建退出", authorization.ErrConflict)
	}
	var clusters []string
	err := tx.Model(&attemptRecord{}).Where("workspace_id = ? AND application_id = ?", ws, app).Distinct().Pluck("cluster_id", &clusters).Error
	return clusters, err
}

func (s *Service) Get(ctx context.Context, p authorization.Principal, ws, app, id string) (View, error) {
	var out View
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, ws, app, authorization.BuildRead); err != nil {
			return err
		}
		var b buildRecord
		if err := tx.First(&b, "workspace_id = ? AND application_id = ? AND id = ?", ws, app, id).Error; err != nil {
			return missing(err)
		}
		var err error
		out, err = s.view(tx, b)
		return err
	})
	return out, err
}
func (s *Service) List(ctx context.Context, p authorization.Principal, ws, app string, limit int, cursor string) (Page, error) {
	out := Page{Items: []View{}}
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		return out, authorization.ErrInvalid
	}
	limit, afterID, err := store.ParseIDPage(limit, cursor, ws+":"+app+":builds")
	if err != nil {
		return out, err
	}
	err = s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, ws, app, authorization.BuildRead); err != nil {
			return err
		}
		q := tx.Where("workspace_id = ? AND application_id = ?", ws, app)
		if cursor != "" {
			var after buildRecord
			if err := tx.Where("workspace_id = ? AND application_id = ? AND id = ?", ws, app, afterID).Take(&after).Error; err != nil {
				return store.ErrInvalidPage
			}
			q = q.Where("(created_at, id) < (?, ?)", after.CreatedAt, after.ID)
		}
		var records []buildRecord
		if err := q.Order("created_at DESC, id DESC").Limit(limit + 1).Find(&records).Error; err != nil {
			return err
		}
		if len(records) > limit {
			records = records[:limit]
			last := records[len(records)-1]
			out.NextCursor = store.NextCursor(ws+":"+app+":builds", last.ID)
		}
		for _, b := range records {
			v, err := s.view(tx, b)
			if err != nil {
				return err
			}
			out.Items = append(out.Items, v)
		}
		return nil
	})
	return out, err
}
func (s *Service) ReadLogs(ctx context.Context, p authorization.Principal, ws, app, id string, after int64, limit int) (Logs, error) {
	out := Logs{Items: []LogChunk{}, NextSeq: after}
	if after < 0 {
		return out, authorization.ErrInvalid
	}
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		return out, authorization.ErrInvalid
	}
	var buildID, buildState string
	err := s.access.Authorize(ctx, p, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, ws, app, authorization.LogsRead); err != nil {
			return err
		}
		var b buildRecord
		if err := tx.First(&b, "workspace_id = ? AND application_id = ? AND id = ?", ws, app, id).Error; err != nil {
			return missing(err)
		}
		// Build log chunks live in VictoriaLogs, keyed by attempt; the build
		// row only proves authorization and supplies the workspace/application
		// scope for the query. Capture the facts and let the short
		// authorization transaction close before the log query runs.
		buildID, buildState = b.ID, b.State
		return nil
	})
	if err != nil {
		return out, err
	}
	// Access.mu and the DB transaction are released: the observability query
	// runs as plain I/O with no PostgreSQL transaction or row lock held.
	entries, err := s.logs.QueryBuildLogs(ctx, victoria.BuildLogQuery{WorkspaceID: ws, ApplicationID: app, BuildID: buildID, AfterSeq: after, Limit: limit})
	if err != nil {
		return out, err
	}
	// Protocol order is seq order: the facade sorts by (timestamp, seq),
	// so re-sort here to keep chunk pages deterministic even when a retry
	// redelivers an old seq out of band.
	sort.Slice(entries, func(i, j int) bool { return entries[i].Seq < entries[j].Seq })
	for _, v := range entries {
		out.Items = append(out.Items, LogChunk{Seq: v.Seq, Content: strings.ToValidUTF8(v.Content, "\uFFFD"), Truncated: v.Truncated, CreatedAt: v.Timestamp})
		out.NextSeq = v.Seq
	}
	// A terminal build can no longer produce chunks, so the returned page
	// is complete; running builds always leave the stream open.
	out.Complete = terminal(buildState) && len(entries) < limit
	return out, nil
}
func (s *Service) Cancel(ctx context.Context, p authorization.Principal, ws, app, id string) (View, error) {
	var out View
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, ws, app, authorization.BuildWrite); err != nil {
			return err
		}
		var b buildRecord
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&b, "workspace_id = ? AND application_id = ? AND id = ?", ws, app, id).Error; err != nil {
			return missing(err)
		}
		if !terminal(b.State) {
			if err := requestStop(tx, &b, "CANCEL"); err != nil {
				return err
			}
			if err := audit.Record(tx, current.UserID, "build.cancel", "build", id, &ws, &app); err != nil {
				return err
			}
		}
		var err error
		out, err = s.view(tx, b)
		return err
	})
	return out, err
}

// Retry 产生新 build 和标签；新请求仍按当前策略/配置 revision 严格受理，不修改原记录。
func (s *Service) Retry(ctx context.Context, p authorization.Principal, ws, app, id string, in CreateInput) (View, error) {
	var previous buildRecord
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, ws, app, authorization.BuildWrite); err != nil {
			return err
		}
		if err := tx.First(&previous, "workspace_id = ? AND application_id = ? AND id = ?", ws, app, id).Error; err != nil {
			return missing(err)
		}
		if !terminal(previous.State) {
			return fmt.Errorf("%w: 原构建尚未结束", authorization.ErrConflict)
		}
		if previous.State == Lost {
			var a attemptRecord
			err := tx.Where("build_id = ?", id).Take(&a).Error
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			if err == nil && a.StoppedAt == nil {
				return fmt.Errorf("%w: 失联任务尚未确认停止", authorization.ErrConflict)
			}
		}
		return nil
	})
	if err != nil {
		return View{}, err
	}
	if in.GitBranch == "" && in.GitCommitSHA == "" && previous.SourceSnapshotID != nil && *previous.SourceSnapshotID == in.SourceSnapshotID {
		in.GitBranch = previous.GitBranch
		in.GitCommitSHA = previous.GitCommitSHA
	}
	return s.create(ctx, p, ws, app, in, &id)
}

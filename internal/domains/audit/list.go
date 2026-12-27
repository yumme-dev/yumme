package audit

import (
	"context"
	"errors"
	"strings"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"gorm.io/gorm"
)

type Service struct {
	access *authorization.Access
}

func NewService(access *authorization.Access) *Service {
	return &Service{access: access}
}

type Page struct {
	Events     []model.AuditEvent
	NextCursor string
}

// ListFilter specifies scope, pagination, and optional exact-match filters for
// audit event queries. Empty filter strings are ignored.
type ListFilter struct {
	WorkspaceID string
	Limit       int
	Cursor      string
	Action      string
	Result      string
	Actor       string
	TraceID     string
}

// List returns audit facts visible within the requested scope; cursors must
// reference an event inside the current query scope.
func (s *Service) List(ctx context.Context, p authorization.Principal, workspaceID string, limit int, cursor string) (Page, error) {
	return s.ListFiltered(ctx, p, ListFilter{
		WorkspaceID: workspaceID,
		Limit:       limit,
		Cursor:      cursor,
	})
}

// ListFiltered returns audit facts matching scope and optional exact-match
// filters; cursors must reference an event inside the filtered query scope.
func (s *Service) ListFiltered(ctx context.Context, p authorization.Principal, filter ListFilter) (Page, error) {
	limit := filter.Limit
	if limit == 0 {
		limit = 24
	}
	action := strings.TrimSpace(filter.Action)
	result := strings.TrimSpace(filter.Result)
	actorQuery := strings.TrimSpace(filter.Actor)
	traceID := strings.TrimSpace(filter.TraceID)
	if limit < 1 || limit > 100 ||
		(filter.Cursor != "" && !store.ValidID(filter.Cursor)) ||
		len(filter.WorkspaceID) > 128 ||
		len(action) > 128 ||
		len(result) > 64 ||
		len(actorQuery) > 128 ||
		len(traceID) > 128 {
		return Page{}, authorization.ErrInvalid
	}
	var page Page
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, actor authorization.Principal) error {
		if filter.WorkspaceID == "" {
			if err := s.access.RequireInstanceRead(actor); err != nil {
				return err
			}
		} else if err := s.access.RequireWorkspaceAdminRead(tx, actor, filter.WorkspaceID); err != nil {
			return err
		}
		var actorIDs []string
		if actorQuery != "" {
			if store.ValidID(actorQuery) {
				actorIDs = append(actorIDs, actorQuery)
			}
			var matched []string
			if err := tx.Table("users").Select("id").Where("username = ?", strings.ToLower(actorQuery)).Pluck("id", &matched).Error; err != nil {
				return err
			}
			actorIDs = append(actorIDs, matched...)
		}
		scope := func(query *gorm.DB) *gorm.DB {
			if filter.WorkspaceID != "" {
				query = query.Where("workspace_id = ? AND action NOT LIKE ? AND action NOT LIKE ?", filter.WorkspaceID, "instance.%", "account.%")
			}
			if action != "" {
				query = query.Where("action = ?", action)
			}
			if result != "" {
				query = query.Where("result = ?", result)
			}
			if traceID != "" {
				query = query.Where("trace_id = ?", traceID)
			}
			if actorQuery != "" {
				if len(actorIDs) == 0 {
					return query.Where("1 = 0")
				}
				query = query.Where("actor_id IN ?", actorIDs)
			}
			return query
		}
		events := scope(tx.Model(&model.AuditEvent{}))
		if filter.Cursor != "" {
			var last model.AuditEvent
			err := scope(tx.Model(&model.AuditEvent{})).Select("id", "created_at").Take(&last, "id = ?", filter.Cursor).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrInvalid
			}
			if err != nil {
				return err
			}
			events = events.Where("(created_at < ? OR (created_at = ? AND id < ?))", last.CreatedAt, last.CreatedAt, last.ID)
		}
		// ORDER BY matches idx_audit_events_created (created_at DESC, id DESC)
		// so pages scan the index without an extra sort step.
		return events.Order("created_at DESC, id DESC").Limit(limit + 1).Find(&page.Events).Error
	})
	if err != nil {
		return Page{}, err
	}
	if len(page.Events) > limit {
		page.Events = page.Events[:limit]
		page.NextCursor = page.Events[limit-1].ID
	}
	return page, nil
}

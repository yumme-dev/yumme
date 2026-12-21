// Package store 负责正式产品的 PostgreSQL 连接与持久化边界。
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/yumme-dev/yumme/migrations"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Open 使用 pgx 的 database/sql 驱动；旧 demo 可暂时保留独立 pgxpool。
// 跨模块写操作必须共用同一个 GORM 事务，不能混入另一连接池的写入。
func Open(ctx context.Context, databaseURL string) (*gorm.DB, error) {
	if databaseURL == "" {
		return nil, errors.New("数据库配置不能为空")
	}
	sqlDB, err := sql.Open("pgx", databaseURL)
	if err != nil {
		return nil, errors.New("解析 PostgreSQL 连接配置失败")
	}
	maxOpen := 25
	if raw := os.Getenv("YUMME_DB_MAX_OPEN_CONNS"); raw != "" {
		if parsed, convErr := strconv.Atoi(raw); convErr == nil && parsed >= 5 && parsed <= 200 {
			maxOpen = parsed
		}
	}
	maxIdle := min(10, maxOpen)
	sqlDB.SetMaxOpenConns(maxOpen)
	sqlDB.SetMaxIdleConns(maxIdle)
	sqlDB.SetConnMaxLifetime(30 * time.Minute)
	if err := sqlDB.PingContext(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, errors.New("连接 PostgreSQL 失败")
	}
	if err := migrations.ApplySQL(ctx, sqlDB); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	// SQL 调试仅记录模板和安全的错误信息。绑定参数可能含凭据，不进入日志。
	logMode := logger.Silent
	if os.Getenv("YUMME_GORM_DEBUG") == "1" {
		logMode = logger.Info
	}
	dialector := sqlDiagnosticDialector{postgres.Dialector{Config: &postgres.Config{Conn: sqlDB}}}
	db, err := gorm.Open(dialector, &gorm.Config{
		Logger: sqlDiagnosticLogger{Interface: logger.Default.LogMode(logMode)},
	})
	if err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("初始化数据库访问层: %w", err)
	}
	// 主键由数据库分配，Create/Update 回调负责填充操作者审计列。
	RegisterModelHooks(db)
	return db, nil
}

type sqlDiagnosticDialector struct{ postgres.Dialector }

func (d sqlDiagnosticDialector) Explain(query string, vars ...any) string {
	if len(vars) == 0 {
		// 参数过滤后直接保留模板，避免 GORM 把 $1 改写成 $1$。
		return query
	}
	return d.Dialector.Explain(query, vars...)
}

type sqlDiagnosticLogger struct{ logger.Interface }

func init() {
	// GORM 的 Scan 使用临时日志记录器，需在它展开 SQL 前应用相同的参数过滤。
	logger.RecorderParamsFilter = sqlDiagnosticLogger{}.ParamsFilter
}

func (l sqlDiagnosticLogger) LogMode(level logger.LogLevel) logger.Interface {
	return sqlDiagnosticLogger{Interface: l.Interface.LogMode(level)}
}

func (sqlDiagnosticLogger) ParamsFilter(_ context.Context, query string, _ ...any) (string, []any) {
	return query, nil
}

func (l sqlDiagnosticLogger) Trace(ctx context.Context, begin time.Time, query func() (string, int64), err error) {
	// PostgreSQL 的错误正文和详情可能包含参数值，原始错误仅返回调用方。
	var pgError *pgconn.PgError
	switch {
	case err == nil:
	case errors.Is(err, gorm.ErrRecordNotFound):
		err = gorm.ErrRecordNotFound
	case errors.As(err, &pgError):
		err = errors.New("SQLSTATE " + pgError.Code)
	default:
		err = errors.New("数据库操作失败")
	}
	l.Interface.Trace(ctx, begin, query, err)
}

// Close 由装配层调用一次；业务仓库不拥有连接池生命周期。
func Close(db *gorm.DB) error {
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

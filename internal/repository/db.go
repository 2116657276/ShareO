package repository

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zhoujianlin/ShareO/internal/config"
	"github.com/zhoujianlin/ShareO/internal/model"
	"github.com/zhoujianlin/ShareO/internal/repository/sqlcgen"
)

// DB is set once at startup by the entry point that owns the pool.
var DB *pgxpool.Pool

var ErrNotFound = pgx.ErrNoRows

func OpenDB(ctx context.Context, cfg config.DatabaseConfig) (*pgxpool.Pool, error) {
	poolConfig, err := pgxpool.ParseConfig(cfg.DSN())
	if err != nil {
		return nil, fmt.Errorf("parse PostgreSQL configuration: %w", err)
	}
	if cfg.MaxOpenConns > 0 {
		if int64(cfg.MaxOpenConns) > int64(1<<31-1) {
			return nil, fmt.Errorf("database.max_open_conns exceeds pgxpool capacity")
		}
		poolConfig.MaxConns = int32(cfg.MaxOpenConns)
	}
	if cfg.ConnMaxLifetime > 0 {
		poolConfig.MaxConnLifetime = time.Duration(cfg.ConnMaxLifetime) * time.Second
	}
	location := poolConfig.ConnConfig.RuntimeParams["TimeZone"]
	if location != "" {
		zone, err := time.LoadLocation(location)
		if err != nil {
			return nil, fmt.Errorf("load PostgreSQL timezone: %w", err)
		}
		poolConfig.AfterConnect = func(_ context.Context, conn *pgx.Conn) error {
			// Match the previous driver for timestamp columns and keep the
			// default timestamptz decoding used by existing API responses.
			conn.TypeMap().RegisterType(&pgtype.Type{
				Name: "timestamp", OID: pgtype.TimestampOID,
				Codec: &pgtype.TimestampCodec{ScanLocation: zone},
			})
			return nil
		}
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect PostgreSQL: %w", err)
	}
	if cfg.MaxIdleConns != 0 {
		slog.Warn("database.max_idle_conns is deprecated; pgxpool reclaims idle connections")
	}
	return pool, nil
}

func selectRows[T any](ctx context.Context, db sqlcgen.DBTX, statement string, args ...any) ([]T, error) {
	rows, err := db.Query(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByNameLax[T])
}

func selectRow[T any](ctx context.Context, db sqlcgen.DBTX, statement string, args ...any) (*T, error) {
	rows, err := db.Query(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	result, err := pgx.CollectOneRow(rows, pgx.RowToStructByNameLax[T])
	if err != nil {
		return nil, err
	}
	return &result, nil
}

func requireAffected(tag pgconn.CommandTag, err error) error {
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

func loadUsers(ctx context.Context, db sqlcgen.DBTX, ids []int64) (map[int64]*model.User, error) {
	usersByID := make(map[int64]*model.User)
	if len(ids) == 0 {
		return usersByID, nil
	}
	users, err := selectRows[model.User](ctx, db, "SELECT * FROM users WHERE id = ANY($1::bigint[])", ids)
	if err != nil {
		return nil, err
	}
	for i := range users {
		usersByID[users[i].ID] = &users[i]
	}
	return usersByID, nil
}

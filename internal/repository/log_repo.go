package repository

import (
	"context"

	"github.com/zhoujianlin/ShareO/internal/model"
)

type LogRepo struct{}

func NewLogRepo() *LogRepo { return &LogRepo{} }

func (r *LogRepo) Create(log *model.SystemLog) error {
	created, err := selectRow[model.SystemLog](context.Background(), DB, `
		INSERT INTO system_logs (user_id, action, detail, ip)
		VALUES ($1, $2, $3, $4)
		RETURNING id, user_id, action, COALESCE(detail, '') AS detail, COALESCE(ip, '') AS ip, created_at`,
		log.UserID, log.Action, log.Detail, log.IP,
	)
	if err != nil {
		return err
	}
	*log = *created
	return nil
}

func (r *LogRepo) List(page, pageSize int, userID *int64, action string) ([]model.SystemLog, int64, error) {
	ctx := context.Background()
	var userFilter any
	if userID != nil {
		userFilter = *userID
	}

	count, err := selectRow[logCountRow](ctx, DB, `
		SELECT COUNT(*)::bigint AS total
		FROM system_logs
		WHERE ($1::bigint IS NULL OR user_id = $1)
			AND ($2 = '' OR action = $2)`,
		userFilter, action,
	)
	if err != nil {
		return nil, 0, err
	}

	offset := (page - 1) * pageSize
	logs, err := selectRows[model.SystemLog](ctx, DB, `
		SELECT
			id,
			user_id,
			action,
			COALESCE(detail, '') AS detail,
			COALESCE(ip, '') AS ip,
			created_at
		FROM system_logs
		WHERE ($1::bigint IS NULL OR user_id = $1)
			AND ($2 = '' OR action = $2)
		ORDER BY created_at DESC
		LIMIT $3 OFFSET $4`,
		userFilter, action, pageSize, offset,
	)
	return logs, count.Total, err
}

type logCountRow struct {
	Total int64 `db:"total"`
}

package repository

import (
	"context"

	"github.com/zhoujianlin/ShareO/internal/model"
)

type NotificationRepo struct{}

func NewNotificationRepo() *NotificationRepo { return &NotificationRepo{} }

var visibleNotificationTypes = []string{
	model.NotifTypeLike,
	model.NotifTypeComment,
	model.NotifTypeFollow,
}

func (r *NotificationRepo) Create(notif *model.Notification) error {
	created, err := selectRow[model.Notification](context.Background(), DB, `
		INSERT INTO notifications (user_id, type, actor_id, target_id, is_read)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING *`,
		notif.UserID, notif.Type, notif.ActorID, notif.TargetID, notif.IsRead,
	)
	if err != nil {
		return err
	}
	actor := notif.Actor
	*notif = *created
	notif.Actor = actor
	return nil
}

func (r *NotificationRepo) List(userID int64, unreadOnly bool, page, pageSize int) ([]model.Notification, int64, error) {
	ctx := context.Background()
	count, err := selectRow[notificationCountRow](ctx, DB, `
		SELECT COUNT(*)::bigint AS total
		FROM notifications
		WHERE user_id = $1
			AND type = ANY($2::text[])
			AND (NOT $3::boolean OR is_read = 0)`,
		userID, visibleNotificationTypes, unreadOnly,
	)
	if err != nil {
		return nil, 0, err
	}

	offset := (page - 1) * pageSize
	list, err := selectRows[model.Notification](ctx, DB, `
		SELECT *
		FROM notifications
		WHERE user_id = $1
			AND type = ANY($2::text[])
			AND (NOT $3::boolean OR is_read = 0)
		ORDER BY created_at DESC
		LIMIT $4 OFFSET $5`,
		userID, visibleNotificationTypes, unreadOnly, pageSize, offset,
	)
	if err != nil {
		return nil, 0, err
	}

	actorIDs := make([]int64, 0, len(list))
	seenActorIDs := make(map[int64]struct{}, len(list))
	for i := range list {
		if _, ok := seenActorIDs[list[i].ActorID]; ok {
			continue
		}
		seenActorIDs[list[i].ActorID] = struct{}{}
		actorIDs = append(actorIDs, list[i].ActorID)
	}
	actors, err := loadUsers(ctx, DB, actorIDs)
	if err != nil {
		return nil, 0, err
	}
	for i := range list {
		list[i].Actor = actors[list[i].ActorID]
	}
	return list, count.Total, nil
}

func (r *NotificationRepo) MarkRead(id, userID int64) error {
	_, err := DB.Exec(context.Background(), `
		UPDATE notifications
		SET is_read = 1
		WHERE id = $1 AND user_id = $2`,
		id, userID,
	)
	return err
}

func (r *NotificationRepo) MarkAllRead(userID int64) error {
	_, err := DB.Exec(context.Background(), `
		UPDATE notifications
		SET is_read = 1
		WHERE user_id = $1
			AND is_read = 0
			AND type = ANY($2::text[])`,
		userID, visibleNotificationTypes,
	)
	return err
}

func (r *NotificationRepo) UnreadCounts(userID int64) (total, comments int64) {
	err := DB.QueryRow(context.Background(), `
		SELECT
			COUNT(*)::bigint,
			COUNT(*) FILTER (WHERE type = $3)::bigint
		FROM notifications
		WHERE user_id = $1
			AND is_read = 0
			AND type = ANY($2::text[])`,
		userID, visibleNotificationTypes, model.NotifTypeComment,
	).Scan(&total, &comments)
	if err != nil {
		return 0, 0
	}
	return total, comments
}

type notificationCountRow struct {
	Total int64 `db:"total"`
}

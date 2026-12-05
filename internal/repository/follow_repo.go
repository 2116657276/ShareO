package repository

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/zhoujianlin/ShareO/internal/model"
	"github.com/zhoujianlin/ShareO/internal/repository/sqlcgen"
)

type FollowRepo struct{}

func NewFollowRepo() *FollowRepo { return &FollowRepo{} }

type followExistsRow struct {
	Following bool `db:"following"`
}

type followIDRow struct {
	ID int64 `db:"id"`
}

type followCountRow struct {
	Count int64 `db:"count"`
}

type followerIDRow struct {
	FollowerID int64 `db:"follower_id"`
}

type followTimestampRow struct {
	FolloweeID int64     `db:"followee_id"`
	CreatedAt  time.Time `db:"created_at"`
}

func (r *FollowRepo) Toggle(followerID, followeeID int64) (bool, error) {
	if followerID == followeeID {
		return false, errors.New("cannot follow yourself")
	}

	ctx := context.Background()
	var following bool
	err := pgx.BeginFunc(ctx, DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			SELECT pg_advisory_xact_lock(
				hashtextextended(($1::bigint)::text || ':' || ($2::bigint)::text, 0)
			)`, followerID, followeeID); err != nil {
			return err
		}

		_, err := selectRow[followIDRow](ctx, tx, `
			DELETE FROM follows
			WHERE follower_id = $1 AND followee_id = $2
			RETURNING id`, followerID, followeeID)
		if err == nil {
			following = false
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO follows (follower_id, followee_id, created_at)
			VALUES ($1, $2, now())`, followerID, followeeID); err != nil {
			return err
		}
		following = true
		return nil
	})
	return following, err
}

func (r *FollowRepo) IsFollowing(followerID, followeeID int64) bool {
	row, err := selectRow[followExistsRow](context.Background(), DB, `
		SELECT EXISTS (
			SELECT 1 FROM follows WHERE follower_id = $1 AND followee_id = $2
		) AS following`, followerID, followeeID)
	if err != nil {
		slog.Warn("failed to query follow state", "follower_id", followerID, "followee_id", followeeID, "err", err)
		return false
	}
	return row.Following
}

func (r *FollowRepo) GetFollowing(userID int64, page, pageSize int) ([]model.User, int64, error) {
	ctx := context.Background()
	count, err := selectRow[followCountRow](ctx, DB, `
		SELECT count(*)::bigint AS count FROM follows WHERE follower_id = $1`, userID)
	if err != nil {
		return nil, 0, err
	}

	follows, err := selectRows[model.Follow](ctx, DB, `
		SELECT * FROM follows
		WHERE follower_id = $1
		ORDER BY created_at DESC, id DESC
		OFFSET $2 LIMIT $3`, userID, (page-1)*pageSize, pageSize)
	if err != nil {
		return nil, 0, err
	}
	if len(follows) == 0 {
		return []model.User{}, count.Count, nil
	}

	followeeIDs := make([]int64, len(follows))
	for index, follow := range follows {
		followeeIDs[index] = follow.FolloweeID
	}
	users, err := loadUsers(ctx, DB, followeeIDs)
	if err != nil {
		return nil, 0, err
	}

	ordered := make([]model.User, 0, len(follows))
	for _, follow := range follows {
		user, ok := users[follow.FolloweeID]
		if !ok {
			continue
		}
		followedAt := follow.CreatedAt
		user.FollowedAt = &followedAt
		ordered = append(ordered, *user)
	}
	return ordered, count.Count, nil
}

// GetFollowedAt returns follow creation times for the requested followees.
// It is used to order empty conversations without changing persisted chat data.
func (r *FollowRepo) GetFollowedAt(ctx context.Context, followerID int64, followeeIDs []int64) (map[int64]time.Time, error) {
	return followedAt(ctx, DB, followerID, followeeIDs)
}

func followedAt(ctx context.Context, db sqlcgen.DBTX, followerID int64, followeeIDs []int64) (map[int64]time.Time, error) {
	result := make(map[int64]time.Time)
	if followerID <= 0 || len(followeeIDs) == 0 {
		return result, nil
	}
	rows, err := selectRows[followTimestampRow](ctx, db, `
		SELECT followee_id, created_at
		FROM follows
		WHERE follower_id = $1 AND followee_id = ANY($2::bigint[])`,
		followerID, followeeIDs)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		result[row.FolloweeID] = row.CreatedAt
	}
	return result, nil
}

func (r *FollowRepo) GetFollowers(userID int64, page, pageSize int) ([]model.User, int64, error) {
	ctx := context.Background()
	count, err := selectRow[followCountRow](ctx, DB, `
		SELECT count(*)::bigint AS count FROM follows WHERE followee_id = $1`, userID)
	if err != nil {
		return nil, 0, err
	}

	followerRows, err := selectRows[followerIDRow](ctx, DB, `
		SELECT follower_id
		FROM follows
		WHERE followee_id = $1
		ORDER BY created_at DESC
		OFFSET $2 LIMIT $3`, userID, (page-1)*pageSize, pageSize)
	if err != nil {
		return nil, 0, err
	}
	if len(followerRows) == 0 {
		return []model.User{}, count.Count, nil
	}

	followerIDs := make([]int64, len(followerRows))
	for index, row := range followerRows {
		followerIDs[index] = row.FollowerID
	}
	users, err := loadUsers(ctx, DB, followerIDs)
	if err != nil {
		return nil, 0, err
	}

	ordered := make([]model.User, 0, len(followerIDs))
	for _, followerID := range followerIDs {
		user, ok := users[followerID]
		if !ok {
			continue
		}
		ordered = append(ordered, *user)
	}
	return ordered, count.Count, nil
}

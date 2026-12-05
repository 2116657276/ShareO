package repository

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/zhoujianlin/ShareO/internal/model"
	"github.com/zhoujianlin/ShareO/internal/repository/sqlcgen"
)

type UserRepo struct{}

func NewUserRepo() *UserRepo { return &UserRepo{} }

func copyPersistedUser(dst, src *model.User) {
	dst.ID = src.ID
	dst.Username = src.Username
	dst.PasswordHash = src.PasswordHash
	dst.Email = src.Email
	dst.AvatarURL = src.AvatarURL
	dst.Bio = src.Bio
	dst.Role = src.Role
	dst.Status = src.Status
	dst.IsBot = src.IsBot
	dst.SessionVersion = src.SessionVersion
	dst.CreatedAt = src.CreatedAt
	dst.UpdatedAt = src.UpdatedAt
}

func (r *UserRepo) Create(user *model.User) error {
	role := user.Role
	if role == "" {
		role = model.RoleUser
	}
	status := user.Status
	if status == 0 {
		status = model.UserStatusActive
	}
	sessionVersion := user.SessionVersion
	if sessionVersion <= 0 {
		sessionVersion = 1
	}

	created, err := selectRow[model.User](context.Background(), DB, `
		INSERT INTO users (
			username, password_hash, email, avatar_url, bio, role, status, is_bot, session_version
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		RETURNING *`,
		user.Username, user.PasswordHash, user.Email, user.AvatarURL, user.Bio,
		role, status, user.IsBot, sessionVersion,
	)
	if err != nil {
		return err
	}
	copyPersistedUser(user, created)
	return nil
}

func (r *UserRepo) FindByID(id int64) (*model.User, error) {
	user, err := selectRow[model.User](context.Background(), DB, `
		SELECT * FROM users WHERE id = $1`, id)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return user, err
}

func (r *UserRepo) GetSessionVersion(ctx context.Context, userID int64) (int64, error) {
	if DB == nil {
		return 0, errors.New("database not initialized")
	}
	queries := sqlcgen.New(DB)
	version, err := queries.GetUserSessionVersion(ctx, userID)
	if errors.Is(err, ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if version <= 0 {
		return 1, nil
	}
	return version, nil
}

func (r *UserRepo) BumpSessionVersion(ctx context.Context, userID int64) error {
	queries := sqlcgen.New(DB)
	rows, err := queries.BumpUserSessionVersion(ctx, userID)
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrNotFound
	}
	return nil
}

func (r *UserRepo) UpdatePasswordAndBumpSession(ctx context.Context, userID int64, passwordHash string) error {
	return pgx.BeginFunc(ctx, DB, func(tx pgx.Tx) error {
		queries := sqlcgen.New(tx)
		rows, err := queries.UpdateUserPasswordAndBumpSession(ctx, sqlcgen.UpdateUserPasswordAndBumpSessionParams{
			UserID:       userID,
			PasswordHash: passwordHash,
		})
		if err != nil {
			return err
		}
		if rows == 0 {
			return ErrNotFound
		}
		return nil
	})
}

func (r *UserRepo) FindByUsername(username string) (*model.User, error) {
	user, err := selectRow[model.User](context.Background(), DB, `
		SELECT * FROM users WHERE username = $1`, username)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return user, err
}

func (r *UserRepo) Update(user *model.User) error {
	if user.ID == 0 {
		return r.Create(user)
	}

	updated, err := selectRow[model.User](context.Background(), DB, `
		UPDATE users
		SET username = $2,
			password_hash = $3,
			email = $4,
			avatar_url = $5,
			bio = $6,
			role = $7,
			status = $8,
			is_bot = $9,
			session_version = $10
		WHERE id = $1
		RETURNING *`,
		user.ID, user.Username, user.PasswordHash, user.Email, user.AvatarURL, user.Bio,
		user.Role, user.Status, user.IsBot, user.SessionVersion,
	)
	if err != nil {
		return err
	}
	copyPersistedUser(user, updated)
	return nil
}

func (r *UserRepo) List(page, pageSize int, role string, status *int) ([]model.User, int64, error) {
	ctx := context.Background()
	var statusFilter any
	if status != nil {
		statusFilter = int64(*status)
	}

	count, err := selectRow[userCountRow](ctx, DB, `
		SELECT COUNT(*)::bigint AS total
		FROM users
		WHERE ($1 = '' OR role = $1)
			AND ($2::bigint IS NULL OR status = $2)`,
		role, statusFilter,
	)
	if err != nil {
		return nil, 0, err
	}

	offset := (page - 1) * pageSize
	users, err := selectRows[model.User](ctx, DB, `
		SELECT *
		FROM users
		WHERE ($1 = '' OR role = $1)
			AND ($2::bigint IS NULL OR status = $2)
		ORDER BY created_at DESC
		LIMIT $3 OFFSET $4`,
		role, statusFilter, pageSize, offset,
	)
	return users, count.Total, err
}

func (r *UserRepo) UpdateStatus(id int64, status int8) error {
	tag, err := DB.Exec(context.Background(), `
		UPDATE users
		SET status = $2,
			session_version = COALESCE(session_version, 0) + 1
		WHERE id = $1`,
		id, status,
	)
	return requireAffected(tag, err)
}

func (r *UserRepo) CountByRole(role string) int64 {
	count, err := selectRow[userCountRow](context.Background(), DB, `
		SELECT COUNT(*)::bigint AS total FROM users WHERE role = $1`, role)
	if err != nil {
		slog.Warn("failed to count users by role", "role", role, "err", err)
		return 0
	}
	return count.Total
}

func (r *UserRepo) CountByStatus(status int8) int64 {
	count, err := selectRow[userCountRow](context.Background(), DB, `
		SELECT COUNT(*)::bigint AS total FROM users WHERE status = $1`, status)
	if err != nil {
		slog.Warn("failed to count users by status", "status", status, "err", err)
		return 0
	}
	return count.Total
}

func (r *UserRepo) UpdateFields(id int64, updates map[string]interface{}) error {
	if len(updates) == 0 {
		return nil
	}

	allowedFields := map[string]struct{}{
		"avatar_url": {},
		"bio":        {},
		"email":      {},
	}
	for field := range updates {
		if _, ok := allowedFields[field]; !ok {
			return fmt.Errorf("unsupported user update field %q", field)
		}
	}

	assignments := make([]string, 0, len(updates))
	args := make([]any, 0, len(updates)+1)
	args = append(args, id)
	for _, field := range []string{"email", "bio", "avatar_url"} {
		value, ok := updates[field]
		if !ok {
			continue
		}
		args = append(args, value)
		assignments = append(assignments, fmt.Sprintf("%s = $%d", field, len(args)))
	}

	statement := "UPDATE users SET " + strings.Join(assignments, ", ") + " WHERE id = $1"
	_, err := DB.Exec(context.Background(), statement, args...)
	return err
}

func (r *UserRepo) GetFollowCounts(userID int64) (following, followers int64) {
	ctx := context.Background()
	if err := DB.QueryRow(ctx, `
		SELECT COUNT(*)::bigint FROM follows WHERE follower_id = $1`, userID,
	).Scan(&following); err != nil {
		slog.Warn("failed to count following", "user_id", userID, "err", err)
	}
	if err := DB.QueryRow(ctx, `
		SELECT COUNT(*)::bigint FROM follows WHERE followee_id = $1`, userID,
	).Scan(&followers); err != nil {
		slog.Warn("failed to count followers", "user_id", userID, "err", err)
	}
	return following, followers
}

type userCountRow struct {
	Total int64 `db:"total"`
}

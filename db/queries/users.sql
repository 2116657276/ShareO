-- name: GetUserSessionVersion :one
SELECT COALESCE(session_version, 1)::bigint AS session_version
FROM users
WHERE id = sqlc.arg(user_id)::bigint;

-- name: BumpUserSessionVersion :execrows
UPDATE users
SET session_version = COALESCE(session_version, 0) + 1
WHERE id = sqlc.arg(user_id)::bigint;

-- name: UpdateUserPasswordAndBumpSession :execrows
UPDATE users
SET password_hash = sqlc.arg(password_hash),
    session_version = COALESCE(session_version, 0) + 1
WHERE id = sqlc.arg(user_id)::bigint;

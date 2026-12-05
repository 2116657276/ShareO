-- name: IsApprovedImage :one
SELECT COALESCE(EXISTS (
    SELECT 1 FROM post_images AS image
    JOIN posts AS post ON post.id = image.post_id
    WHERE image.image_url = sqlc.arg(image_url) AND post.status = 'approved' AND post.is_deleted = 0
) OR EXISTS (
    SELECT 1 FROM upload_artifacts AS artifact
    JOIN posts AS post ON post.id = artifact.post_id
    WHERE artifact.object_key = sqlc.arg(object_key) AND post.status = 'approved' AND post.is_deleted = 0
), false)::boolean AS visible;

-- name: VisiblePostIDs :many
SELECT id FROM posts
WHERE id = ANY(sqlc.arg(post_ids)::bigint[]) AND status = 'approved' AND is_deleted = 0;

-- name: LockVisiblePostIDs :many
SELECT id FROM posts
WHERE id = ANY(sqlc.arg(post_ids)::bigint[]) AND status = 'approved' AND is_deleted = 0
ORDER BY id FOR SHARE;

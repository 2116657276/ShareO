//go:build integration

package repository

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/zhoujianlin/ShareO/internal/model"
)

func TestCommentSoftDeleteLeafKeepsPostCountConsistent(t *testing.T) {
	db := openChatIntegrationDB(t)
	previous := DB
	DB = db
	t.Cleanup(func() { DB = previous })

	ctx := context.Background()
	user := insertIntegrationUser(t, ctx, db, model.User{
		Username: fmt.Sprintf("comment_leaf_it_%d", time.Now().UnixNano()), PasswordHash: "test", Status: model.UserStatusActive,
	})
	t.Cleanup(func() { cleanupIntegrationRows(t, db, "DELETE FROM users WHERE id = $1", user.ID) })
	post := insertIntegrationPost(t, ctx, db, model.Post{
		UserID: user.ID, Content: "post with two leaf comments", Status: model.StatusApproved,
	})
	t.Cleanup(func() {
		cleanupIntegrationRows(t, db, "DELETE FROM comments WHERE post_id = $1", post.ID)
		cleanupIntegrationRows(t, db, "DELETE FROM posts WHERE id = $1", post.ID)
	})

	repo := NewCommentRepo()
	leaf := &model.Comment{PostID: post.ID, UserID: user.ID, Content: "first leaf"}
	other := &model.Comment{PostID: post.ID, UserID: user.ID, Content: "second leaf"}
	for _, comment := range []*model.Comment{leaf, other} {
		if err := repo.Create(comment); err != nil {
			t.Fatal(err)
		}
	}
	// The two independent ID sequences can coincide for the first insert.
	if leaf.ID == post.ID {
		leaf, other = other, leaf
	}

	var before, after int
	if err := db.QueryRow(ctx, "SELECT comment_count FROM posts WHERE id = $1", post.ID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if before != 2 {
		t.Fatalf("post comment count before delete=%d, want 2", before)
	}
	if err := repo.SoftDelete(leaf.ID, user.ID); err != nil {
		t.Fatalf("soft delete comment %d on post %d: %v", leaf.ID, post.ID, err)
	}
	var deleted, otherDeleted int8
	if err := db.QueryRow(ctx, `SELECT leaf.is_deleted, other.is_deleted
		FROM comments AS leaf CROSS JOIN comments AS other
		WHERE leaf.id = $1 AND other.id = $2`, leaf.ID, other.ID).Scan(&deleted, &otherDeleted); err != nil {
		t.Fatal(err)
	}
	if deleted != 1 || otherDeleted != 0 {
		t.Fatalf("leaf is_deleted=%d, other is_deleted=%d, want 1 and 0", deleted, otherDeleted)
	}
	if err := db.QueryRow(ctx, "SELECT comment_count FROM posts WHERE id = $1", post.ID).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before-1 {
		t.Fatalf("post comment count after delete=%d, want %d", after, before-1)
	}
}

func TestCommentParentBoundaryAndCascadeKeepCountConsistent(t *testing.T) {
	db := openChatIntegrationDB(t)
	previous := DB
	DB = db
	t.Cleanup(func() { DB = previous })

	ctx := context.Background()
	stamp := time.Now().UnixNano()
	user := insertIntegrationUser(t, ctx, db, model.User{
		Username: fmt.Sprintf("comment_it_%d", stamp), PasswordHash: "test", Status: model.UserStatusActive,
	})
	posts := []*model.Post{
		insertIntegrationPost(t, ctx, db, model.Post{
			UserID: user.ID, Content: "post one", Status: model.StatusApproved,
		}),
		insertIntegrationPost(t, ctx, db, model.Post{
			UserID: user.ID, Content: "post two", Status: model.StatusApproved,
		}),
	}
	t.Cleanup(func() {
		cleanupIntegrationRows(t, db, "DELETE FROM comments WHERE post_id = ANY($1::bigint[])",
			[]int64{posts[0].ID, posts[1].ID})
		cleanupIntegrationRows(t, db, "DELETE FROM posts WHERE id = ANY($1::bigint[])",
			[]int64{posts[0].ID, posts[1].ID})
		cleanupIntegrationRows(t, db, "DELETE FROM users WHERE id = $1", user.ID)
	})

	repo := NewCommentRepo()
	parent := &model.Comment{PostID: posts[0].ID, UserID: user.ID, Content: "parent"}
	if err := repo.Create(parent); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, "UPDATE posts SET status = $2 WHERE id = $1", posts[0].ID, model.StatusPending); err != nil {
		t.Fatal(err)
	}
	comments, total, err := repo.FindByPostIDForUser(posts[0].ID, 1, 20, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(comments) != 0 || total != 0 {
		t.Fatalf("comments for a pending post remained visible: len=%d total=%d", len(comments), total)
	}
	if _, err := db.Exec(ctx, "UPDATE posts SET status = $2 WHERE id = $1", posts[0].ID, model.StatusApproved); err != nil {
		t.Fatal(err)
	}
	otherPostComment := &model.Comment{PostID: posts[1].ID, UserID: user.ID, Content: "other"}
	if err := repo.Create(otherPostComment); err != nil {
		t.Fatal(err)
	}
	if found, err := repo.FindVisibleTopLevelForPost(ctx, posts[0].ID, otherPostComment.ID); err != nil {
		t.Fatal(err)
	} else if found != nil {
		t.Fatalf("cross-post parent accepted: %+v", found)
	}

	child := &model.Comment{PostID: posts[0].ID, UserID: user.ID, ParentID: &parent.ID, Content: "child"}
	if err := repo.Create(child); err != nil {
		t.Fatal(err)
	}
	if err := repo.SoftDelete(parent.ID, user.ID); err != nil {
		t.Fatal(err)
	}
	var storedChild struct {
		IsDeleted int8 `db:"is_deleted"`
	}
	if err := db.QueryRow(ctx, "SELECT is_deleted FROM comments WHERE id = $1", child.ID).
		Scan(&storedChild.IsDeleted); err != nil {
		t.Fatal(err)
	}
	if storedChild.IsDeleted != 1 {
		t.Fatalf("child was not cascaded: %+v", storedChild)
	}
	var post struct {
		CommentCount int `db:"comment_count"`
	}
	if err := db.QueryRow(ctx, "SELECT comment_count FROM posts WHERE id = $1", posts[0].ID).
		Scan(&post.CommentCount); err != nil {
		t.Fatal(err)
	}
	if post.CommentCount != 0 {
		t.Fatalf("post comment count=%d, want 0", post.CommentCount)
	}
}

//go:build integration

package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zhoujianlin/ShareO/internal/model"
)

func openChatIntegrationDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SHAREO_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set SHAREO_TEST_POSTGRES_DSN to a migrated disposable *_test database")
	}
	poolConfig, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	databaseName := poolConfig.ConnConfig.Database
	if !strings.HasSuffix(databaseName, "_test") {
		t.Fatalf("refusing integration test database %q: name must end in _test", databaseName)
	}
	ctx := context.Background()
	db, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Ping(ctx); err != nil {
		db.Close()
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db
}

type tableNameRow struct {
	TableName string `db:"table_name"`
}

type countRow struct {
	Count int64 `db:"count"`
}

func insertIntegrationUser(t *testing.T, ctx context.Context, db *pgxpool.Pool, user model.User) *model.User {
	t.Helper()
	if err := db.QueryRow(ctx, `
		INSERT INTO users (username, password_hash, status)
		VALUES ($1, $2, $3)
		RETURNING id`,
		user.Username, user.PasswordHash, user.Status,
	).Scan(&user.ID); err != nil {
		t.Fatal(err)
	}
	return &user
}

func insertIntegrationPost(t *testing.T, ctx context.Context, db *pgxpool.Pool, post model.Post) *model.Post {
	t.Helper()
	if err := db.QueryRow(ctx, `
		INSERT INTO posts (user_id, content, status)
		VALUES ($1, $2, $3)
		RETURNING id`,
		post.UserID, post.Content, post.Status,
	).Scan(&post.ID); err != nil {
		t.Fatal(err)
	}
	return &post
}

func loadIntegrationBot(t *testing.T, ctx context.Context, db *pgxpool.Pool) *model.User {
	t.Helper()
	bot, err := selectRow[model.User](ctx, db, `
		SELECT id, username, is_bot FROM users WHERE username = $1 AND is_bot = 1`,
		model.ShareOBotUsername,
	)
	if err != nil {
		t.Fatal(err)
	}
	return bot
}

func cleanupIntegrationRows(t *testing.T, db *pgxpool.Pool, statement string, args ...any) {
	t.Helper()
	if _, err := db.Exec(context.Background(), statement, args...); err != nil {
		t.Errorf("integration cleanup failed: %v", err)
	}
}

func TestLightweightBaselineSchema(t *testing.T) {
	db := openChatIntegrationDB(t)
	ctx := context.Background()
	expected := []string{
		"bot_replies", "bot_task_outbox", "comment_likes", "comments", "conversation_members",
		"conversations", "favorites", "follows", "likes", "messages", "notifications", "post_images",
		"posts", "r2_usage", "system_logs", "upload_artifacts", "upload_cleanup_tasks", "users",
	}
	tableRows, err := selectRows[tableNameRow](ctx, db, `SELECT table_name FROM information_schema.tables
		WHERE table_schema = 'public' AND table_type = 'BASE TABLE'`)
	if err != nil {
		t.Fatal(err)
	}
	tables := make([]string, len(tableRows))
	for i := range tableRows {
		tables[i] = tableRows[i].TableName
	}
	sort.Strings(tables)
	if !reflect.DeepEqual(tables, expected) {
		t.Fatalf("business tables = %v, want %v", tables, expected)
	}

	removedColumns := map[string][]string{
		"posts":         {"favorite_count", "share_count", "is_repost", "repost_of_id", "repost_text"},
		"conversations": {"type", "title", "owner_id"},
	}
	for table, columns := range removedColumns {
		count, err := selectRow[countRow](ctx, db, `SELECT COUNT(*) AS count FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = $1 AND column_name = ANY($2::text[])`, table, columns)
		if err != nil {
			t.Fatal(err)
		}
		if count.Count != 0 {
			t.Fatalf("%s still contains %d removed columns", table, count.Count)
		}
	}
	botCount, err := selectRow[countRow](ctx, db, `
		SELECT COUNT(*) AS count FROM users
		WHERE username = $1 AND is_bot = 1 AND status = $2`,
		model.ShareOBotUsername, model.UserStatusActive,
	)
	if err != nil {
		t.Fatal(err)
	}
	if botCount.Count != 1 {
		t.Fatalf("fixed bot count=%d err=%v", botCount.Count, err)
	}
	users, err := NewChatRepo(db).SearchActiveUsers(ctx, model.ShareOBotUsername, 0, 10)
	if err != nil || len(users) != 1 || users[0].IsBot == 0 {
		t.Fatalf("bot search result=%v err=%v", users, err)
	}
}

func TestFavoriteRepoIsPrivateIdempotentAndFiltersInvisiblePosts(t *testing.T) {
	db := openChatIntegrationDB(t)
	previous := DB
	DB = db
	t.Cleanup(func() { DB = previous })

	ctx := context.Background()
	stamp := time.Now().UnixNano()
	owner := insertIntegrationUser(t, ctx, db, model.User{
		Username: fmt.Sprintf("fav_owner_%d", stamp), PasswordHash: "test", Status: model.UserStatusActive,
	})
	viewer := insertIntegrationUser(t, ctx, db, model.User{
		Username: fmt.Sprintf("fav_viewer_%d", stamp), PasswordHash: "test", Status: model.UserStatusActive,
	})
	posts := []*model.Post{
		insertIntegrationPost(t, ctx, db, model.Post{
			UserID: owner.ID, Content: "可见收藏", Status: model.StatusApproved,
		}),
		insertIntegrationPost(t, ctx, db, model.Post{
			UserID: owner.ID, Content: "不可见收藏", Status: model.StatusRejected,
		}),
	}
	t.Cleanup(func() {
		cleanupIntegrationRows(t, db, "DELETE FROM favorites WHERE user_id = ANY($1::bigint[])",
			[]int64{owner.ID, viewer.ID})
		cleanupIntegrationRows(t, db, "DELETE FROM posts WHERE id = ANY($1::bigint[])",
			[]int64{posts[0].ID, posts[1].ID})
		cleanupIntegrationRows(t, db, "DELETE FROM users WHERE id = ANY($1::bigint[])",
			[]int64{owner.ID, viewer.ID})
	})

	repo := NewFavoriteRepo()
	for _, post := range posts {
		if err := repo.Ensure(ctx, viewer.ID, post.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.Ensure(ctx, viewer.ID, posts[0].ID); err != nil {
		t.Fatal(err)
	}
	list, total, err := repo.ListVisible(ctx, viewer.ID, 1, 20)
	if err != nil || total != 1 || len(list) != 1 || list[0].ID != posts[0].ID {
		t.Fatalf("visible favorites=%v total=%d err=%v", list, total, err)
	}
	otherList, otherTotal, err := repo.ListVisible(ctx, owner.ID, 1, 20)
	if err != nil || otherTotal != 0 || len(otherList) != 0 {
		t.Fatalf("other user's favorites leaked: list=%v total=%d err=%v", otherList, otherTotal, err)
	}
}

func TestBotReplyIsAtomicIdempotentAndFiltersCitations(t *testing.T) {
	db := openChatIntegrationDB(t)
	ctx := context.Background()
	repo := NewChatRepo(db)
	stamp := time.Now().UnixNano()
	user := insertIntegrationUser(t, ctx, db, model.User{
		Username: fmt.Sprintf("bot_it_%d", stamp), PasswordHash: "test", Status: model.UserStatusActive,
	})
	bot := loadIntegrationBot(t, ctx, db)
	posts := []*model.Post{
		insertIntegrationPost(t, ctx, db, model.Post{
			UserID: user.ID, Content: "可引用正文", Status: model.StatusApproved,
		}),
		insertIntegrationPost(t, ctx, db, model.Post{
			UserID: user.ID, Content: "不可引用正文", Status: model.StatusRejected,
		}),
	}
	conversation, err := repo.EnsureDM(ctx, user.ID, bot.ID)
	if err != nil {
		t.Fatal(err)
	}
	source := &model.Message{ConversationID: conversation.ID, SenderID: user.ID, Content: "怎么拍？"}
	if err := repo.CreateMessage(ctx, source); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupIntegrationRows(t, db, "DELETE FROM bot_replies WHERE source_message_id = $1", source.ID)
		cleanupIntegrationRows(t, db, "DELETE FROM messages WHERE conversation_id = $1", conversation.ID)
		cleanupIntegrationRows(t, db, "DELETE FROM conversation_members WHERE conversation_id = $1", conversation.ID)
		cleanupIntegrationRows(t, db, "DELETE FROM conversations WHERE id = $1", conversation.ID)
		cleanupIntegrationRows(t, db, "DELETE FROM posts WHERE id = ANY($1::bigint[])",
			[]int64{posts[0].ID, posts[1].ID})
		cleanupIntegrationRows(t, db, "DELETE FROM users WHERE id = $1", user.ID)
	})

	reply, created, err := repo.CreateBotReply(ctx, source.ID, conversation.ID, "使用三脚架。", []model.BotCitation{
		{PostID: posts[0].ID, ChunkID: fmt.Sprintf("%d:0", posts[0].ID)},
		{PostID: posts[1].ID, ChunkID: fmt.Sprintf("%d:0", posts[1].ID)},
		{PostID: posts[0].ID, ChunkID: "999:0"},
	})
	if err != nil || !created {
		t.Fatalf("first bot reply=%v created=%v err=%v", reply, created, err)
	}
	var meta model.MessageMeta
	if reply.Meta == nil || json.Unmarshal([]byte(*reply.Meta), &meta) != nil {
		t.Fatalf("reply meta=%v", reply.Meta)
	}
	if len(meta.Citations) != 1 || meta.Citations[0].PostID != posts[0].ID {
		t.Fatalf("filtered citations=%v", meta.Citations)
	}

	duplicate, created, err := repo.CreateBotReply(ctx, source.ID, conversation.ID, "重复内容", nil)
	if err != nil || created || duplicate.ID != reply.ID || duplicate.Content != reply.Content {
		t.Fatalf("duplicate=%v created=%v err=%v", duplicate, created, err)
	}
	replyCount, err := selectRow[countRow](ctx, db,
		"SELECT COUNT(*) AS count FROM bot_replies WHERE source_message_id = $1", source.ID)
	if err != nil {
		t.Fatal(err)
	}
	if replyCount.Count != 1 {
		t.Fatalf("bot reply idempotency rows=%d", replyCount.Count)
	}
}

func TestBotTaskOutboxIsWrittenWithMessageAndCanBeReplayed(t *testing.T) {
	db := openChatIntegrationDB(t)
	ctx := context.Background()
	repo := NewChatRepo(db)
	stamp := time.Now().UnixNano()
	user := insertIntegrationUser(t, ctx, db, model.User{
		Username: fmt.Sprintf("outbox_it_%d", stamp), PasswordHash: "test", Status: model.UserStatusActive,
	})
	bot := loadIntegrationBot(t, ctx, db)
	conversation, err := repo.EnsureDM(ctx, user.ID, bot.ID)
	if err != nil {
		t.Fatal(err)
	}
	message := &model.Message{ConversationID: conversation.ID, SenderID: user.ID, Content: "outbox"}
	if err := repo.CreateMessageWithBotTask(ctx, message, true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupIntegrationRows(t, db, "DELETE FROM bot_task_outbox WHERE message_id = $1", message.ID)
		cleanupIntegrationRows(t, db, "DELETE FROM messages WHERE conversation_id = $1", conversation.ID)
		cleanupIntegrationRows(t, db, "DELETE FROM conversation_members WHERE conversation_id = $1", conversation.ID)
		cleanupIntegrationRows(t, db, "DELETE FROM conversations WHERE id = $1", conversation.ID)
		cleanupIntegrationRows(t, db, "DELETE FROM users WHERE id = $1", user.ID)
	})

	task, err := selectRow[model.BotTaskOutbox](ctx, db,
		"SELECT * FROM bot_task_outbox WHERE message_id = $1", message.ID)
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != "pending" || task.ConversationID != conversation.ID {
		t.Fatalf("outbox task=%+v", task)
	}
	if err := repo.MarkBotTaskFailed(ctx, task.ID, "redis down"); err != nil {
		t.Fatal(err)
	}
	if err := repo.MarkBotTaskPublished(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	task, err = selectRow[model.BotTaskOutbox](ctx, db,
		"SELECT * FROM bot_task_outbox WHERE id = $1", task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != "published" || task.Attempts != 1 {
		t.Fatalf("replayed task=%+v", task)
	}
	checkDue := func(want bool) {
		t.Helper()
		rows, err := repo.ListPendingBotTasks(ctx, 100)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, r := range rows {
			if r.ID == task.ID {
				found = true
			}
		}
		if found != want {
			t.Fatalf("published task due=%v want %v", found, want)
		}
	}
	checkDue(false)
	if _, err := db.Exec(ctx, "UPDATE bot_task_outbox SET published_at=NOW()-interval '3 minutes',next_attempt_at=NOW()-interval '1 minute' WHERE id=$1", task.ID); err != nil {
		t.Fatal(err)
	}
	checkDue(true)
	if err := repo.MarkBotTaskPublished(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	checkDue(false)
	if err := repo.MarkBotTaskDropped(ctx, message.ID, "test"); err != nil {
		t.Fatal(err)
	}
	if err := repo.MarkBotTaskPublished(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	var final string
	if err := db.QueryRow(ctx, "SELECT status FROM bot_task_outbox WHERE id=$1", task.ID).Scan(&final); err != nil || final != "dropped" {
		t.Fatalf("terminal state=%q err=%v", final, err)
	}

}

func TestChatRepositoryIntegration(t *testing.T) {
	db := openChatIntegrationDB(t)
	ctx := context.Background()
	repo := NewChatRepo(db)
	stamp := time.Now().UnixNano()
	users := []*model.User{
		insertIntegrationUser(t, ctx, db, model.User{
			Username: fmt.Sprintf("chat_it_%d_a", stamp), PasswordHash: "test", Status: model.UserStatusActive,
		}),
		insertIntegrationUser(t, ctx, db, model.User{
			Username: fmt.Sprintf("chat_it_%d_b", stamp), PasswordHash: "test", Status: model.UserStatusActive,
		}),
		insertIntegrationUser(t, ctx, db, model.User{
			Username: fmt.Sprintf("chat_it_%d_c", stamp), PasswordHash: "test", Status: model.UserStatusActive,
		}),
	}
	userIDs := []int64{users[0].ID, users[1].ID, users[2].ID}
	dmKeyValue := dmKey(users[0].ID, users[1].ID)
	t.Cleanup(func() {
		cleanupIntegrationRows(t, db, "DELETE FROM messages WHERE sender_id = ANY($1::bigint[])", userIDs)
		cleanupIntegrationRows(t, db, "DELETE FROM conversation_members WHERE user_id = ANY($1::bigint[])", userIDs)
		cleanupIntegrationRows(t, db, "DELETE FROM conversations WHERE dm_key = $1", dmKeyValue)
		cleanupIntegrationRows(t, db, "DELETE FROM users WHERE id = ANY($1::bigint[])", userIDs)
	})

	// Concurrent creation must converge on one DM with both members.
	const workers = 8
	ids := make(chan int64, workers)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conv, err := repo.EnsureDM(ctx, users[0].ID, users[1].ID)
			if err != nil {
				errs <- err
				return
			}
			ids <- conv.ID
		}()
	}
	wg.Wait()
	close(ids)
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	var dmID int64
	for id := range ids {
		if dmID == 0 {
			dmID = id
		}
		if id != dmID {
			t.Fatalf("EnsureDM returned multiple IDs: %d and %d", dmID, id)
		}
	}
	memberCount, err := selectRow[countRow](ctx, db,
		"SELECT COUNT(*) AS count FROM conversation_members WHERE conversation_id = $1", dmID)
	if err != nil {
		t.Fatal(err)
	}
	if memberCount.Count != 2 {
		t.Fatalf("DM member count=%d", memberCount.Count)
	}

	first := &model.Message{ConversationID: dmID, SenderID: users[0].ID, Content: "first"}
	second := &model.Message{ConversationID: dmID, SenderID: users[1].ID, Content: "second"}
	if err := repo.CreateMessage(ctx, first); err != nil {
		t.Fatal(err)
	}
	unread, err := repo.GetConversationUnreadCount(ctx, dmID, users[1].ID)
	if err != nil || unread != 1 {
		t.Fatalf("exact unread=%d want=1 err=%v", unread, err)
	}
	if err := repo.CreateMessage(ctx, second); err != nil {
		t.Fatal(err)
	}
	if err := repo.UpdateReadMarker(ctx, dmID, users[0].ID, second.ID); err != nil {
		t.Fatal(err)
	}
	if err := repo.UpdateReadMarker(ctx, dmID, users[0].ID, first.ID); err != nil {
		t.Fatal(err)
	}
	var marker struct {
		LastReadMessageID int64 `db:"last_read_message_id"`
	}
	if err := db.QueryRow(ctx, `
		SELECT last_read_message_id FROM conversation_members
		WHERE conversation_id = $1 AND user_id = $2`,
		dmID, users[0].ID,
	).Scan(&marker.LastReadMessageID); err != nil || marker.LastReadMessageID != second.ID {
		t.Fatalf("read marker regressed to %d, want %d, err=%v", marker.LastReadMessageID, second.ID, err)
	}
	after, err := repo.GetMessages(ctx, dmID, 0, first.ID, 10)
	if err != nil || len(after) != 1 || after[0].ID != second.ID {
		t.Fatalf("after ordering=%v err=%v", after, err)
	}

	// A sender removed between authorization and insert must roll the message back.
	if _, err := db.Exec(ctx,
		"DELETE FROM conversation_members WHERE conversation_id = $1 AND user_id = $2",
		dmID, users[0].ID,
	); err != nil {
		t.Fatal(err)
	}
	rolledBack := &model.Message{ConversationID: dmID, SenderID: users[0].ID, Content: "must rollback"}
	if err := repo.CreateMessage(ctx, rolledBack); err == nil {
		t.Fatal("expected message transaction to fail without sender membership")
	}
	rolledBackCount, err := selectRow[countRow](ctx, db,
		"SELECT COUNT(*) AS count FROM messages WHERE conversation_id = $1 AND content = $2",
		dmID, rolledBack.Content,
	)
	if err != nil {
		t.Fatal(err)
	}
	if rolledBackCount.Count != 0 {
		t.Fatal("failed message transaction left a message behind")
	}

	fkCount, err := selectRow[countRow](ctx, db, `SELECT COUNT(*) AS count FROM information_schema.table_constraints
		WHERE constraint_schema = current_schema() AND constraint_type = 'FOREIGN KEY'
		AND table_name IN ('conversation_members', 'messages')`)
	if err != nil {
		t.Fatal(err)
	}
	if fkCount.Count != 4 {
		t.Fatalf("baseline chat constraints=%d", fkCount.Count)
	}
}

func TestMaterializedUnreadConsistencyAndDeadlockFreedom(t *testing.T) {
	db := openChatIntegrationDB(t)
	ctx := context.Background()
	repo := NewChatRepo(db)

	alice := insertIntegrationUser(t, ctx, db, model.User{Username: fmt.Sprintf("u_mat_a_%d", time.Now().UnixNano()), PasswordHash: "x", Status: 1})
	bob := insertIntegrationUser(t, ctx, db, model.User{Username: fmt.Sprintf("u_mat_b_%d", time.Now().UnixNano()), PasswordHash: "x", Status: 1})
	conv, err := repo.EnsureDM(ctx, alice.ID, bob.ID)
	if err != nil {
		t.Fatal(err)
	}

	// Concurrent bidirectional sends + MarkRead under global lock order (must not deadlock or drift).
	var wg sync.WaitGroup
	errs := make(chan error, 40)
	for i := 0; i < 10; i++ {
		wg.Add(2)
		go func(n int) {
			defer wg.Done()
			msg := &model.Message{ConversationID: conv.ID, SenderID: alice.ID, Content: fmt.Sprintf("a-%d", n)}
			if err := repo.CreateMessage(ctx, msg); err != nil {
				errs <- err
				return
			}
			_ = repo.UpdateReadMarker(ctx, conv.ID, bob.ID, msg.ID)
		}(i)
		go func(n int) {
			defer wg.Done()
			msg := &model.Message{ConversationID: conv.ID, SenderID: bob.ID, Content: fmt.Sprintf("b-%d", n)}
			if err := repo.CreateMessage(ctx, msg); err != nil {
				errs <- err
				return
			}
			_ = repo.UpdateReadMarker(ctx, conv.ID, alice.ID, msg.ID)
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent chat op failed: %v", err)
	}

	// Shadow verification: materialized unread_count must match authoritative COUNT(*) with 0 drift.
	drifts, err := repo.VerifyMaterializedUnread(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(drifts) != 0 {
		t.Fatalf("materialized unread drift detected: %+v", drifts)
	}

	// Verify rollback toggle SHAREO_USE_MATERIALIZED_UNREAD=false returns identical count.
	matUnread, err := repo.GetUnreadCount(ctx, alice.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHAREO_USE_MATERIALIZED_UNREAD", "false")
	ReloadMaterializedUnreadConfig()
	t.Cleanup(ReloadMaterializedUnreadConfig)
	legacyUnread, err := repo.GetUnreadCount(ctx, alice.ID)
	if err != nil {
		t.Fatal(err)
	}
	if matUnread != legacyUnread {
		t.Fatalf("materialized=%d != legacy=%d", matUnread, legacyUnread)
	}
}

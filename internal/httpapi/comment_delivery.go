package httpapi

import (
	"context"
	"errors"
	"mcmods-cn-backend/internal/queue"
	"strconv"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/security"
)

const (
	commentReplyNoticeKind = "reply_mention"
	commentWatchNoticeKind = "comment_watch_reply"
	commentNoticeBody      = "打开评论查看回复"
)

// A comment, its watch counters and its durable delivery intents have one
// transaction boundary; no post-commit best-effort sender may lose an intent.
func enqueueCommentDeliveryNotificationsTx(ctx context.Context, tx pgx.Tx, actorID int64, publicID string, parentID *int64, directRecipientID int64, pendingWatches []pendingWatchNotification) error {
	// recordCommentWatchReplies locks and filters the watches in one query,
	// then returns nearest ancestors first. Direct replies take precedence.
	events := make([]queue.OutboxEntry, 0, len(pendingWatches)+1)
	add := func(recipient, watch int64) {
		event := notificationEvent{Action: "direct", RecipientID: recipient, ActorID: actorID, Kind: commentReplyNoticeKind, Title: "评论收到回复", Body: commentNoticeBody, SourceLocale: "zh-CN",
			Data: map[string]any{"commentId": publicID, "url": "/comments/" + publicID}}
		if watch > 0 {
			event.Action, event.Kind, event.Title = "comment_watch", commentWatchNoticeKind, "插眼的评论有了新回复"
			event.WatchID = watch
			event.Data["watchId"], event.Data["replyCount"] = watch, 1
		}
		events = append(events, queue.OutboxEntry{EventType: "notification." + event.Action, AggregateID: strconv.FormatInt(recipient, 10), Payload: event})
	}
	if parentID != nil && directRecipientID > 0 && directRecipientID != actorID {
		var blocked bool
		if err := tx.QueryRow(ctx, `select exists(select 1 from user_blocks where blocker_id=$1 and blocked_id=$2)`, directRecipientID, actorID).Scan(&blocked); err != nil {
			return err
		}
		if !blocked {
			add(directRecipientID, 0)
		}
	}
	seen := map[int64]bool{actorID: true, directRecipientID: true}
	for _, watch := range pendingWatches {
		if !watch.Muted && !seen[watch.RecipientID] {
			seen[watch.RecipientID] = true
			add(watch.RecipientID, watch.WatchID)
		}
	}
	if len(events) > 0 {
		return queue.EnqueueBatchTx(ctx, tx, notificationTaskCode, "user", events)
	}
	return nil
}

func commentNotificationRecipientAllowedTx(ctx context.Context, tx pgx.Tx, event notificationEvent) (bool, error) {
	commentID, _ := event.Data["commentId"].(string)
	var target commentTargetInfo
	err := tx.QueryRow(ctx, `select comment.target_type,comment.target_id,comment.target_version_id
		from comments comment join users author on author.id=comment.author_id
		join users recipient on recipient.id=$2
		where comment.public_id=$1 and comment.author_id=$3 and comment.status='published'
			and author.status='active' and recipient.status='active'
			and not exists(select 1 from user_blocks block where block.blocker_id=recipient.id and block.blocked_id=author.id)
		for share of comment,author,recipient`, commentID, event.RecipientID, event.ActorID).
		Scan(&target.Type, &target.InternalID, &target.VersionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if event.Kind == commentWatchNoticeKind {
		var active bool
		err = tx.QueryRow(ctx, `select true from comment_watches w
            join comment_watch_replies r on r.watch_id=w.id join comments c on c.id=r.comment_id
            where w.id=$1 and w.user_id=$2 and c.public_id=$3 and w.status='active'
            and not w.muted_forever and (w.muted_until is null or w.muted_until<=clock_timestamp()) for share of w`, event.WatchID, event.RecipientID, commentID).Scan(&active)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	rules, err := resolveUsersRootPermissionsQuery(ctx, tx, []int64{event.RecipientID})
	if err != nil {
		return false, err
	}
	claims := security.Claims{Subject: event.RecipientID, PermissionRules: rules[event.RecipientID].Permissions}
	if claimsExplicitlyAllow(claims, "account.banned") {
		return false, nil
	}
	_, err = resolveCommentTargetByInternalWithQueryer(ctx, tx, target.Type, target.InternalID, target.VersionID, claims)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

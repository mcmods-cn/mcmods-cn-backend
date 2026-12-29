package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/mailer"
	"mcmods-cn-backend/internal/querycache"
	"mcmods-cn-backend/internal/queue"
)

const notificationTaskCode = "notifications"
const broadcastEmailBatchSize = 128

type notificationEvent struct {
	RequestID      int64             `json:"requestId,omitempty"`
	ReviewStatus   string            `json:"reviewStatus,omitempty"`
	ThroughUserID  int64             `json:"throughUserId,omitempty"`
	Generation     string            `json:"generation,omitempty"`
	MessageID      string            `json:"messageId,omitempty"`
	WatchID        int64             `json:"watchId,omitempty"`
	Action         string            `json:"action"`
	NotificationID int64             `json:"notificationId,omitempty"`
	AfterUserID    int64             `json:"afterUserId,omitempty"`
	RecipientID    int64             `json:"recipientId,omitempty"`
	ActorID        int64             `json:"actorId,omitempty"`
	Title          string            `json:"title,omitempty"`
	Body           string            `json:"body,omitempty"`
	Kind           string            `json:"kind,omitempty"`
	SourceLocale   string            `json:"sourceLocale,omitempty"`
	TemplateKey    string            `json:"templateKey,omitempty"`
	TemplateValues map[string]string `json:"templateValues,omitempty"`
	SendEmail      bool              `json:"sendEmail,omitempty"`
	Data           map[string]any    `json:"data,omitempty"`
}

type NotificationWorker struct {
	FrontendOrigin        string
	mailMu                sync.Mutex
	mailRevision          string
	cachedMailer          mailer.Mailer
	db                    *pgxpool.Pool
	queue                 *queue.Client
	fallback              config.SMTPConfig
	settingsEncryptionKey string
	previousSettingsKeys  []string
	cache                 *querycache.Cache
}

func NewNotificationWorker(db *pgxpool.Pool, queueClient *queue.Client, cache *querycache.Cache, fallback config.SMTPConfig, settingsEncryptionKey string, previous ...string) *NotificationWorker {
	return &NotificationWorker{db: db, queue: queueClient, cache: cache, fallback: fallback, settingsEncryptionKey: settingsEncryptionKey, previousSettingsKeys: append([]string(nil), previous...)}
}

func (worker *NotificationWorker) Start() error {
	if worker == nil || worker.queue == nil {
		return queue.ErrUnavailable
	}
	return worker.queue.SubscribeTask(notificationTaskCode, worker.handleEvent)
}

func (worker *NotificationWorker) handleEvent(ctx context.Context, raw []byte) error {
	var event notificationEvent
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&event); err != nil {
		return err
	}
	if err := ensureJSONEOF(decoder); err != nil {
		return err
	}
	switch event.Action {
	case "system":
		return worker.createSystemNotification(ctx, event)
	case "review_completion_batch":
		return pgx.BeginFunc(ctx, worker.db, func(tx pgx.Tx) error { return drainReviewPage(ctx, tx, event) })
	case "broadcast_email_batch":
		return worker.sendBroadcastEmailBatch(ctx, event.NotificationID, event.AfterUserID)
	case "direct":
		return worker.createDirectNotification(ctx, event)
	case "comment_watch":
		return worker.aggregateCommentWatchNotification(ctx, event)
	case "follow":
		return worker.aggregateFollowerNotification(ctx, event)
	case "email":
		if event.TemplateKey == "direct_message_email" {
			var sender, preview string
			err := worker.db.QueryRow(ctx, `select s.username,left(m.body,160) from direct_messages m
 join users s on s.id=m.sender_id and s.status='active' join users r on r.id=m.recipient_id and r.status='active' and r.email_verified
 join user_notification_settings prefs on prefs.user_id=r.id and prefs.email_enabled
 where m.public_id=$1 and m.recipient_id=$2 and m.read_at is null and not exists(
 select from user_blocks where (blocker_id=s.id and blocked_id=r.id) or (blocker_id=r.id and blocked_id=s.id))`, event.MessageID, event.RecipientID).Scan(&sender, &preview)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			event.TemplateValues = map[string]string{"sender": sender, "preview": preview}
		}
		return worker.dispatchEmail(ctx, event)
	default:
		return fmt.Errorf("unsupported notification action: %s", event.Action)
	}
}

func (worker *NotificationWorker) createSystemNotification(ctx context.Context, event notificationEvent) error {
	event.Title = strings.TrimSpace(event.Title)
	event.Body = strings.TrimSpace(event.Body)
	if event.Title == "" || event.Body == "" {
		return fmt.Errorf("system notification title and body are required")
	}
	if event.SourceLocale == "" {
		event.SourceLocale = "zh-CN"
	}
	rawData, _ := json.Marshal(event.Data)
	tx, err := worker.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	claimed, err := claimProcessedEventTx(ctx, tx, "notifications.system")
	if err != nil || !claimed {
		return err
	}
	var noticeID int64
	err = tx.QueryRow(
		ctx,
		`insert into notifications (recipient_id,kind,title,body,source_locale,data,source_event_id)
		 values (null,'system',$1,$2,$3,$4::jsonb,nullif($5,'')) on conflict(source_event_id) where source_event_id is not null do nothing returning id`,
		event.Title,
		event.Body,
		event.SourceLocale,
		string(rawData),
		queue.OperationIDFromContext(ctx),
	).Scan(&noticeID)
	if errors.Is(err, pgx.ErrNoRows) {
		return tx.Commit(ctx) // Remember a replay of a broadcast created by an older worker.
	}
	if err != nil {
		return err
	}
	if event.SendEmail {
		// Capture the audience's upper ID boundary and the original content once.
		sourceKey := "notice-" + strconv.FormatInt(noticeID, 10)
		if eventID := queue.OperationIDFromContext(ctx); eventID != "" {
			sourceKey = "event-" + eventID
		}
		if _, err = tx.Exec(ctx, `insert into broadcast_email_fanouts(notification_id,source_event_key,through_user_id,title,body)
			select $1,$2,coalesce(max(id),0),$3,$4 from users`, noticeID, sourceKey, event.Title, event.Body); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `insert into broadcast_mail_status(notification_id) values($1)`, noticeID); err != nil {
			return err
		}
		if err = enqueueBroadcastEmailBatchTx(ctx, tx, noticeID, 0); err != nil {
			return err
		}
	}
	var revision int64
	if err = tx.QueryRow(ctx, globalInboxRevisionSQL).Scan(&revision); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	worker.cache.BumpUnreadEpoch(ctx)
	publishUserBroadcast(worker.queue, 0, globalInboxHint(revision))
	return nil
}

func (worker *NotificationWorker) createDirectNotification(ctx context.Context, event notificationEvent) error {
	if event.RecipientID <= 0 || strings.TrimSpace(event.Kind) == "" {
		return fmt.Errorf("direct notification recipient and kind are required")
	}
	var templateVersion int
	var templateParams []byte
	if (event.Kind == "system" || event.Kind == commentReplyNoticeKind) && event.TemplateKey != "" {
		rendered, err := renderNotificationTemplate(ctx, worker.db, event.RecipientID, event.TemplateKey, event.TemplateValues)
		if err != nil {
			return err
		}
		event.Title, event.Body, event.SourceLocale = rendered.Title, rendered.Body, rendered.Locale
		templateVersion = rendered.Version
		templateParams, _ = json.Marshal(rendered.Values)
	}
	rawData, _ := json.Marshal(event.Data)
	tx, err := worker.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var notificationID int64
	if event.Kind == commentReplyNoticeKind {
		claimed, err := claimProcessedEventTx(ctx, tx, "notifications.comment_direct")
		if err != nil || !claimed {
			return err
		}
		allowed, err := commentNotificationRecipientAllowedTx(ctx, tx, event)
		if err != nil {
			return err
		}
		if !allowed {
			return tx.Commit(ctx)
		}
	}
	if err = tx.QueryRow(
		ctx,
		`insert into notifications (recipient_id,kind,title,body,source_locale,data,source_event_id,template_key,template_version,template_params)
		 values ($1,$2,$3,$4,$5,$6::jsonb,nullif($7,''),nullif($8,''),$9,coalesce($10::jsonb,'{}'::jsonb)) on conflict(source_event_id) where source_event_id is not null do nothing
		 returning id`,
		event.RecipientID,
		event.Kind,
		strings.TrimSpace(event.Title),
		strings.TrimSpace(event.Body),
		defaultString(event.SourceLocale, "zh-CN"),
		string(rawData),
		queue.OperationIDFromContext(ctx),
		event.TemplateKey,
		templateVersion,
		defaultString(string(templateParams), "{}"),
	).Scan(&notificationID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	if event.ActorID > 0 {
		if _, err = tx.Exec(ctx, `insert into notification_actors (notification_id, actor_id) values ($1, $2) on conflict do nothing`, notificationID, event.ActorID); err != nil {
			return err
		}
	}
	if event.SendEmail {
		if err = enqueueUserEmailTx(ctx, tx, event); err != nil {
			return err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	worker.cache.InvalidateUnread(ctx, event.RecipientID)
	worker.publishRealtime(event.RecipientID, "notification.created", map[string]any{"kind": event.Kind})
	return nil
}

func (worker *NotificationWorker) aggregateCommentWatchNotification(ctx context.Context, event notificationEvent) error {
	if event.RecipientID <= 0 {
		return fmt.Errorf("comment watch notification recipient is required")
	}
	if event.Data == nil {
		event.Data = map[string]any{}
	}
	if event.WatchID == 0 {
		switch value := event.Data["watchId"].(type) {
		case json.Number:
			event.WatchID, _ = value.Int64()
		case string:
			event.WatchID, _ = strconv.ParseInt(value, 10, 64)
		case int64:
			event.WatchID = value
		case int:
			event.WatchID = int64(value)
		}
	}
	if event.WatchID <= 0 {
		return errors.New("comment watch notification watch ID is required")
	}
	watchID := strconv.FormatInt(event.WatchID, 10)
	event.Data["watchId"] = event.WatchID
	event.Data["replyCount"] = 1
	tx, err := worker.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	claimed, err := claimProcessedEventTx(ctx, tx, "notifications.comment_watch")
	if err != nil || !claimed {
		return err
	}
	if _, err = tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended('watch:'||$1::bigint::text||':'||$2::text,0))`, event.RecipientID, watchID); err != nil {
		return err
	}
	if event.Kind == commentWatchNoticeKind {
		allowed, err := commentNotificationRecipientAllowedTx(ctx, tx, event)
		if err != nil {
			return err
		}
		if !allowed {
			return tx.Commit(ctx)
		}
	}
	var notificationID int64
	var replyCount int
	err = tx.QueryRow(ctx, `select n.id,coalesce((n.data->>'replyCount')::integer,1)
 from notifications n
 left join notification_receipts receipt on receipt.notification_id=n.id and receipt.user_id=$1
 left join notification_read_watermarks watermark on watermark.user_id=$1
 where n.recipient_id=$1 and n.kind='comment_watch_reply' and n.data->>'watchId'=$2
 and n.updated_at>now()-interval '5 minutes' and `+notificationUnreadPredicateSQL+`
 order by n.updated_at desc,n.id desc limit 1 for update of n`, event.RecipientID, watchID).
		Scan(&notificationID, &replyCount)
	create := errors.Is(err, pgx.ErrNoRows)
	if err != nil && !create {
		return err
	}
	replyCount++
	event.Data["replyCount"] = replyCount
	if event.Kind == commentWatchNoticeKind {
		rendered, err := renderNotificationTemplate(ctx, tx, event.RecipientID, "comment_watch_reply", map[string]string{"count": strconv.Itoa(replyCount)})
		if err != nil {
			return err
		}
		event.Title, event.Body, event.SourceLocale = rendered.Title, rendered.Body, rendered.Locale
	}
	rawData, _ := json.Marshal(event.Data)
	if create {
		err = tx.QueryRow(ctx, `insert into notifications(recipient_id,kind,title,body,source_locale,data)
            values($1,'comment_watch_reply',$2,$3,$4,$5::jsonb) returning id`,
			event.RecipientID, strings.TrimSpace(event.Title), strings.TrimSpace(event.Body),
			defaultString(event.SourceLocale, "zh-CN"), string(rawData)).Scan(&notificationID)
	} else {
		_, err = tx.Exec(ctx, `update notifications set title=$2,
            body=$3,data=data||$4::jsonb,source_locale=$5,updated_at=clock_timestamp() where id=$1`,
			notificationID, strings.TrimSpace(event.Title), strings.TrimSpace(event.Body), string(rawData), defaultString(event.SourceLocale, "zh-CN"))
		if err == nil {
			_, err = tx.Exec(ctx, `delete from notification_translations where notification_id=$1`, notificationID)
		}
	}
	if err != nil {
		return err
	}
	if event.ActorID > 0 {
		if _, err = tx.Exec(ctx, `insert into notification_actors(notification_id,actor_id)
			values($1,$2) on conflict do nothing`, notificationID, event.ActorID); err != nil {
			return err
		}
	}
	if err = tx.Commit(ctx); err == nil {
		worker.cache.InvalidateUnread(ctx, event.RecipientID)
		worker.publishRealtime(event.RecipientID, "notification.changed", map[string]any{"kind": "comment_watch_reply"})
	}
	return err
}

func (worker *NotificationWorker) aggregateFollowerNotification(ctx context.Context, event notificationEvent) error {
	if event.RecipientID <= 0 || event.ActorID <= 0 || event.RecipientID == event.ActorID {
		return fmt.Errorf("follower notification users are invalid")
	}
	tx, err := worker.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	claimed, err := claimProcessedEventTx(ctx, tx, "notifications.follow")
	if err != nil || !claimed {
		return err
	}
	if err = lockUserRelationshipPairTx(ctx, tx, event.ActorID, event.RecipientID); err != nil {
		return err
	}
	var live bool
	err = tx.QueryRow(ctx, `select exists(select from user_follows f join users a on a.id=f.follower_id join users r on r.id=f.followed_id
 where f.follower_id=$1 and f.followed_id=$2 and f.generation::text=$3 and a.status='active' and r.status='active'
 and not exists(select from user_blocks where (blocker_id=$1 and blocked_id=$2) or (blocker_id=$2 and blocked_id=$1)))`, event.ActorID, event.RecipientID, event.Generation).Scan(&live)
	if err != nil {
		return err
	}
	if !live {
		return tx.Commit(ctx)
	}
	if _, err = tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended('follower:'||$1::bigint::text,0))`, event.RecipientID); err != nil {
		return err
	}

	var notificationID int64
	var count int
	sendMail := true
	err = tx.QueryRow(
		ctx,
		`select n.id,n.actor_count,n.last_email_at is null or n.last_email_at<=clock_timestamp()-interval '5 minutes'
         from notifications n
         left join notification_receipts receipt on receipt.notification_id=n.id and receipt.user_id=$1
         left join notification_read_watermarks watermark on watermark.user_id=$1
         where n.recipient_id=$1 and n.kind='new_follower' and `+notificationUnreadPredicateSQL+`
		 order by n.updated_at desc
		 limit 1
		 for update of n`,
		event.RecipientID,
	).Scan(&notificationID, &count, &sendMail)
	if err != nil && err != pgx.ErrNoRows {
		return err
	}
	if err == pgx.ErrNoRows {
		if err := tx.QueryRow(
			ctx,
			`insert into notifications (recipient_id,kind,title,body,source_locale,template_key)
			 values ($1,'new_follower','','','zh-CN','new_follower') returning id`,
			event.RecipientID,
		).Scan(&notificationID); err != nil {
			return err
		}
	}
	var actor int64
	err = tx.QueryRow(ctx, `insert into notification_actors(notification_id,actor_id,created_at) values($1,$2,clock_timestamp()) on conflict do nothing returning actor_id`, notificationID, event.ActorID).Scan(&actor)
	if errors.Is(err, pgx.ErrNoRows) {
		return tx.Commit(ctx)
	}
	if err != nil {
		return err
	}
	count++
	rows, err := tx.Query(
		ctx,
		`select u.username
		 from notification_actors a
		 join users u on u.id = a.actor_id
		 where a.notification_id = $1
		 order by a.created_at desc,a.actor_id desc
		 limit 3`,
		notificationID,
	)
	if err != nil {
		return err
	}
	names := make([]string, 0, 3)
	for rows.Next() {
		var username string
		if err := rows.Scan(&username); err != nil {
			rows.Close()
			return err
		}
		names = append(names, username)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	actors := strings.Join(names, ", ")
	if actors == "" {
		actors = "—"
	}
	rendered, err := renderNotificationTemplate(ctx, tx, event.RecipientID, "new_follower", map[string]string{
		"actors": actors,
		"count":  strconv.Itoa(count),
	})
	if err != nil {
		return err
	}
	params, err := json.Marshal(rendered.Values)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `update notifications set title=$2,body=$3,source_locale=$4,
		template_key=$5,template_version=$6,template_params=$7::jsonb,actor_count=$8,last_email_at=case when $9 then clock_timestamp() else last_email_at end,updated_at=clock_timestamp() where id=$1`,
		notificationID, rendered.Title, rendered.Body, rendered.Locale, rendered.Key, rendered.Version, string(params), count, sendMail); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `delete from notification_translations where notification_id=$1`, notificationID); err != nil {
		return err
	}
	if sendMail {
		if err := enqueueUserEmailTx(ctx, tx, notificationEvent{
			RecipientID: event.RecipientID, Kind: "new_follower", Title: rendered.Title, Body: rendered.Body,
			TemplateKey: rendered.Key, TemplateValues: rendered.Values, SourceLocale: rendered.Locale,
		}); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	worker.cache.InvalidateUnread(ctx, event.RecipientID)
	worker.publishRealtime(event.RecipientID, "notification.changed", map[string]any{"kind": "new_follower"})
	return nil
}

func (worker *NotificationWorker) publishRealtime(userID int64, eventType string, data any) {
	if worker == nil || worker.queue == nil || userID <= 0 {
		return
	}
	broadcastID, randomErr := secureHex(12)
	if randomErr != nil {
		return
	}
	publishUserBroadcast(worker.queue, userID, realtimeEvent{ID: broadcastID, Type: eventType, Data: data})
}

func claimProcessedEventTx(ctx context.Context, tx pgx.Tx, consumer string) (bool, error) {
	eventID := queue.OperationIDFromContext(ctx)
	if eventID == "" {
		return true, nil
	}
	tag, err := tx.Exec(ctx, `insert into processed_events(consumer,event_id,event_type)
		values($1,$2,$1) on conflict do nothing`, consumer, eventID)
	return err == nil && tag.RowsAffected() > 0, err
}

func enqueueBroadcastEmailBatchTx(ctx context.Context, tx pgx.Tx, notificationID, afterUserID int64) error {
	return enqueueNotificationTaskTx(ctx, tx, "notification.broadcast_email.batch", "notification",
		strconv.FormatInt(notificationID, 10), "", notificationEvent{
			Action: "broadcast_email_batch", NotificationID: notificationID, AfterUserID: afterUserID,
		})
}

func (worker *NotificationWorker) sendBroadcastEmailBatch(ctx context.Context, notificationID, afterUserID int64) error {
	tx, err := worker.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var throughUserID int64
	var sourceKey, title, body string
	err = tx.QueryRow(ctx, `select through_user_id,source_event_key,title,body from broadcast_email_fanouts
		where notification_id=$1 and last_user_id=$2 and exists(select from broadcast_mail_status where notification_id=$1 and cancelled_at is null) for update`, notificationID, afterUserID).Scan(&throughUserID, &sourceKey, &title, &body)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // A redelivered batch already advanced the cursor or finished the broadcast.
	}
	if err != nil {
		return err
	}
	var lastUserID int64
	var count int
	err = tx.QueryRow(ctx, `with page as materialized (
		select id,status,email_verified from users where id>$1 and id<=$2 order by id limit $3
	), queued as (
		insert into nats_outbox(event_id,event_type,schema_version,subject,aggregate_type,aggregate_id,trace_id,payload,occurred_at,status,available_at,operation_id,delivery_id)
		select 'broadcast-'||$4::text||'-user-'||page.id::text,'notification.email.requested',1,$5,'user',page.id::text,'',
			jsonb_build_object('action','email','recipientId',page.id,'notificationId',$8::bigint,'title',$6::text,'body',$7::text),now(),'pending',now(),
			'broadcast-email:'||$4::text||':'||page.id::text,gen_random_uuid()::text
		from page join user_notification_settings settings on settings.user_id=page.id
		where page.status='active' and page.email_verified and settings.email_enabled
		on conflict(event_id) do nothing returning operation_id
 ), tracked as (insert into broadcast_mail_operations(operation_id,notification_id)
 select operation_id,$8 from queued returning notification_id),
 counted as (update broadcast_mail_status set enqueued=enqueued+(select count(*) from tracked) where notification_id=$8)
 select coalesce(max(id),$1),count(*) from page`,
		afterUserID, throughUserID, broadcastEmailBatchSize, sourceKey, notificationTaskCode, title, body, notificationID).Scan(&lastUserID, &count)
	if err != nil {
		return err
	}
	if count < broadcastEmailBatchSize || lastUserID == throughUserID {
		_, err = tx.Exec(ctx, `delete from broadcast_email_fanouts where notification_id=$1`, notificationID)
	} else {
		_, err = tx.Exec(ctx, `update broadcast_email_fanouts set last_user_id=$2 where notification_id=$1`, notificationID, lastUserID)
		if err == nil {
			err = enqueueBroadcastEmailBatchTx(ctx, tx, notificationID, lastUserID)
		}
	}
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (worker *NotificationWorker) sendUserEmail(ctx context.Context, userID int64, subject string, body string) error {
	return worker.dispatchEmail(ctx, notificationEvent{RecipientID: userID, Title: subject, Body: body})
}
func (worker *NotificationWorker) dispatchEmail(ctx context.Context, event notificationEvent) error {
	userID := event.RecipientID
	if userID <= 0 {
		return nil
	}
	var email, locale, site, revision string
	var settings []byte
	prior, active := worker.mailSnapshot()
	err := worker.db.QueryRow(
		ctx,
		`select u.email,coalesce(u.preferred_ui_language,''),`+mailSiteNameSQL+`,
         config.revision,case when config.revision<>$3 then config.value end
         from users u cross join (`+smtpSnapshotSQL+`) config
		 join user_notification_settings s on s.user_id = u.id
		 where u.id = $1 and u.status = 'active' and u.email_verified = true and s.email_enabled = true
 and ($2::text='' or exists(select from direct_messages m join users sender on sender.id=m.sender_id and sender.status='active'
 where m.public_id=$2 and m.recipient_id=u.id and m.read_at is null and not exists(select from user_blocks
 where (blocker_id=m.sender_id and blocked_id=u.id) or (blocker_id=u.id and blocked_id=m.sender_id))))`,
		userID, event.MessageID, prior,
	).Scan(&email, &locale, &site, &revision, &settings)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	locale = defaultString(normalizeMailLocale(locale), "zh-CN")
	// Keep the localized snapshot unless the recipient changed language while
	// it was queued. Direct messages are always rendered from the live preview.
	hasSnapshot := event.SourceLocale == locale && event.Title != "" && event.Body != ""
	if event.TemplateKey != "" && (event.TemplateKey == "direct_message_email" || !hasSnapshot) {
		rendered, err := renderNotificationTemplate(ctx, worker.db, event.RecipientID, event.TemplateKey, event.TemplateValues)
		if err != nil {
			return err
		}
		event.Title, event.Body, event.TemplateValues = rendered.Title, rendered.Body, rendered.Values
	}
	return deliverReservedEmail(ctx, worker.db, event.NotificationID, func() error {
		active, err := worker.resolveMailer(prior, active, revision, settings)
		if err != nil {
			return err
		}
		msg, err := notificationEmail(locale, site, worker.FrontendOrigin, event)
		if err != nil {
			return err
		}
		return active.SendMessage(ctx, email, msg, queue.OperationIDFromContext(ctx))
	})
}

// Fetch settings only when the authoritative tuple changed. The recipient
// gate and revision are read in a single statement on the hot delivery path.
const smtpSnapshotSQL = `select coalesce(s.tableoid::text||':'||s.xmin::text||':'||s.ctid::text,'fallback') revision,s.value
    from (select 1) a left join system_settings s on s.key='mail.smtp'`

func (worker *NotificationWorker) mailSnapshot() (string, mailer.Mailer) {
	worker.mailMu.Lock()
	defer worker.mailMu.Unlock()
	return worker.mailRevision, worker.cachedMailer
}

func (worker *NotificationWorker) resolveMailer(prior string, cached mailer.Mailer, revision string, raw []byte) (mailer.Mailer, error) {
	if prior == revision {
		return cached, nil
	}
	worker.mailMu.Lock()
	defer worker.mailMu.Unlock()
	if worker.mailRevision == revision {
		return worker.cachedMailer, nil
	}
	config := worker.fallback
	if revision != "fallback" {
		payload, err := decodeMailSettings(raw, worker.settingsEncryptionKey, worker.previousSettingsKeys...)
		if err != nil {
			return mailer.Mailer{}, err
		}
		config = smtpConfigFromPayload(payload)
	}
	active := mailer.New(config)
	if worker.mailRevision == prior {
		worker.mailRevision = revision
		worker.cachedMailer = active
	}
	return active, nil
}

func (worker *NotificationWorker) activeMailer(ctx context.Context) (mailer.Mailer, error) {
	prior, cached := worker.mailSnapshot()
	var revision string
	var raw []byte
	if err := worker.db.QueryRow(ctx, `select revision,case when revision<>$1 then value end from (`+smtpSnapshotSQL+`) config`, prior).Scan(&revision, &raw); err != nil {
		return mailer.Mailer{}, err
	}
	return worker.resolveMailer(prior, cached, revision, raw)
}

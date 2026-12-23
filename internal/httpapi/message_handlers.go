package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type startConversationRequest struct {
	UserID string `json:"userId"`
}

type sendDirectMessageRequest struct {
	IdempotencyKey string `json:"idempotencyKey"`
	Body           string `json:"body"`
}

type directConversationSummary struct {
	ID                string             `json:"id"`
	PartnerID         string             `json:"partnerId"`
	Username          string             `json:"username"`
	AvatarURL         string             `json:"avatarUrl"`
	OnlineStatus      publicOnlineStatus `json:"onlineStatus"`
	LastMessage       string             `json:"lastMessage"`
	LastAt            *time.Time         `json:"lastAt,omitempty"`
	UnreadCount       int64              `json:"unreadCount"`
	CanMessage        bool               `json:"canMessage"`
	internalID        int64
	partnerInternalID int64
	showOnline        bool
	cursorUpdatedAt   time.Time
}

type directMessageItem struct {
	ID             string     `json:"id"`
	ConversationID string     `json:"conversationId"`
	SenderID       string     `json:"senderId"`
	RecipientID    string     `json:"recipientId"`
	Body           string     `json:"body"`
	ReadAt         *time.Time `json:"readAt,omitempty"`
	CreatedAt      time.Time  `json:"createdAt"`
	replayed       bool
	internalID     int64
}

const advanceDirectConversationSQL = `update direct_conversations set
	updated_at=case when last_message_id is null or last_message_id<$2 then clock_timestamp() else updated_at end,
	last_message_id=case when last_message_id is null or last_message_id<$2 then $2 else last_message_id end
	where id=$1`

func createDirectMessageTx(ctx context.Context, tx pgx.Tx, conversationID, senderID, recipientID int64, body, key string, emailEvent *notificationEvent, traceID string) (directMessageItem, error) {
	var item directMessageItem
	// The incremental read cursor advances by message ID. Serialize sends in
	// this conversation before allocating an ID so it cannot skip a late commit.
	var id int64
	if err := tx.QueryRow(ctx, `select id from direct_conversations where id=$1 for no key update`, conversationID).Scan(&id); err != nil {
		return directMessageItem{}, err
	}
	var messageID int64
	err := tx.QueryRow(ctx, `insert into direct_messages(conversation_id,sender_id,recipient_id,body,client_key)
 values($1,$2,$3,$4,$5) on conflict(conversation_id,sender_id,client_key) do nothing
 returning id,public_id,body,read_at,created_at`, conversationID, senderID, recipientID, body, key).
		Scan(&messageID, &item.ID, &item.Body, &item.ReadAt, &item.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		item.replayed = true
		err = tx.QueryRow(ctx, `select public_id,body,created_at from direct_messages where conversation_id=$1 and sender_id=$2 and client_key=$3 and recipient_id=$4`, conversationID, senderID, key, recipientID).Scan(&item.ID, &item.Body, &item.CreatedAt)
		if err == nil && item.Body != body {
			return directMessageItem{}, errIntentConflict
		}
		return item, err
	}
	if err != nil {
		return directMessageItem{}, err
	}
	tag, err := tx.Exec(ctx, advanceDirectConversationSQL, conversationID, messageID)
	if err != nil {
		return directMessageItem{}, err
	}
	if tag.RowsAffected() != 1 {
		return directMessageItem{}, fmt.Errorf("direct conversation %d disappeared while sending", conversationID)
	}
	if emailEvent != nil {
		if emailEvent.Action != "email" || emailEvent.RecipientID != recipientID || emailEvent.TemplateKey == "" {
			return directMessageItem{}, errors.New("direct message email event is invalid")
		}
		// Resolve the preview only after preference and unread checks at dispatch.
		event := notificationEvent{Action: "email", RecipientID: recipientID, TemplateKey: "direct_message_email", MessageID: item.ID}
		if err = enqueueNotificationTaskTx(ctx, tx, "notification.direct_message_email.requested", "direct_message", item.ID, traceID, event); err != nil {
			return directMessageItem{}, err
		}
	}
	return item, nil
}

func (s *Server) conversations(w http.ResponseWriter, r *http.Request) {
	claims := currentClaims(r)
	request, err := parseConversationPageRequest(r.URL.Query(), claims.Subject)
	if err != nil {
		writeError(w, http.StatusBadRequest, "私聊会话分页参数不正确")
		return
	}
	page, err := s.loadConversationPage(r.Context(), claims.Subject, request)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取私聊会话失败")
		return
	}
	ossCfg := s.ossConfigFromSettings(r.Context())
	urls := make([]string, len(page.Items))
	for i := range page.Items {
		urls[i] = page.Items[i].AvatarURL
		page.Items[i].AvatarURL = ""
	}
	avatars, err := s.resolveStoredOSSImageURLsWithConfig(r.Context(), ossCfg, urls)
	if err == nil {
		for i := range page.Items {
			page.Items[i].AvatarURL = avatars[i]
		}
	} else {
		slog.Warn("conversation avatar batch unavailable", "count", len(urls))
	}
	partnerIDs := make([]int64, len(page.Items))
	for index := range page.Items {
		partnerIDs[index] = page.Items[index].partnerInternalID
	}
	online := s.cache.UsersOnline(r.Context(), partnerIDs, time.Now(), s.cache.Config().PresenceTTL)
	for index := range page.Items {
		page.Items[index].OnlineStatus = mapPublicOnlineVisibility(page.Items[index].showOnline, online[page.Items[index].partnerInternalID])
	}
	writeBoundedCatalogJSON(w, map[string]any{
		"items": page.Items, "limit": request.Limit, "hasMore": page.HasMore, "nextCursor": page.NextCursor,
	})
}

func (s *Server) startConversation(w http.ResponseWriter, r *http.Request) {
	var request startConversationRequest
	if decodeJSON(r, &request) != nil {
		writeError(w, http.StatusBadRequest, "目标用户不正确")
		return
	}
	request.UserID = strings.ToLower(strings.TrimSpace(request.UserID))
	var targetUserID int64
	if err := s.db.QueryRow(r.Context(), `select id from users where public_id=$1 and status='active'`, request.UserID).Scan(&targetUserID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "目标用户不存在")
		} else {
			writeError(w, http.StatusInternalServerError, "读取目标用户失败")
		}
		return
	}
	claims := currentClaims(r)
	if targetUserID == claims.Subject {
		writeError(w, http.StatusBadRequest, "不能与自己创建私聊")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, 500, "创建私聊失败")
		return
	}
	defer tx.Rollback(r.Context())
	if !requireUnblockedConversationTx(w, r, tx, claims.Subject, targetUserID) || !requireRecipientTx(w, r, tx, targetUserID) {
		return
	}
	low, high := orderedUserIDs(claims.Subject, targetUserID)
	var conversationPublicID string
	err = tx.QueryRow(r.Context(), `insert into direct_conversations(user_low_id,user_high_id)
		values($1,$2) on conflict(user_low_id,user_high_id)
		do nothing returning public_id`, low, high).Scan(&conversationPublicID)
	if errors.Is(err, pgx.ErrNoRows) {
		err = tx.QueryRow(r.Context(), `select public_id from direct_conversations where user_low_id=$1 and user_high_id=$2`, low, high).Scan(&conversationPublicID)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "创建私聊失败")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, 500, "创建私聊失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": conversationPublicID})
}

func (s *Server) conversationMessages(w http.ResponseWriter, r *http.Request) {
	conversationID, conversationPublicID, ok := s.pathConversationID(w, r)
	if !ok {
		return
	}
	claims := currentClaims(r)
	member, err := s.isConversationMember(r.Context(), conversationID, claims.Subject)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取私聊成员失败")
		return
	}
	if !member {
		writeError(w, http.StatusForbidden, "无权访问该私聊")
		return
	}
	request, err := parseDirectMessagePageRequest(r.URL.Query(), claims.Subject, conversationID)
	if err != nil {
		writeError(w, http.StatusBadRequest, "私聊消息分页参数不正确")
		return
	}
	page, err := s.loadDirectMessagePage(r.Context(), conversationID, conversationPublicID, claims.Subject, request)
	if err != nil {
		if errors.Is(err, errInvalidDirectMessageAfterAnchor) {
			writeError(w, http.StatusBadRequest, "私聊消息增量锚点不正确")
			return
		}
		writeError(w, http.StatusInternalServerError, "读取私聊消息失败")
		return
	}
	writeBoundedCatalogJSON(w, map[string]any{
		"items": page.Items, "limit": request.Limit, "hasMore": page.HasMore, "nextCursor": page.NextCursor,
	})
}

func (s *Server) sendConversationMessage(w http.ResponseWriter, r *http.Request) {
	conversationID, conversationPublicID, ok := s.pathConversationID(w, r)
	if !ok {
		return
	}
	var request sendDirectMessageRequest
	if decodeJSON(r, &request) != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	request.Body = strings.TrimSpace(request.Body)
	if request.Body == "" || len([]rune(request.Body)) > 4000 {
		writeError(w, http.StatusBadRequest, "私聊消息长度需要在 1 到 4000 个字符之间")
		return
	}
	claims := currentClaims(r)
	var low, high int64
	if err := s.db.QueryRow(r.Context(), `select user_low_id,user_high_id from direct_conversations where id=$1`, conversationID).Scan(&low, &high); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "私聊会话不存在")
		} else {
			writeError(w, http.StatusInternalServerError, "读取私聊成员失败")
		}
		return
	}
	if claims.Subject != low && claims.Subject != high {
		writeError(w, http.StatusForbidden, "无权访问该私聊")
		return
	}
	recipientID := low
	if claims.Subject == low {
		recipientID = high
	}
	key, ok := requiredRequestKey(w, r, request.IdempotencyKey)
	if !ok {
		return
	}
	var recipientShowsOnline bool
	var recipientPublicID string
	emailEvent := &notificationEvent{Action: "email", RecipientID: recipientID, TemplateKey: "direct_message_email"}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "发送私聊消息失败")
		return
	}
	defer tx.Rollback(r.Context())
	if !requireUnblockedConversationTx(w, r, tx, claims.Subject, recipientID) || !loadRecipientTx(w, r, tx, recipientID, &recipientPublicID, &recipientShowsOnline) {
		return
	}
	item, err := createDirectMessageTx(r.Context(), tx, conversationID, claims.Subject, recipientID, request.Body, key, emailEvent, r.Header.Get("X-Request-ID"))
	if errors.Is(err, errIntentConflict) {
		writeReceiptFailure(w, err)
		return
	}
	if err == nil {
		err = tx.Commit(r.Context())
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "发送私聊消息失败")
		return
	}
	if item.replayed {
		skipRequestActivity(r)
	} else {
		s.cache.InvalidateUnread(r.Context(), recipientID)
		s.publishRealtimeUser(recipientID, "message.created", map[string]any{"conversationId": conversationPublicID, "messageId": item.ID})
	}
	item.ConversationID = conversationPublicID
	item.SenderID = claims.PublicSubject
	item.RecipientID = recipientPublicID
	if !recipientShowsOnline {
		item.ReadAt = nil
	}
	notificationQueued := emailEvent != nil
	response := map[string]any{"message": item}
	if recipientShowsOnline {
		response["notificationQueued"] = notificationQueued
		response["suppressed"] = false
	}
	writeJSON(w, http.StatusCreated, response)
}

func (s *Server) updateConversationPresence(w http.ResponseWriter, r *http.Request) {
	conversationID, _, ok := s.pathConversationID(w, r)
	if !ok {
		return
	}
	claims := currentClaims(r)
	member, err := s.isConversationMember(r.Context(), conversationID, claims.Subject)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取私聊成员失败")
		return
	}
	if !member {
		writeError(w, http.StatusForbidden, "无权访问该私聊")
		return
	}
	s.cache.TouchChatPresence(r.Context(), claims.Subject, conversationID, 30*time.Second)
	writeJSON(w, http.StatusOK, map[string]bool{"active": true})
}

func (s *Server) isConversationMember(ctx context.Context, conversationID, userID int64) (bool, error) {
	var exists bool
	err := s.db.QueryRow(ctx, `select exists(select 1 from direct_conversations
		where id=$1 and (user_low_id=$2 or user_high_id=$2))`, conversationID, userID).Scan(&exists)
	return exists, err
}

func orderedUserIDs(first, second int64) (int64, int64) {
	if first < second {
		return first, second
	}
	return second, first
}

func (s *Server) pathConversationID(w http.ResponseWriter, r *http.Request) (int64, string, bool) {
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("id")))
	var internalID int64
	err := s.db.QueryRow(r.Context(), `select id from direct_conversations where public_id=$1`, publicID).Scan(&internalID)
	if err != nil {
		if err == pgx.ErrNoRows {
			writeError(w, http.StatusNotFound, "会话不存在")
		} else {
			writeError(w, http.StatusInternalServerError, "读取会话失败")
		}
		return 0, "", false
	}
	return internalID, publicID, true
}

func requireRecipientTx(w http.ResponseWriter, r *http.Request, tx pgx.Tx, uid int64) bool {
	var public string
	var online bool
	return loadRecipientTx(w, r, tx, uid, &public, &online)
}
func loadRecipientTx(w http.ResponseWriter, r *http.Request, tx pgx.Tx, uid int64, public *string, online *bool) bool {
	var preference *bool
	err := tx.QueryRow(r.Context(), `select message_receive_preference,public_id,show_online_status from users where id=$1 and status='active' for share`, uid).Scan(&preference, public, online)
	if err == nil {
		permissions, e := resolveUsersRootPermissionsQuery(r.Context(), tx, []int64{uid})
		if e != nil {
			writeError(w, 503, "读取私聊授权失败")
			return false
		}
		if receivesMessages(permissionRulesAllow(permissions[uid].Permissions, "user.message.receive"), preference) {
			return true
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 503, "读取私聊设置失败")
		return false
	}
	writeError(w, 403, "对方没有接收私聊的权限")
	return false
}

// Acknowledge exactly the rendered messages. Gaps (older pages, messages
// delivered during rendering) must remain unread.
func (s *Server) acknowledgeMessages(w http.ResponseWriter, r *http.Request) {
	id, _, ok := s.pathConversationID(w, r)
	if !ok {
		return
	}
	user := currentClaims(r).Subject
	member, err := s.isConversationMember(r.Context(), id, user)
	if err != nil {
		writeError(w, 500, "读取私聊成员失败")
		return
	}
	if !member {
		writeError(w, 403, "无权访问该私聊")
		return
	}
	var req struct {
		IDs []string `json:"messageIds"`
	}
	if decodeJSON(r, &req) != nil || len(req.IDs) == 0 || len(req.IDs) > directMessageMaximumPageLimit {
		writeError(w, 400, "请提交已展示的消息 ID")
		return
	}
	for i, v := range req.IDs {
		v = strings.ToLower(strings.TrimSpace(v))
		if !validCatalogPublicID(v) {
			writeError(w, 400, "消息 ID 不正确")
			return
		}
		req.IDs[i] = v
	}
	var changed int
	var at time.Time
	err = s.db.QueryRow(r.Context(), `with ack as (
 update direct_messages set read_at=statement_timestamp() where conversation_id=$1 and recipient_id=$2
 and public_id=any($3::text[]) and read_at is null returning id)
 select count(*),statement_timestamp() from ack`, id, user, req.IDs).Scan(&changed, &at)
	if err != nil {
		writeError(w, 500, "更新私聊已读状态失败")
		return
	}
	if changed > 0 {
		s.cache.InvalidateUnread(r.Context(), user)
		s.publishRealtimeUser(user, "unread.changed", map[string]string{"kind": "messages"})
	}
	writeJSON(w, 200, map[string]any{"updated": changed, "readAt": at})
}

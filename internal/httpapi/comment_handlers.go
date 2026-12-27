package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"mcmods-cn-backend/internal/activity"
	"mcmods-cn-backend/internal/security"
)

var allowedCommentReactions = stringSet("thumbs_up", "thumbs_down", "laugh", "hooray", "confused", "heart", "rocket", "eyes")

const (
	maxCommentDepth           = 256
	maxCommentMarkdownRunes   = 10_000
	commentIdempotencyLockSQL = `select pg_advisory_xact_lock(
		hashtextextended($1::text,0))`
)

type commentTargetInfo struct {
	Type       string `json:"type"`
	Key        string `json:"key"`
	Title      string `json:"title"`
	URL        string `json:"url"`
	InternalID int64  `json:"-"`
	VersionID  *int64 `json:"-"`
}

type commentAuthor struct {
	ID           string             `json:"id"`
	Username     string             `json:"username"`
	AvatarURL    string             `json:"avatarUrl"`
	OnlineStatus publicOnlineStatus `json:"onlineStatus"`
	ProjectRole  string             `json:"projectRole,omitempty"`
	internalID   int64
	showOnline   bool
}

type commentParentPreview struct {
	ID          string `json:"id"`
	AuthorName  string `json:"authorName"`
	BodySummary string `json:"bodySummary"`
	Deleted     bool   `json:"deleted"`
}

type commentWatchState struct {
	ID             string     `json:"id"`
	Active         bool       `json:"active"`
	MutedUntil     *time.Time `json:"mutedUntil,omitempty"`
	MutedForever   bool       `json:"mutedForever"`
	UnreadCount    int        `json:"unreadCount"`
	WatchedReplies int        `json:"watchedReplies"`
}

type commentResponse struct {
	ID               string                `json:"id"`
	FloorNumber      *int64                `json:"floorNumber"`
	ParentID         string                `json:"parentId,omitempty"`
	RootID           string                `json:"rootId,omitempty"`
	Depth            int                   `json:"depth"`
	Body             string                `json:"body"`
	Deleted          bool                  `json:"deleted"`
	Author           commentAuthor         `json:"author"`
	Parent           *commentParentPreview `json:"parent,omitempty"`
	Reactions        map[string]int        `json:"reactions"`
	UserReactions    []string              `json:"userReactions"`
	ChildCount       int                   `json:"childCount"`
	DescendantCount  int                   `json:"descendantCount"`
	HeatScore        float64               `json:"heatScore"`
	HasMoreReplies   bool                  `json:"hasMoreReplies"`
	CurrentUserWatch *commentWatchState    `json:"currentUserWatch,omitempty"`
	Pinned           bool                  `json:"pinned"`
	PinnedAt         *time.Time            `json:"pinnedAt,omitempty"`
	CanEdit          bool                  `json:"canEdit"`
	CanDelete        bool                  `json:"canDelete"`
	CanPin           bool                  `json:"canPin"`
	CanReply         bool                  `json:"canReply"`
	CanReact         bool                  `json:"canReact"`
	CanReport        bool                  `json:"canReport"`
	CanWatch         bool                  `json:"canWatch"`
	CreatedAt        time.Time             `json:"createdAt"`
	UpdatedAt        time.Time             `json:"updatedAt"`
	Attachments      []commentAttachment   `json:"attachments"`
	internalID       int64
}

type commentAttachment struct {
	FileID      string `json:"fileId"`
	FileName    string `json:"fileName"`
	ContentType string `json:"contentType"`
	SizeBytes   int64  `json:"sizeBytes"`
	Kind        string `json:"kind"`
	Status      string `json:"status"`
	URL         string `json:"url,omitempty"`
}

type createCommentRequest struct {
	Body              string   `json:"body"`
	ParentID          string   `json:"parentId"`
	IdempotencyKey    string   `json:"idempotencyKey"`
	Status            string   `json:"-"`
	AttachmentFileIDs []string `json:"attachmentFileIds,omitempty"`
}

const createCommentRoute = "POST /api/v1/comment-targets/{targetType}/{targetKey}/comments"

type commentSubmission struct {
	request    createCommentRequest
	err        error
	replayOnly bool
}

func (request createCommentRequest) key(header string) string {
	if key := strings.TrimSpace(request.IdempotencyKey); key != "" {
		return key
	}
	return strings.TrimSpace(header)
}

func (request createCommentRequest) watchOnly() bool {
	return len(request.AttachmentFileIDs) == 0 && strings.TrimSpace(request.ParentID) != "" && isPureCY(request.Body)
}

type updateCommentRequest struct {
	Body          string    `json:"body"`
	BaseUpdatedAt time.Time `json:"baseUpdatedAt"`
}

type commentEditConflict struct {
	Body      string    `json:"body"`
	UpdatedAt time.Time `json:"updatedAt"`
	Deleted   bool      `json:"deleted"`
}

type commentEditConflictError struct {
	Current commentEditConflict
}

func (err *commentEditConflictError) Error() string {
	return "comment changed after the editor baseline"
}

type commentEditQueryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

type reactToCommentRequest struct {
	Reaction string `json:"reaction"`
}

type updateCommentWatchRequest struct {
	Mute string `json:"mute"`
}

type commentWatchListItem struct {
	ID             string            `json:"id"`
	Comment        commentResponse   `json:"comment"`
	Target         commentTargetInfo `json:"target"`
	MutedUntil     *time.Time        `json:"mutedUntil,omitempty"`
	MutedForever   bool              `json:"mutedForever"`
	UnreadCount    int               `json:"unreadCount"`
	WatchedReplies int               `json:"watchedReplies"`
	CreatedAt      time.Time         `json:"createdAt"`
	LastActivityAt time.Time         `json:"lastActivityAt"`
}

type pendingWatchNotification struct {
	WatchID     int64
	RecipientID int64
	Muted       bool
}

type insertedCommentTree struct {
	ID                int64
	PublicID          string
	ParentID          *int64
	RootID            *int64
	Depth             int
	DirectRecipientID int64
}

type commentQueryer interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func (s *Server) visibleCommentForRequest(w http.ResponseWriter, r *http.Request, claims security.Claims) (visibleCommentInfo, bool) {
	comment, err := s.resolveVisibleComment(r.Context(), r.PathValue("commentId"), claims)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "评论不存在或当前不可见")
		return visibleCommentInfo{}, false
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取评论失败")
		return visibleCommentInfo{}, false
	}
	return comment, true
}

func (s *Server) commentsForTarget(w http.ResponseWriter, r *http.Request) {
	claims := currentClaims(r)
	target, err := s.resolveCommentTarget(r.Context(), r.PathValue("targetType"), r.PathValue("targetKey"), claims)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "评论目标不存在或当前不可见")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取评论目标失败")
		return
	}
	if r.Method == http.MethodPost {
		s.createComment(w, r, target)
		return
	}
	s.listTargetComments(w, r, target)
}

func (s *Server) commentFloor(w http.ResponseWriter, r *http.Request) {
	claims := currentClaims(r)
	floor, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("floor")), 10, 64)
	if err != nil || floor <= 0 || floor > 1_000_000_000 {
		writeError(w, http.StatusBadRequest, "楼层必须是有效的正整数")
		return
	}
	target, err := s.resolveCommentTarget(r.Context(), r.PathValue("targetType"), r.PathValue("targetKey"), claims)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "评论目标不存在或当前不可见")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取评论目标失败")
		return
	}
	var commentID int64
	err = s.db.QueryRow(r.Context(), `select comment.id from comments comment
		where comment.target_type=$1 and comment.target_id=$2
		  and comment.target_version_id is not distinct from $3::bigint
		  and comment.parent_id is null and comment.floor_number=$4
		  and comment.status in ('published','deleted')
		  and ($5::bigint=0 or not exists(select 1 from user_blocks block
			where block.blocker_id=$5 and block.blocked_id=comment.author_id))`,
		target.Type, target.InternalID, target.VersionID, floor, claims.Subject).Scan(&commentID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "该楼层不存在或当前不可见")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取楼层失败")
		return
	}
	items, err := s.queryCommentItems(r.Context(), []int64{commentID}, false, 0, claims)
	if err == nil && len(items) == 0 {
		writeError(w, 404, "该楼层不存在或当前不可见")
		return
	}
	if err != nil || len(items) != 1 {
		writeError(w, http.StatusInternalServerError, "读取楼层失败")
		return
	}
	annotateActivity(r, activity.ActionView, activity.ObjectComment, items[0].ID, 0)
	writeJSON(w, http.StatusOK, map[string]any{"comment": items[0], "target": target})
}

func (s *Server) listTargetComments(w http.ResponseWriter, r *http.Request, target commentTargetInfo) {
	claims := currentClaims(r)
	limit := boundedLimit(r.URL.Query().Get("limit"), 20, 50)
	sortName := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("sort")))
	switch sortName {
	case "", "latest":
		sortName = "latest"
	case "oldest":
	case "hot":
	case "replies":
	default:
		writeError(w, http.StatusBadRequest, "评论排序方式不正确")
		return
	}
	scope := commentRootCursorScope(target, claims.Subject)
	var cursor *commentRootPageCursor
	var err error
	if rawCursor := strings.TrimSpace(r.URL.Query().Get("cursor")); rawCursor != "" {
		cursor, err = decodeCommentRootPageCursor(rawCursor, scope, sortName)
		if err != nil {
			writeError(w, http.StatusBadRequest, "评论游标不正确")
			return
		}
	}
	viewerID := claims.Subject
	adjustReplies := false
	if viewerID > 0 && sortName == "replies" {
		var blocked bool
		if err = s.db.QueryRow(r.Context(), `select exists(select 1 from user_blocks where blocker_id=$1)`, viewerID).Scan(&blocked); err != nil {
			writeError(w, 500, "failed to check comment visibility")
			return
		}
		adjustReplies = blocked
	}
	query, args := buildCommentRootPageQuery(target, viewerID, limit, sortName, cursor, adjustReplies)
	rows, err := s.db.Query(r.Context(), query, args...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取评论失败")
		return
	}
	type rootPageRow struct {
		id              int64
		pinnedAt        *time.Time
		createdAt       time.Time
		hotScore        string
		descendantCount int
	}
	pageRows := make([]rootPageRow, 0, limit+1)
	for rows.Next() {
		var value rootPageRow
		if err = rows.Scan(&value.id, &value.pinnedAt, &value.createdAt, &value.hotScore, &value.descendantCount); err != nil {
			rows.Close()
			writeError(w, http.StatusInternalServerError, "读取评论失败")
			return
		}
		pageRows = append(pageRows, value)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取评论失败")
		return
	}
	hasMore := len(pageRows) > limit
	if hasMore {
		pageRows = pageRows[:limit]
	}
	rootIDs := make([]int64, len(pageRows))
	for index := range pageRows {
		rootIDs[index] = pageRows[index].id
	}
	items, err := s.queryCommentItems(r.Context(), rootIDs, true, 3, claims)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取评论失败")
		return
	}
	total, err := s.queryCommentTargetVisibleTotal(r.Context(), target, claims.Subject)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取评论总数失败")
		return
	}
	ownerBlocks, err := s.commentTargetOwnerBlocksUser(r.Context(), target, claims.Subject)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取评论权限失败")
		return
	}
	nextCursor := ""
	if hasMore && len(pageRows) > 0 {
		last := pageRows[len(pageRows)-1]
		nextCursor = encodeCommentRootPageCursor(commentRootPageCursor{
			Version: commentPageCursorVersion, Scope: scope, Sort: sortName, Pinned: last.pinnedAt != nil,
			PinnedAt: last.pinnedAt, CreatedAt: last.createdAt, HotScore: last.hotScore,
			DescendantCount: last.descendantCount, ID: last.id,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items": items, "total": total, "target": target, "nextCursor": nextCursor,
		"capabilities": map[string]bool{"canCreate": claimsAllow(claims, "comment.create") && !ownerBlocks},
	})
}

func (s *Server) createComment(w http.ResponseWriter, r *http.Request, target commentTargetInfo) {
	claims := currentClaims(r)
	if !claimsAllow(claims, "comment.create") {
		writeError(w, http.StatusForbidden, "无权发表评论")
		return
	}
	ownerBlocks, err := s.commentTargetOwnerBlocksUser(r.Context(), target, claims.Subject)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "检查评论权限失败")
		return
	}
	if ownerBlocks {
		writeError(w, http.StatusForbidden, "当前无法在该内容下发表评论")
		return
	}
	var request createCommentRequest
	submission, _ := r.Context().Value(antiAbuseCommentContextKey).(*commentSubmission)
	if submission != nil {
		request, err = submission.request, submission.err
	} else {
		err = decodeJSON(r, &request)
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	request.Body = strings.TrimSpace(request.Body)
	request.ParentID = strings.ToLower(strings.TrimSpace(request.ParentID))
	key, err := requestKey(r, request.IdempotencyKey)
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}
	request.IdempotencyKey = key
	if request.IdempotencyKey == "" {
		request.IdempotencyKey, err = secureHex(16)
		if err != nil {
			writeError(w, 503, "random source unavailable")
			return
		}
	}
	if len(request.IdempotencyKey) > 128 {
		writeError(w, http.StatusBadRequest, "幂等键过长")
		return
	}
	if !validCommentMarkdownSize(request.Body) {
		writeError(w, http.StatusBadRequest, "评论不能为空且不能超过 10000 个字符")
		return
	}
	request.AttachmentFileIDs = uniqueNonEmpty(request.AttachmentFileIDs)
	for index := range request.AttachmentFileIDs {
		request.AttachmentFileIDs[index] = strings.ToLower(strings.TrimSpace(request.AttachmentFileIDs[index]))
	}
	request.AttachmentFileIDs = uniqueNonEmpty(request.AttachmentFileIDs)
	if len(request.AttachmentFileIDs) > 5 {
		writeError(w, http.StatusBadRequest, "评论最多附加 5 个文件")
		return
	}
	request.Status = "published"
	if antiAbuseModerationRequired(r) {
		request.Status = "pending"
	}
	if request.ParentID != "" && len(request.AttachmentFileIDs) > 0 && isPureCY(request.Body) {
		writeAPIError(w, 400, "COMMENT_WATCH_ATTACHMENTS", "插眼不会发布附件，请保留草稿并修改正文，或移除附件后插眼", 0, nil)
		return
	}
	if request.watchOnly() {
		// “CY” is a private watch command rather than a public comment action.
		if !claimsAllow(claims, "comment.watch") {
			writeError(w, http.StatusForbidden, "无权插眼评论")
			return
		}
		skipRequestActivity(r)
		commentID, err := s.commentIDForTarget(r.Context(), request.ParentID, target, claims.Subject)
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "回复目标不存在")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "读取回复目标失败")
			return
		}
		state, err := s.ensureCommentWatch(r.Context(), claims.Subject, commentID)
		if err != nil {
			if errors.Is(err, errCommentWatchLimitExceeded) {
				writeError(w, http.StatusBadRequest, "最多只能同时插眼 2000 条评论")
			} else {
				writeError(w, http.StatusInternalServerError, "插眼失败")
			}
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"watchOnly": true, "watch": state})
		return
	}

	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "发布评论失败")
		return
	}
	defer tx.Rollback(r.Context())
	lockKey := commentIdempotencyLockKey(claims.Subject, request.IdempotencyKey)
	if _, err = tx.Exec(r.Context(), commentIdempotencyLockSQL, lockKey); err != nil {
		writeError(w, http.StatusInternalServerError, "发布评论失败")
		return
	}
	var existingID int64
	var existingPublicID, existingStatus string
	var existingTargetMatches, legacyReceipt bool
	if err = tx.QueryRow(r.Context(), `select coalesce(existing.id,0),coalesce(existing.public_id,''),coalesce(existing.status,''),coalesce(existing.request_digest is null and existing.target_type=$3 and existing.target_id=$4 and existing.target_version_id is not distinct from $5,false),coalesce(
		existing.target_type=$3::text and existing.target_id=$4::bigint
		and existing.target_version_id is not distinct from $5::bigint and existing.request_digest=$6,false)
		from (values (1)) seed(value) left join comments existing
		  on existing.author_id=$1 and existing.idempotency_key=$2`,
		claims.Subject, request.IdempotencyKey, target.Type, target.InternalID, target.VersionID, request.digest()).Scan(&existingID, &existingPublicID, &existingStatus, &legacyReceipt, &existingTargetMatches); err != nil {
		writeError(w, http.StatusInternalServerError, "发布评论失败")
		return
	}
	if existingID > 0 {
		if legacyReceipt {
			writeAPIError(w, 409, "COMMENT_REPLAY_UNAVAILABLE", "原评论缺少请求摘要，请查看已有评论", 0, map[string]string{"commentId": existingPublicID})
			return
		}
		if !existingTargetMatches {
			writeAPIError(w, http.StatusConflict, "COMMENT_IDEMPOTENCY_SCOPE_CONFLICT", "幂等键已用于其他目标或不同的评论内容", 0, nil)
			return
		}
		// A retried idempotent request must not create a duplicate activity record.
		skipRequestActivity(r)
		if err = tx.Commit(r.Context()); err != nil {
			writeError(w, http.StatusInternalServerError, "发布评论失败")
			return
		}
		s.writeCommittedComment(w, r, http.StatusOK, existingID, existingPublicID, existingStatus)
		return
	}
	if submission != nil && submission.replayOnly {
		writeAPIError(w, http.StatusConflict, "COMMENT_REPLAY_UNAVAILABLE", "原评论记录已变更，请刷新后重试", 0, nil)
		return
	}
	inserted, err := insertCommentTree(r.Context(), tx, target, claims.Subject, request)
	if errors.Is(err, errCommentDepth) {
		writeAPIError(w, 409, "COMMENT_DEPTH_LIMIT", "回复已达 256 层，请返回上层评论回复", 0, map[string]int{"maxDepth": maxCommentDepth})
		return
	}
	if errors.Is(err, pgx.ErrNoRows) && request.ParentID != "" {
		writeError(w, http.StatusBadRequest, "回复目标不存在")
		return
	}
	if err != nil {
		log.Printf("create comment tree target_type=%s target_id=%d parent_public_id=%s: %v",
			target.Type, target.InternalID, request.ParentID, err)
		writeError(w, http.StatusInternalServerError, "建立评论树失败")
		return
	}
	commentID := inserted.ID
	publicID := inserted.PublicID
	parentID := inserted.ParentID
	directRecipientID := inserted.DirectRecipientID
	if err = bindCommentAttachmentsTx(r.Context(), tx, commentID, claims.Subject, request.AttachmentFileIDs); err != nil {
		if errors.Is(err, errCommentAttachmentUnavailable) {
			writeError(w, http.StatusBadRequest, "评论附件不存在、尚未上传完成或不属于当前用户")
			return
		}
		writeError(w, http.StatusInternalServerError, "绑定评论附件失败")
		return
	}
	if err = enqueueCommentLogAttachmentJobsTx(r.Context(), tx, commentID, claims.Subject, request.AttachmentFileIDs); err != nil {
		writeError(w, http.StatusInternalServerError, "创建评论日志附件处理任务失败")
		return
	}

	watchNotifications := make([]pendingWatchNotification, 0)
	if parentID != nil && request.Status == "published" {
		watchNotifications, err = recordCommentWatchReplies(r.Context(), tx, *parentID, commentID, claims.Subject)
		if err != nil {
			log.Printf("record comment watch replies comment_id=%d parent_id=%d: %v", commentID, *parentID, err)
			writeError(w, http.StatusInternalServerError, "更新插眼状态失败")
			return
		}
	}
	if request.Status == "published" {
		if err = enqueueCommentDeliveryNotificationsTx(r.Context(), tx, claims.Subject, publicID, parentID, directRecipientID, watchNotifications); err != nil {
			log.Printf("persist comment delivery comment_id=%d: %v", commentID, err)
			writeError(w, http.StatusInternalServerError, "保存评论通知失败")
			return
		}
		if err = activity.EnqueueDurableTx(r.Context(), tx, activity.Event{UserID: claims.Subject, ActionID: activity.ActionCreate,
			ObjectTypeID: activity.ObjectComment, ObjectPublicID: publicID, MarkdownAddedBytes: len(request.Body)}); err != nil {
			writeError(w, http.StatusInternalServerError, "保存评论活动失败")
			return
		}
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "发布评论失败")
		return
	}
	skipRequestActivity(r)
	httpStatus := http.StatusCreated
	if request.Status == "pending" {
		httpStatus = http.StatusAccepted
	}
	s.writeCommittedComment(w, r, httpStatus, commentID, publicID, request.Status)
}

// Keep the committed outcome available when enriching it with detail fails.
func (s *Server) writeCommittedComment(w http.ResponseWriter, r *http.Request, httpStatus int, internalID int64, publicID, status string) {
	if status == "pending" {
		writeJSON(w, httpStatus, map[string]any{"id": publicID, "status": status, "moderation": true})
		return
	}
	if status == "published" {
		if items, err := s.queryCommentItems(r.Context(), []int64{internalID}, false, 0, currentClaims(r)); err == nil && len(items) == 1 {
			writeJSON(w, httpStatus, items[0])
			return
		}
	}
	writeJSON(w, httpStatus, map[string]any{"id": publicID, "status": status, "moderation": false, "detailsUnavailable": true})
}

func commentIdempotencyLockKey(userID int64, idempotencyKey string) string {
	return fmt.Sprintf("comment-idempotency:%d:%s", userID, idempotencyKey)
}

var errCommentDepth = errors.New("maximum comment depth reached")

func insertCommentTree(ctx context.Context, tx pgx.Tx, target commentTargetInfo, authorID int64, request createCommentRequest) (insertedCommentTree, error) {
	var inserted insertedCommentTree
	err := tx.QueryRow(ctx, `with parent as materialized (
			select comment.id,coalesce(comment.root_id,comment.id) root_id,comment.depth+1 depth,comment.author_id
			from comments comment
			where $5::text<>'' and comment.public_id=$5::text
			  and comment.target_type=$1::text and comment.target_id=$2::bigint
			  and comment.target_version_id is not distinct from $3::bigint
			  and comment.status='published' and not exists(select 1 from user_blocks b where b.blocker_id=$4 and b.blocked_id=comment.author_id)
			for update
		), floor_counter as (
			insert into comment_floor_counters(target_type,target_id,target_version_key,last_floor)
			select $1::text,$2::bigint,coalesce($3::bigint,0),1 where $5::text=''
			on conflict(target_type,target_id,target_version_key) do update
			set last_floor=comment_floor_counters.last_floor+1,updated_at=now()
			returning last_floor
		), inserted_comment as (
			insert into comments
				(target_type,target_id,target_version_id,author_id,parent_id,root_id,depth,floor_number,body,idempotency_key,status,request_digest)
			select $1::text,$2::bigint,$3::bigint,$4::bigint,
				parent.id,parent.root_id,coalesce(parent.depth,0),
				case when $5::text='' then (select last_floor from floor_counter) end,
				$6::text,$7::text,$8::text,$9
 from (values (1)) seed(value)
			left join parent on true
			where $5::text='' or (parent.id is not null and parent.depth<=$10)
			returning id,public_id,parent_id,root_id,depth
		), inserted_path as (
			insert into comment_closure(ancestor_id,descendant_id,depth)
			select path.ancestor_id,inserted.id,path.depth+1
			from inserted_comment inserted
			join comment_closure path on path.descendant_id=inserted.parent_id
			union all
			select inserted.id,inserted.id,0 from inserted_comment inserted
		)
		select inserted.id,inserted.public_id,inserted.parent_id,inserted.root_id,inserted.depth,
			coalesce(parent.author_id,0)
		from inserted_comment inserted
		left join parent on parent.id=inserted.parent_id
        union all select 0,''::text,null::bigint,null::bigint,depth,0 from parent where depth>$10`,
		target.Type, target.InternalID, target.VersionID, authorID, request.ParentID, request.Body, request.IdempotencyKey, request.Status, request.digest(), maxCommentDepth).
		Scan(&inserted.ID, &inserted.PublicID, &inserted.ParentID, &inserted.RootID, &inserted.Depth, &inserted.DirectRecipientID)
	if err == nil && inserted.Depth > maxCommentDepth {
		return inserted, errCommentDepth
	}
	return inserted, err
}

func recordCommentWatchReplies(ctx context.Context, tx pgx.Tx, parentID, commentID, authorID int64) ([]pendingWatchNotification, error) {
	rows, err := tx.Query(ctx, `with relevant as materialized (
			select watch.id,path.depth
			from comment_watches watch
			join comment_closure path on path.ancestor_id=watch.comment_id
			where path.descendant_id=$1::bigint and watch.status='active' and watch.user_id<>$3::bigint
			  and not exists(select 1 from user_blocks block
				where block.blocker_id=watch.user_id and block.blocked_id=$3::bigint)
            order by watch.id for update of watch
		), inserted_replies as (
			insert into comment_watch_replies(watch_id,comment_id)
			select relevant.id,$2::bigint from relevant
			on conflict do nothing
			returning watch_id
		), updated_watches as (
			update comment_watches watch
			set unread_count=watch.unread_count+1,
				watched_reply_count=watch.watched_reply_count+1,
				last_activity_at=now(),updated_at=now()
			from inserted_replies reply
			where watch.id=reply.watch_id
			returning watch.id,watch.user_id,
				(watch.muted_forever or (watch.muted_until is not null and watch.muted_until>now())) muted
		)
		select u.id,u.user_id,u.muted from updated_watches u join relevant r using(id) order by r.depth,u.id`,
		parentID, commentID, authorID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]pendingWatchNotification, 0)
	for rows.Next() {
		var item pendingWatchNotification
		if err = rows.Scan(&item.WatchID, &item.RecipientID, &item.Muted); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Server) commentThread(w http.ResponseWriter, r *http.Request) {
	claims := currentClaims(r)
	visible, ok := s.visibleCommentForRequest(w, r, claims)
	if !ok {
		return
	}
	focusPublicID := strings.ToLower(strings.TrimSpace(r.PathValue("commentId")))
	scope := commentReplyCursorScope(visible.ID, claims.Subject)
	var cursor *commentReplyPageCursor
	var err error
	if rawCursor := strings.TrimSpace(r.URL.Query().Get("cursor")); rawCursor != "" {
		cursor, err = decodeCommentReplyPageCursor(rawCursor, scope)
		if err != nil {
			writeError(w, http.StatusBadRequest, "评论分支游标不正确")
			return
		}
	}
	page, ancestorCount, replyRows, hasMore, err := s.loadCommentThreadPage(
		r.Context(), visible, focusPublicID, claims, cursor,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 404, "评论不存在或当前不可见")
		return
	}
	if err != nil {
		writeError(w, 500, "读取评论失败")
		return
	}
	payload, err := marshalBoundedCommentThreadResponse(page, ancestorCount, replyRows, hasMore, scope)
	if err != nil && !errors.Is(err, errCommentThreadResponseBudget) {
		writeError(w, 500, "编码评论失败")
		return
	}
	if err != nil {
		writeAPIError(w, 413, "COMMENT_THREAD_RESPONSE_BUDGET", "评论分支响应超过安全上限", 0, nil)
		return
	}
	writeJSONBytes(w, http.StatusOK, payload)
}

func (s *Server) commentReplies(w http.ResponseWriter, r *http.Request) {
	claims := currentClaims(r)
	visible, ok := s.visibleCommentForRequest(w, r, claims)
	if !ok {
		return
	}
	commentID := visible.ID
	limit := boundedLimit(r.URL.Query().Get("limit"), 50, 100)
	scope := commentReplyCursorScope(commentID, claims.Subject)
	var cursor *commentReplyPageCursor
	var err error
	if rawCursor := strings.TrimSpace(r.URL.Query().Get("cursor")); rawCursor != "" {
		cursor, err = decodeCommentReplyPageCursor(rawCursor, scope)
		if err != nil {
			writeError(w, http.StatusBadRequest, "回复游标不正确")
			return
		}
	}
	query, args := buildCommentReplyPageQuery(commentID, claims.Subject, limit, cursor)
	rows, err := s.db.Query(r.Context(), query, args...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取回复失败")
		return
	}
	type replyPageRow struct {
		id        int64
		createdAt time.Time
	}
	pageRows := make([]replyPageRow, 0, limit+1)
	for rows.Next() {
		var value replyPageRow
		if err = rows.Scan(&value.id, &value.createdAt); err != nil {
			rows.Close()
			writeError(w, http.StatusInternalServerError, "读取回复失败")
			return
		}
		pageRows = append(pageRows, value)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取回复失败")
		return
	}
	hasMore := len(pageRows) > limit
	if hasMore {
		pageRows = pageRows[:limit]
	}
	ids := make([]int64, len(pageRows))
	for index := range pageRows {
		ids[index] = pageRows[index].id
	}
	items, err := s.queryCommentItems(r.Context(), ids, false, 0, claims)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取回复失败")
		return
	}
	nextCursor := ""
	if hasMore && len(pageRows) > 0 {
		last := pageRows[len(pageRows)-1]
		nextCursor = encodeCommentReplyPageCursor(commentReplyPageCursor{
			Version: commentPageCursorVersion, Scope: scope, CreatedAt: last.createdAt, ID: last.id,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "nextCursor": nextCursor})
}

func (s *Server) commentItem(w http.ResponseWriter, r *http.Request) {
	claims := currentClaims(r)
	visible, ok := s.visibleCommentForRequest(w, r, claims)
	if !ok {
		return
	}
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("commentId")))
	var commentID, authorID int64
	var projectID, targetKind string
	var targetAuthorID int64
	if err := s.db.QueryRow(r.Context(), `select comment.id,comment.author_id,
		`+commentOwnershipFieldsSQL+`
		`+commentOwnershipJoinSQL+`
		where comment.id=$1`, visible.ID).Scan(&commentID, &authorID, &projectID, &targetAuthorID, &targetKind); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "评论不存在")
		} else {
			writeError(w, http.StatusInternalServerError, "读取评论失败")
		}
		return
	}
	access := commentModerationCapabilities(claims, projectID, targetKind, targetAuthorID)
	if r.Method == http.MethodPatch && !access.Moderate &&
		(authorID != claims.Subject || !claimsAllow(claims, "comment.edit.own")) {
		writeError(w, http.StatusForbidden, "无权修改这条评论")
		return
	}
	if r.Method == http.MethodDelete && !access.Moderate && !access.PostAuthor &&
		(authorID != claims.Subject || !claimsAllow(claims, "comment.delete.own")) {
		writeError(w, http.StatusForbidden, "无权删除这条评论")
		return
	}
	switch r.Method {
	case http.MethodPatch:
		var request updateCommentRequest
		if decodeJSON(r, &request) != nil {
			writeError(w, http.StatusBadRequest, "请求格式不正确")
			return
		}
		request.Body = strings.TrimSpace(request.Body)
		if !validCommentMarkdownSize(request.Body) || isPureCY(request.Body) || request.BaseUpdatedAt.IsZero() {
			writeError(w, http.StatusBadRequest, "评论内容不正确")
			return
		}
		tx, err := s.db.Begin(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "修改评论失败")
			return
		}
		defer tx.Rollback(r.Context())
		previousBody, updatedAt, err := updateCommentBodyAtVersion(r.Context(), tx, commentID, request.Body, request.BaseUpdatedAt)
		var conflict *commentEditConflictError
		if errors.As(err, &conflict) {
			writeAPIError(w, http.StatusConflict, "COMMENT_EDIT_CONFLICT",
				"comment changed after the editor baseline", 0, conflict.Current)
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "修改评论失败")
			return
		}
		addedBytes, deletedBytes := activity.MarkdownDeltaBytes(previousBody, request.Body)
		if err = activity.EnqueueDurableTx(r.Context(), tx, activity.Event{UserID: claims.Subject, ActionID: activity.ActionEdit,
			ObjectTypeID: activity.ObjectComment, ObjectPublicID: publicID, MarkdownAddedBytes: addedBytes, MarkdownDeletedBytes: deletedBytes}); err != nil {
			writeError(w, http.StatusInternalServerError, "保存评论活动失败")
			return
		}
		if err = tx.Commit(r.Context()); err != nil {
			writeError(w, http.StatusInternalServerError, "修改评论失败")
			return
		}
		skipRequestActivity(r)
		items, err := s.queryCommentItems(r.Context(), []int64{commentID}, false, 0, claims)
		if err == nil && len(items) == 1 {
			writeJSON(w, http.StatusOK, items[0])
			return
		}
		// The edit committed even if its author, reactions or attachments could
		// not be loaded. Return the version the client needs for its next edit.
		writeJSON(w, http.StatusOK, map[string]any{
			"id": publicID, "body": request.Body, "updatedAt": updatedAt, "detailsUnavailable": true,
		})
	case http.MethodDelete:
		tx, err := s.db.Begin(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "删除评论失败")
			return
		}
		defer tx.Rollback(r.Context())
		// Answer settlement locks the question before the comment. Check the
		// accepted answer in a fresh statement after acquiring the same lock.
		if visible.Target.Type == "community_post" {
			if _, err = tx.Exec(r.Context(), `select id from community_posts where id=$1 for update`, visible.Target.InternalID); err != nil {
				writeError(w, http.StatusInternalServerError, "删除评论失败")
				return
			}
		}
		result, err := tx.Exec(r.Context(), `update comments set body='',status='deleted',deleted_at=now(),
			pinned_at=null,pinned_by=null,updated_at=now()
			where id=$1 and status='published'
			and not exists(select 1 from community_posts where accepted_comment_id=$1)`, commentID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "删除评论失败")
			return
		}
		if result.RowsAffected() == 0 {
			var current string
			err = tx.QueryRow(r.Context(), `select status from comments where id=$1 for update`, commentID).Scan(&current)
			switch {
			case err != nil && !errors.Is(err, pgx.ErrNoRows):
				writeError(w, 500, "读取评论失败")
			case current == "deleted":
				skipRequestActivity(r)
				writeJSON(w, 200, map[string]bool{"deleted": true})
			case current == "published":
				writeError(w, http.StatusConflict, "已选为最佳回答的评论不能删除")
			default:
				writeError(w, 404, "评论不存在或当前不可见")
			}
			return
		}
		if _, err = tx.Exec(r.Context(), `delete from comment_log_bindings where comment_id=$1`, commentID); err != nil {
			writeError(w, http.StatusInternalServerError, "删除评论失败")
			return
		}
		if _, err = tx.Exec(r.Context(), `delete from comment_attachments where comment_id=$1`, commentID); err != nil {
			writeError(w, http.StatusInternalServerError, "删除评论失败")
			return
		}
		if err = activity.EnqueueDurableTx(r.Context(), tx, activity.Event{UserID: claims.Subject, ActionID: activity.ActionDelete,
			ObjectTypeID: activity.ObjectComment, ObjectPublicID: publicID}); err != nil {
			writeError(w, http.StatusInternalServerError, "保存评论活动失败")
			return
		}
		if err = tx.Commit(r.Context()); err != nil {
			writeError(w, http.StatusInternalServerError, "删除评论失败")
			return
		}
		skipRequestActivity(r)
		writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
		return
	}
}

func validCommentMarkdownSize(body string) bool {
	return body != "" && utf8.RuneCountInString(body) <= maxCommentMarkdownRunes
}

func updateCommentBodyAtVersion(ctx context.Context, queryer commentEditQueryer, commentID int64,
	body string, baseUpdatedAt time.Time) (string, time.Time, error) {
	var previousBody string
	var updatedAt time.Time
	err := queryer.QueryRow(ctx, `with current as (
		select id,body from comments
		where id=$1 and status='published' and updated_at=$3
		for update
	), updated as (
		update comments comment set body=$2,
			updated_at=greatest(clock_timestamp(),comment.updated_at+interval '1 microsecond')
		from current where comment.id=current.id
		returning current.body,comment.updated_at
	)
	select body,updated_at from updated`, commentID, body, baseUpdatedAt).Scan(&previousBody, &updatedAt)
	if err == nil {
		return previousBody, updatedAt, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", time.Time{}, err
	}
	var current commentEditConflict
	if err = queryer.QueryRow(ctx, `select body,updated_at,status='deleted' from comments where id=$1`, commentID).
		Scan(&current.Body, &current.UpdatedAt, &current.Deleted); err != nil {
		return "", time.Time{}, err
	}
	return "", time.Time{}, &commentEditConflictError{Current: current}
}

func (s *Server) commentPin(w http.ResponseWriter, r *http.Request) {
	claims := currentClaims(r)
	visible, ok := s.visibleCommentForRequest(w, r, claims)
	if !ok {
		return
	}
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("commentId")))
	var commentID int64
	var parentID *int64
	var status, projectID, targetKind string
	var targetAuthorID int64
	if err := s.db.QueryRow(r.Context(), `select comment.id,comment.parent_id,comment.status,
		`+commentOwnershipFieldsSQL+`
		`+commentOwnershipJoinSQL+`
		where comment.id=$1`, visible.ID).Scan(&commentID, &parentID, &status, &projectID, &targetAuthorID, &targetKind); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "评论不存在")
		} else {
			writeError(w, http.StatusInternalServerError, "读取评论失败")
		}
		return
	}
	if parentID != nil {
		writeError(w, http.StatusBadRequest, "只能置顶根评论")
		return
	}
	if status != "published" {
		writeError(w, http.StatusBadRequest, "当前评论不可置顶")
		return
	}
	access := commentModerationCapabilities(claims, projectID, targetKind, targetAuthorID)
	if !access.Pin && !access.PostAuthor {
		writeError(w, http.StatusForbidden, "无权置顶该评论")
		return
	}

	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "更新评论置顶失败")
		return
	}
	defer tx.Rollback(r.Context())
	pinned := r.Method == http.MethodPut
	var pinnedAt *time.Time
	var updatedAt time.Time
	err = tx.QueryRow(r.Context(), `select pinned_at,updated_at from comments where id=$1 and status='published' and parent_id is null for update`, commentID).Scan(&pinnedAt, &updatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 409, "评论状态已变化")
		return
	}
	if err != nil {
		writeError(w, 500, "读取评论置顶失败")
		return
	}
	if (pinnedAt != nil) != pinned {
		err = tx.QueryRow(r.Context(), `update comments set pinned_at=case when $2 then clock_timestamp() end,
            pinned_by=case when $2 then $3::bigint end,updated_at=clock_timestamp()
            where id=$1 returning pinned_at,updated_at`, commentID, pinned, claims.Subject).Scan(&pinnedAt, &updatedAt)
		if err != nil {
			writeError(w, 500, "更新评论置顶失败")
			return
		}
		annotateActivity(r, activity.ActionEdit, activity.ObjectComment, publicID, 0)
		if err = enqueueRequestActivityTx(r, tx); err != nil {
			writeError(w, 500, "failed to persist comment interaction activity")
			return
		}
	} else {
		skipRequestActivity(r)
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "更新评论置顶失败")
		return
	}
	items, err := s.queryCommentItems(r.Context(), []int64{commentID}, false, 0, claims)
	if err != nil || len(items) == 0 {
		writeJSON(w, 200, map[string]any{"id": publicID, "pinned": pinned, "pinnedAt": pinnedAt, "updatedAt": updatedAt})
		return
	}
	writeJSON(w, 200, items[0])
}

func (s *Server) commentReaction(w http.ResponseWriter, r *http.Request) {
	claims := currentClaims(r)
	if !claimsAllow(claims, "comment.react") {
		writeError(w, http.StatusForbidden, "无权对评论添加表态")
		return
	}
	visible, ok := s.visibleCommentForRequest(w, r, claims)
	if !ok {
		return
	}
	commentID := visible.ID
	reaction := strings.TrimSpace(r.URL.Query().Get("reaction"))
	if r.Method == http.MethodPut && r.Body != nil && r.ContentLength != 0 {
		var request reactToCommentRequest
		if decodeJSON(r, &request) != nil || r.URL.Query().Has("reaction") {
			writeError(w, 400, "请仅通过一种方式提交有效表态")
			return
		}
		reaction = strings.TrimSpace(request.Reaction)
	}
	if !allowedCommentReactions[reaction] {
		writeError(w, http.StatusBadRequest, "表态类型不正确")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "更新评论表态失败")
		return
	}
	defer tx.Rollback(r.Context())
	query := `insert into comment_reactions(comment_id,user_id,reaction)
		values($1,$2,$3) on conflict do nothing`
	if r.Method == http.MethodDelete {
		query = `delete from comment_reactions where comment_id=$1 and user_id=$2 and reaction=$3`
	} else {
		var writable bool
		err = tx.QueryRow(r.Context(), `select status='published' from comments where id=$1 for share`, commentID).Scan(&writable)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && !writable) {
			writeAPIError(w, http.StatusConflict, "COMMENT_NOT_REACTABLE", "当前评论不可表态", 0, nil)
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "读取评论状态失败")
			return
		}
	}
	result, err := tx.Exec(r.Context(), query, commentID, claims.Subject, reaction)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "更新评论表态失败")
		return
	}
	if result.RowsAffected() == 0 {
		skipRequestActivity(r)
	} else if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist comment interaction activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "更新评论表态失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"active": r.Method != http.MethodDelete})
}

func (s *Server) commentWatch(w http.ResponseWriter, r *http.Request) {
	// Watch ownership and state are private to the current user.
	skipRequestActivity(r)
	claims := currentClaims(r)
	if !claimsAllow(claims, "comment.watch") {
		writeError(w, http.StatusForbidden, "无权插眼评论")
		return
	}
	visible, ok := s.visibleCommentForRequest(w, r, claims)
	if !ok {
		return
	}
	commentID := visible.ID
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		state, err := s.queryCommentWatch(r.Context(), claims.Subject, commentID)
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, http.StatusOK, commentWatchState{})
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "读取插眼状态失败")
			return
		}
		writeJSON(w, http.StatusOK, state)
	case http.MethodPut:
		state, err := s.ensureCommentWatch(r.Context(), claims.Subject, commentID)
		if err != nil {
			if errors.Is(err, errCommentWatchLimitExceeded) {
				writeError(w, http.StatusBadRequest, "最多只能同时插眼 2000 条评论")
			} else {
				writeError(w, http.StatusInternalServerError, "插眼失败")
			}
			return
		}
		writeJSON(w, http.StatusOK, state)
	case http.MethodDelete:
		_, err := s.db.Exec(r.Context(), `update comment_watches set status='cancelled',cancelled_at=now(),
			muted_until=null,muted_forever=false,updated_at=now()
			where user_id=$1 and comment_id=$2 and status='active'`, claims.Subject, commentID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "取消插眼失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"active": false})
	}
}

func (s *Server) myCommentWatches(w http.ResponseWriter, r *http.Request) {
	skipRequestActivity(r)
	claims := currentClaims(r)
	if !claimsAllow(claims, "comment.watch") {
		writeError(w, http.StatusForbidden, "无权查看评论插眼")
		return
	}
	limit := boundedLimit(r.URL.Query().Get("limit"), 30, 100)
	filter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("filter")))
	switch filter {
	case "", "all":
		filter = "all"
	case "unread":
	case "muted", "unavailable":
	default:
		writeError(w, http.StatusBadRequest, "插眼筛选方式不正确")
		return
	}
	sortName := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("sort")))
	switch sortName {
	case "", "activity":
		sortName = "activity"
	case "created":
	case "unread":
	default:
		writeError(w, http.StatusBadRequest, "插眼排序方式不正确")
		return
	}
	scope := commentWatchCursorScope(claims.Subject, filter)
	var cursor *commentWatchPageCursor
	var err error
	if rawCursor := strings.TrimSpace(r.URL.Query().Get("cursor")); rawCursor != "" {
		cursor, err = decodeCommentWatchPageCursor(rawCursor, scope, sortName)
		if err != nil {
			writeError(w, http.StatusBadRequest, "插眼游标不正确")
			return
		}
	}
	type watchRow struct {
		id, commentID, targetID        int64
		publicID, targetType           string
		targetVersionID                *int64
		mutedUntil                     *time.Time
		mutedForever                   bool
		unreadCount, watchedReplyCount int
		createdAt, lastActivityAt      time.Time
	}
	values := make([]watchRow, 0, limit+1)
	targetsByIdentity := make(map[commentTargetIdentity]commentTargetInfo)
	cursorFor := func(row watchRow) *commentWatchPageCursor {
		return &commentWatchPageCursor{Version: commentPageCursorVersion, Scope: scope, Sort: sortName, UnreadCount: row.unreadCount, LastActivityAt: row.lastActivityAt, CreatedAt: row.createdAt, ID: row.id}
	}
	// Body-free probes stop at the account quota. Only hydrate the selected
	// page after both comment and target visibility have been checked.
	const batchSize = 101
	for scanned := 0; scanned < maxActiveCommentWatches && len(values) <= limit; {
		query, args := buildCommentWatchPageQuery(claims.Subject, batchSize-1, filter, sortName, cursor)
		rows, err := s.db.Query(r.Context(), query, args...)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "读取我的插眼失败")
			return
		}
		batch := make([]watchRow, 0, batchSize)
		for rows.Next() {
			var value watchRow
			if err = rows.Scan(&value.id, &value.publicID, &value.commentID, &value.mutedUntil, &value.mutedForever,
				&value.unreadCount, &value.watchedReplyCount, &value.createdAt, &value.lastActivityAt,
				&value.targetType, &value.targetID, &value.targetVersionID); err != nil {
				rows.Close()
				writeError(w, http.StatusInternalServerError, "读取我的插眼失败")
				return
			}
			batch = append(batch, value)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "读取我的插眼失败")
			return
		}
		keys := make([]commentTargetIdentity, 0, len(batch))
		for _, row := range batch {
			if row.commentID != 0 {
				keys = append(keys, newCommentTargetIdentity(row.targetType, row.targetID, row.targetVersionID))
			}
		}
		targets, err := s.queryCommentTargetsByInternal(r.Context(), keys, claims)
		if err != nil {
			writeError(w, 500, "读取插眼目标失败")
			return
		}
		for _, row := range batch {
			identity := newCommentTargetIdentity(row.targetType, row.targetID, row.targetVersionID)
			target, found := targets[identity]
			if (row.commentID == 0 || !found) != (filter == "unavailable") {
				continue
			}
			values = append(values, row)
			if filter != "unavailable" {
				targetsByIdentity[identity] = target
			}
			if len(values) > limit {
				break
			}
		}
		scanned += len(batch)
		if len(batch) < batchSize {
			break
		}
		cursor = cursorFor(batch[len(batch)-1])
	}
	hasMore := len(values) > limit
	if hasMore {
		values = values[:limit]
	}
	commentIDs := make([]int64, 0, len(values))
	for _, value := range values {
		identity := newCommentTargetIdentity(value.targetType, value.targetID, value.targetVersionID)
		if _, visible := targetsByIdentity[identity]; visible {
			commentIDs = append(commentIDs, value.commentID)
		}
	}
	comments, err := s.queryCommentItems(r.Context(), commentIDs, false, 0, claims)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取插眼评论失败")
		return
	}
	commentsByID := make(map[int64]commentResponse, len(comments))
	for _, comment := range comments {
		commentsByID[comment.internalID] = comment
	}
	items := make([]any, 0, len(values))
	for _, value := range values {
		identity := newCommentTargetIdentity(value.targetType, value.targetID, value.targetVersionID)
		target, visible := targetsByIdentity[identity]
		comment, found := commentsByID[value.commentID]
		if !visible || !found {
			items = append(items, map[string]any{"id": value.publicID, "unavailable": true})
			continue
		}
		items = append(items, commentWatchListItem{
			ID: value.publicID, Comment: comment, Target: target, MutedUntil: value.mutedUntil,
			MutedForever: value.mutedForever, UnreadCount: value.unreadCount,
			WatchedReplies: value.watchedReplyCount, CreatedAt: value.createdAt, LastActivityAt: value.lastActivityAt,
		})
	}
	nextCursor := ""
	if hasMore && len(values) > 0 {
		nextCursor = encodeCommentWatchPageCursor(*cursorFor(values[len(values)-1]))
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "nextCursor": nextCursor})
}

func (request createCommentRequest) digest() []byte {
	raw, _ := json.Marshal([]any{request.Body, request.ParentID, request.AttachmentFileIDs})
	h := sha256.Sum256(raw)
	return h[:]
}

func requestKey(r *http.Request, body string) (string, error) {
	values := r.Header.Values("Idempotency-Key")
	if strings.ContainsAny(body, "\r\n\x00") || strings.ContainsAny(r.Header.Get("Idempotency-Key"), "\r\n\x00") {
		return "", errors.New("invalid Idempotency-Key")
	}
	header := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	body = strings.TrimSpace(body)
	if len(values) > 1 || len(values) > 0 && header == "" || header != "" && body != "" && body != header {
		return "", errors.New("conflicting or empty Idempotency-Key")
	}
	if header == "" {
		header = body
	}
	if len(header) > 128 {
		return "", errors.New("invalid Idempotency-Key")
	}
	return header, nil
}

// Cancellation only needs the owner's watch identity. An explicit list lets
// clients release unavailable subscriptions without learning the target IDs.
func (s *Server) cancelCommentWatches(w http.ResponseWriter, r *http.Request) {
	skipRequestActivity(r)
	claims := currentClaims(r)
	if !claimsAllow(claims, "comment.watch") {
		writeError(w, 403, "无权管理评论插眼")
		return
	}
	var request struct {
		IDs []string `json:"watchIds"`
	}
	if r.Method == http.MethodDelete {
		request.IDs = []string{r.PathValue("watchId")}
	} else if decodeJSON(r, &request) != nil || len(request.IDs) == 0 || len(request.IDs) > 100 {
		writeError(w, 400, "请选择 1 到 100 条插眼记录")
		return
	}
	for _, id := range request.IDs {
		if !validCatalogPublicID(id) {
			writeError(w, 400, "插眼标识无效")
			return
		}
	}
	tag, err := s.db.Exec(r.Context(), `with selected as materialized (
        select id from comment_watches where user_id=$1 and public_id=any($2::text[]) and status='active' order by id for update
    ) update comment_watches set status='cancelled',cancelled_at=now(),muted_until=null,muted_forever=false,updated_at=now()
    where id in(select id from selected)`, claims.Subject, request.IDs)
	if err != nil {
		writeError(w, 500, "取消插眼失败")
		return
	}
	writeJSON(w, 200, map[string]any{"cancelled": tag.RowsAffected()})
}

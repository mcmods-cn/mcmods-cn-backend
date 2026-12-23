package httpapi

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"golang.org/x/text/unicode/norm"

	"mcmods-cn-backend/internal/queue"
	"mcmods-cn-backend/internal/security"
)

func (s *Server) commentWatchItem(w http.ResponseWriter, r *http.Request) {
	skipRequestActivity(r)
	claims := currentClaims(r)
	if !claimsAllow(claims, "comment.watch") {
		writeError(w, http.StatusForbidden, "无权管理评论插眼")
		return
	}
	watchID := strings.ToLower(strings.TrimSpace(r.PathValue("watchId")))
	if _, err := s.resolveVisibleCommentWatch(r.Context(), watchID, claims.Subject, claims); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "插眼记录不存在或当前不可见")
		} else {
			writeError(w, http.StatusInternalServerError, "读取插眼目标失败")
		}
		return
	}
	switch r.Method {
	case http.MethodPost:
		tx, err := s.db.Begin(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "更新插眼已读状态失败")
			return
		}
		defer tx.Rollback(r.Context())
		var numericWatchID int64
		if err = tx.QueryRow(r.Context(), `select id from comment_watches
			where public_id=$1 and user_id=$2 and status='active' for update`, watchID, claims.Subject).Scan(&numericWatchID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				writeError(w, http.StatusNotFound, "插眼记录不存在")
			} else {
				writeError(w, http.StatusInternalServerError, "更新插眼已读状态失败")
			}
			return
		}
		// Read a fresh READ COMMITTED snapshot after obtaining the watch lock.
		// Concurrent delivery increments wait until this mark-read commits.
		tag, err := tx.Exec(r.Context(), `with marked as (
            update comment_watch_replies set read_at=now() where watch_id=$1 and read_at is null
            returning comment_id,created_at
        )
        update comment_watches set unread_count=0,last_read_comment_id=coalesce((
            select comment_id from marked order by created_at desc,comment_id desc limit 1
        ),last_read_comment_id),updated_at=now() where id=$1`, numericWatchID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "更新插眼已读状态失败")
			return
		}
		if tag.RowsAffected() == 0 {
			writeError(w, http.StatusNotFound, "插眼记录不存在")
			return
		}
		if err = tx.Commit(r.Context()); err != nil {
			writeError(w, http.StatusInternalServerError, "更新插眼已读状态失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"read": true})
	case http.MethodPatch:
		var request updateCommentWatchRequest
		if decodeJSON(r, &request) != nil {
			writeError(w, http.StatusBadRequest, "请求格式不正确")
			return
		}
		var mutedUntil *time.Time
		mutedForever := false
		now := time.Now()
		switch strings.ToLower(strings.TrimSpace(request.Mute)) {
		case "", "none":
		case "1h":
			value := now.Add(time.Hour)
			mutedUntil = &value
		case "24h":
			value := now.Add(24 * time.Hour)
			mutedUntil = &value
		case "7d":
			value := now.Add(7 * 24 * time.Hour)
			mutedUntil = &value
		case "forever":
			mutedForever = true
		default:
			writeError(w, http.StatusBadRequest, "静音时间不正确")
			return
		}
		tag, err := s.db.Exec(r.Context(), `update comment_watches set muted_until=$3,muted_forever=$4,updated_at=now()
			where public_id=$1 and user_id=$2 and status='active'`, watchID, claims.Subject, mutedUntil, mutedForever)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "更新插眼设置失败")
			return
		}
		if tag.RowsAffected() == 0 {
			writeError(w, http.StatusNotFound, "插眼记录不存在")
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"updated": true})
	}
}

func (s *Server) queryCommentItems(ctx context.Context, ids []int64, includeTree bool, maxDepth int, claims security.Claims) ([]commentResponse, error) {
	var reader commentQueryer = s.db
	var tx pgx.Tx
	var err error
	if includeTree && len(ids) > 0 {
		tx, err = s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			return nil, err
		}
		defer tx.Rollback(ctx)
		reader = tx
	}
	items, err := queryCommentItemsWithQueryer(ctx, reader, ids, includeTree, maxDepth, claims.Subject)
	if err == nil && tx != nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		return nil, err
	}
	authorIDs := make([]int64, len(items))
	for index := range items {
		authorIDs[index] = items[index].Author.internalID
	}
	online := s.cache.UsersOnline(ctx, authorIDs, time.Now(), s.cache.Config().PresenceTTL)
	for index := range items {
		items[index].Author.OnlineStatus = mapPublicOnlineVisibility(items[index].Author.showOnline, online[items[index].Author.internalID])
	}
	ossCfg := s.ossConfigFromSettings(ctx)
	avatarURLs := make([]string, len(items))
	for index := range items {
		avatarURLs[index] = items[index].Author.AvatarURL
	}
	avatarURLs, err = s.resolveStoredOSSImageURLsWithConfig(ctx, ossCfg, avatarURLs)
	if err != nil {
		return nil, err
	}
	for index := range items {
		items[index].Author.AvatarURL = avatarURLs[index]
	}
	if err = s.annotateCommentPermissions(ctx, items, claims); err != nil {
		return nil, err
	}
	if err = s.annotateCommentAttachments(ctx, items); err != nil {
		return nil, err
	}
	return items, nil
}

var errCommentAttachmentUnavailable = errors.New("comment attachment is unavailable")

func bindCommentAttachmentsTx(ctx context.Context, tx pgx.Tx, commentID, userID int64, publicFileIDs []string) error {
	if len(publicFileIDs) == 0 {
		return nil
	}
	tag, err := tx.Exec(ctx, `insert into comment_attachments(comment_id,attachment_file_id)
		select $1,file.id from oss_files file
		where file.public_id=any($2::text[]) and file.uploader_id=$3 and file.status='active'
		  and file.scan_status in ('pending','clean','trusted_generated')
		on conflict(comment_id,attachment_file_id) do nothing`, commentID, publicFileIDs, userID)
	if err != nil {
		return err
	}
	if int(tag.RowsAffected()) != len(publicFileIDs) {
		return errCommentAttachmentUnavailable
	}
	return nil
}

type commentLogAttachmentJobMessage struct {
	JobID int64 `json:"jobId"`
}

func enqueueCommentLogAttachmentJobsTx(
	ctx context.Context,
	tx pgx.Tx,
	commentID int64,
	userID int64,
	publicFileIDs []string,
) error {
	if len(publicFileIDs) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `select file.id,file.public_id,coalesce(nullif(file.source_original_name,''),file.original_name)
		from comment_attachments attachment join oss_files file on file.id=attachment.attachment_file_id
		where attachment.comment_id=$1 and file.public_id=any($2::text[]) and file.uploader_id=$3 and file.status='active'
		order by file.id for update of attachment`, commentID, publicFileIDs, userID)
	if err != nil {
		return err
	}
	type attachmentCandidate struct {
		fileID   int64
		publicID string
		name     string
	}
	candidates := make([]attachmentCandidate, 0, len(publicFileIDs))
	for rows.Next() {
		var candidate attachmentCandidate
		if err = rows.Scan(&candidate.fileID, &candidate.publicID, &candidate.name); err != nil {
			break
		}
		candidates = append(candidates, candidate)
	}
	rows.Close()
	if err == nil {
		err = rows.Err()
	}
	if err != nil {
		return err
	}
	for _, candidate := range candidates {
		if !isCommentLogAttachmentName(candidate.name) {
			continue
		}
		tag, updateErr := tx.Exec(ctx, `update comment_attachments set kind='log',processing_status='processing'
			where comment_id=$1 and attachment_file_id=$2`, commentID, candidate.fileID)
		if updateErr != nil {
			return updateErr
		}
		if tag.RowsAffected() != 1 {
			return errCommentAttachmentUnavailable
		}
		var jobID int64
		var status string
		err = tx.QueryRow(ctx, `insert into comment_log_attachment_jobs(comment_id,attachment_file_id,requested_by)
			values($1,$2,$3) on conflict(comment_id,attachment_file_id) do nothing returning id,status`,
			commentID, candidate.fileID, userID).Scan(&jobID, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			err = tx.QueryRow(ctx, `select id,status from comment_log_attachment_jobs
				where comment_id=$1 and attachment_file_id=$2`, commentID, candidate.fileID).Scan(&jobID, &status)
		}
		if err != nil {
			return err
		}
		if status == "completed" {
			continue
		}
		if err = enqueueCommentLogJobTx(ctx, tx, jobID); err != nil {
			return err
		}
	}
	return nil
}

func enqueueCommentLogJobTx(ctx context.Context, tx pgx.Tx, jobID int64) error {
	_, err := queue.EnqueueTx(ctx, tx, "comment_log_attachment", "comment.log_attachment.requested",
		"comment_log_attachment_job", strconv.FormatInt(jobID, 10), "", commentLogAttachmentJobMessage{JobID: jobID})
	return err
}

// The caller owns the parent row. Rejection invalidates an in-flight lease
// without charging the attempt. A permanent processing error is never reset.
func syncModeratedLogJobsTx(ctx context.Context, tx pgx.Tx, id, authorID int64, next string) error {
	if next == "hidden" {
		_, err := tx.Exec(ctx, `update comment_log_attachment_jobs set
 attempts=attempts-case when status='processing' then 1 else 0 end,status='paused',locked_by='',lease_expires_at=null,updated_at=clock_timestamp()
 where comment_id=$1 and status in ('queued','processing')`, id)
		return err
	}
	rows, err := tx.Query(ctx, `with eligible as materialized (
 select attachment.attachment_file_id from comment_attachments attachment
 join (select * from oss_files where `+eligibleLogShareSourceSQL+`) file on file.id=attachment.attachment_file_id
 where attachment.comment_id=$1 and file.uploader_id=$2 and attachment.kind='log'
 and attachment.processing_status='processing' order by file.id for share
 )
 update comment_log_attachment_jobs job set status='queued',next_attempt_at=clock_timestamp(),updated_at=clock_timestamp()
 from eligible where job.comment_id=$1 and job.requested_by=$2 and job.attachment_file_id=eligible.attachment_file_id
 and job.status='paused' and job.attempts<job.max_attempts returning job.id`, id, authorID)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, jobID := range ids {
		if err = enqueueCommentLogJobTx(ctx, tx, jobID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) annotateCommentAttachments(ctx context.Context, items []commentResponse) error {
	if len(items) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(items))
	byID := make(map[int64]*commentResponse, len(items))
	for index := range items {
		items[index].Attachments = []commentAttachment{}
		if items[index].Deleted {
			continue
		}
		ids = append(ids, items[index].internalID)
		byID[items[index].internalID] = &items[index]
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := s.db.Query(ctx, `select binding.comment_id,file.public_id,
		coalesce(nullif(file.source_original_name,''),file.original_name),file.content_type,file.size_bytes,
		file.status,file.scan_status,binding.kind,binding.processing_status,
		coalesce(share.public_code,''),coalesce(share.status,''),share.expires_at
		from comment_attachments binding
		join oss_files file on file.id=binding.attachment_file_id
		left join comment_log_bindings log_binding on log_binding.comment_id=binding.comment_id and log_binding.attachment_file_id=binding.attachment_file_id
		left join log_shares share on share.id=log_binding.log_share_id
		where binding.comment_id=any($1::bigint[]) order by binding.created_at,binding.attachment_file_id`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var commentID int64
		var attachment commentAttachment
		var fileStatus, scanStatus, attachmentKind, processingStatus, publicCode, shareStatus string
		var expiresAt *time.Time
		if err = rows.Scan(&commentID, &attachment.FileID, &attachment.FileName, &attachment.ContentType,
			&attachment.SizeBytes, &fileStatus, &scanStatus, &attachmentKind, &processingStatus,
			&publicCode, &shareStatus, &expiresAt); err != nil {
			return err
		}
		item := byID[commentID]
		if item == nil {
			continue
		}
		if attachmentKind == "log" || isCommentLogAttachmentName(attachment.FileName) {
			attachment.Kind = "log"
			attachment.Status = defaultString(shareStatus, processingStatus)
			if shareStatus == "ready" && expiresAt != nil && expiresAt.After(time.Now()) {
				attachment.URL = "/log/s/" + publicCode
			} else if shareStatus == "ready" {
				attachment.Status = "expired"
			}
		} else {
			attachment.Kind = "file"
			switch {
			case fileStatus != "active":
				attachment.Status = "unavailable"
			case scanStatus == "clean" || scanStatus == "trusted_generated":
				attachment.Status = "ready"
				attachment.URL = "/api/v1/comments/" + item.ID + "/attachments/" + attachment.FileID + "/download"
			default:
				attachment.Status = "scanning"
			}
		}
		item.Attachments = append(item.Attachments, attachment)
	}
	return rows.Err()
}

func isCommentLogAttachmentName(fileName string) bool {
	baseName := norm.NFC.String(filepath.Base(strings.TrimSpace(fileName)))
	extension := strings.ToLower(filepath.Ext(baseName))
	return extension == ".log" || extension == ".zip" && strings.Contains(baseName, "错误报告")
}

func (s *Server) downloadCommentAttachment(w http.ResponseWriter, r *http.Request) {
	commentPublicID := strings.ToLower(strings.TrimSpace(r.PathValue("commentId")))
	filePublicID := strings.ToLower(strings.TrimSpace(r.PathValue("fileId")))
	if commentPublicID == "" || filePublicID == "" {
		writeError(w, http.StatusBadRequest, "评论附件地址不正确")
		return
	}
	visible, err := s.resolveVisibleComment(r.Context(), commentPublicID, currentClaims(r))
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && visible.Status != "published") {
		writeError(w, http.StatusNotFound, "评论附件不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取评论附件失败")
		return
	}
	commentID := visible.ID
	var objectKey, fileName string
	err = s.db.QueryRow(r.Context(), `select file.object_key,coalesce(nullif(file.source_original_name,''),file.original_name)
		from comment_attachments attachment
		join oss_files file on file.id=attachment.attachment_file_id
		join comments c on c.id=attachment.comment_id
        where attachment.comment_id=$1 and file.public_id=$2 and file.status='active' and c.status='published'
          and attachment.kind<>'log' and not exists(select 1 from user_blocks b where b.blocker_id=$3 and b.blocked_id=c.author_id)
		  and file.scan_status in ('clean','trusted_generated')`, commentID, filePublicID, currentClaims(r).Subject).Scan(&objectKey, &fileName)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && isCommentLogAttachmentName(fileName)) {
		writeError(w, http.StatusNotFound, "评论附件不存在或仍在安全扫描中")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取评论附件失败")
		return
	}
	s.redirectOSSObjectAccess(w, r, objectKey, ossObjectAccessOptions{ContentDisposition: downloadContentDisposition(fileName)})
}

const maxCommentListPreviewReplies = 64

// Breadth first, one bounded index probe per visible parent. A second
// reply cannot displace another root's first reply. The next level only
// expands emitted parents, so blocked or hidden branches cannot float up.
func commentPreviewIDs(ctx context.Context, q commentQueryer, roots []int64, maxDepth int, viewerID int64) ([]int64, error) {
	ids := append([]int64(nil), roots...)
	parents := roots
	remaining := maxCommentListPreviewReplies
	for depth := 1; depth <= maxDepth && remaining > 0 && len(parents) > 0; depth++ {
		rows, err := q.Query(ctx, `select id from (
            select child.id,p.ord,row_number() over(partition by p.ord order by child.created_at,child.id) as turn
            from unnest($1::bigint[]) with ordinality p(id,ord)
            cross join lateral (
                select c.id,c.created_at from comments c where c.parent_id=p.id and c.depth<=$2
                and c.status in ('published','deleted') and not exists(
                    select 1 from user_blocks b where b.blocker_id=$3 and b.blocked_id=c.author_id)
                order by c.created_at,c.id limit $4
            ) child
        ) ranked order by turn,ord limit $4`, parents, maxDepth, viewerID, remaining)
		if err != nil {
			return nil, err
		}
		parents = nil
		for rows.Next() {
			var id int64
			if err = rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			parents = append(parents, id)
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return nil, err
		}
		ids = append(ids, parents...)
		remaining -= len(parents)
	}
	return ids, nil
}

func queryCommentItemsWithQueryer(ctx context.Context, queryer commentQueryer, ids []int64, includeTree bool, maxDepth int, viewerID int64) ([]commentResponse, error) {
	if len(ids) == 0 {
		return []commentResponse{}, nil
	}
	if includeTree {
		var err error
		ids, err = commentPreviewIDs(ctx, queryer, ids, maxDepth, viewerID)
		if err != nil {
			return nil, err
		}
	}
	rows, err := queryer.Query(ctx, `select c.id,c.public_id,c.floor_number,coalesce(parent.public_id,''),
		coalesce(root.public_id,''),c.depth,c.body,c.status,greatest(c.child_count-coalesce(hidden.children,0),0),greatest(c.descendant_count-coalesce(hidden.descendants,0),0),c.hot_score,
		author.id,author.public_id,author.username,author.avatar_url,author.show_online_status,
		case when parent.status='published' and parent_block.blocker_id is null then coalesce(parent_author.username,'') else '' end,
		case when parent.status='published' and parent_block.blocker_id is null then parent.body else '' end,
		case when parent.status='published' and parent_block.blocker_id is null then 'published' else 'deleted' end,
		c.created_at,c.updated_at,c.pinned_at,
		coalesce(watch.public_id,''),coalesce(watch.status,''),watch.muted_until,
		coalesce(watch.muted_forever,false),coalesce(`+visibleWatchUnreadSQL+`,0),coalesce(watch.watched_reply_count,0),
		coalesce(reaction_summary.names,array[]::text[]),
		coalesce(reaction_summary.counts,array[]::bigint[]),
		coalesce(reaction_summary.selected,array[]::text[])
		from comments c
		join users author on author.id=c.author_id
		left join comments parent on parent.id=c.parent_id
		left join users parent_author on parent_author.id=parent.author_id
		left join user_blocks parent_block on parent_block.blocker_id=$2 and parent_block.blocked_id=parent.author_id
		left join comments root on root.id=c.root_id
		left join comment_watches watch on watch.comment_id=c.id and watch.user_id=$2
		left join lateral (
			select array_agg(grouped.reaction order by grouped.reaction) names,
				array_agg(grouped.total order by grouped.reaction) counts,
				array_agg(grouped.reaction order by grouped.reaction) filter(where grouped.selected) selected
			from (
				select reaction.reaction,count(*) total,bool_or(reaction.user_id=$2) selected
				from comment_reactions reaction
				where reaction.comment_id=c.id
				group by reaction.reaction
			) grouped
		) reaction_summary on true
        left join lateral (
            select count(*) filter(where path.depth=1) children,count(*) descendants
            from comment_closure path join comments reply on reply.id=path.descendant_id
            join user_blocks b on b.blocked_id=reply.author_id and b.blocker_id=$2
            where path.ancestor_id=c.id and path.depth>0 and reply.status in ('published','deleted')
            and $2::bigint>0 and exists(select 1 from user_blocks where blocker_id=$2)
        ) hidden on true
        where c.id=any($1::bigint[]) and c.status in ('published','deleted')
          and not exists(select 1 from user_blocks block where block.blocker_id=$2 and block.blocked_id=c.author_id)
        order by array_position($1,c.id)`, ids, viewerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]commentResponse, 0)
	for rows.Next() {
		var numericID int64
		var parentID, rootID, status, parentAuthor, parentBody, parentStatus string
		var watchID, watchStatus string
		var mutedUntil *time.Time
		var mutedForever bool
		var watchUnread, watchedReplies int
		var reactionNames, selectedReactions []string
		var reactionCounts []int64
		item := commentResponse{Reactions: map[string]int{}, UserReactions: []string{}}
		if err = rows.Scan(&numericID, &item.ID, &item.FloorNumber, &parentID, &rootID, &item.Depth, &item.Body, &status,
			&item.ChildCount, &item.DescendantCount, &item.HeatScore, &item.Author.internalID, &item.Author.ID, &item.Author.Username,
			&item.Author.AvatarURL, &item.Author.showOnline, &parentAuthor, &parentBody, &parentStatus,
			&item.CreatedAt, &item.UpdatedAt, &item.PinnedAt, &watchID, &watchStatus, &mutedUntil, &mutedForever,
			&watchUnread, &watchedReplies, &reactionNames, &reactionCounts, &selectedReactions); err != nil {
			return nil, err
		}
		item.ParentID = parentID
		item.internalID = numericID
		item.RootID = rootID
		item.Deleted = status == "deleted"
		item.Pinned = item.PinnedAt != nil
		if item.Deleted {
			item.Body = ""
		}
		item.HasMoreReplies = item.ChildCount > 0 && (!includeTree || item.Depth >= maxDepth)
		if parentID != "" {
			item.Parent = &commentParentPreview{
				ID: parentID, AuthorName: parentAuthor, BodySummary: plainCommentSummary(parentBody, 80),
				Deleted: parentStatus == "deleted",
			}
		}
		if watchID != "" {
			item.CurrentUserWatch = &commentWatchState{
				ID: watchID, Active: watchStatus == "active", MutedUntil: mutedUntil,
				MutedForever: mutedForever, UnreadCount: watchUnread, WatchedReplies: watchedReplies,
			}
		}
		for index, reaction := range reactionNames {
			if index < len(reactionCounts) {
				item.Reactions[reaction] = int(reactionCounts[index])
			}
		}
		item.UserReactions = selectedReactions
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if includeTree {
		loadedChildren := make(map[string]int, len(items))
		for _, item := range items {
			loadedChildren[item.ParentID]++
		}
		for index := range items {
			items[index].HasMoreReplies = items[index].ChildCount > loadedChildren[items[index].ID]
		}
	}
	return items, nil
}

const commentOwnershipFieldsSQL = `coalesce(direct_mod.project_code,direct_modpack.public_id,direct_simple.public_id,resource_mod.project_code,''),coalesce(post.author_id,0),coalesce(post.kind,'')`

const commentOwnershipJoinSQL = `from comments comment
		left join mods direct_mod on comment.target_type='mod' and direct_mod.id=comment.target_id
		left join modpacks direct_modpack on comment.target_type='modpack' and direct_modpack.id=comment.target_id
		left join simple_projects direct_simple on comment.target_type=direct_simple.project_type and direct_simple.id=comment.target_id
		left join mod_content_versions resource_version
			on comment.target_type='mod_resource' and resource_version.id=comment.target_version_id
		left join mods resource_mod on resource_mod.id=resource_version.mod_id
		left join community_posts post on comment.target_type='community_post' and post.id=comment.target_id`

type commentModerationAccess struct {
	Moderate   bool
	Pin        bool
	PostAuthor bool
}

func commentModerationCapabilities(actor security.Claims, projectID, postKind string, postAuthorID int64) commentModerationAccess {
	return commentModerationAccess{
		Moderate:   claimsAllow(actor, "comment.moderate") || (projectID != "" && claimsAllow(actor, "project.comment.moderate."+projectID)),
		Pin:        claimsAllow(actor, "comment.pin") || (projectID != "" && claimsAllow(actor, "project.comment.pin."+projectID)),
		PostAuthor: actor.Subject > 0 && actor.Subject == postAuthorID && communityPostAuthorModeratesComments(postKind),
	}
}

func (s *Server) annotateCommentPermissions(ctx context.Context, items []commentResponse, claims security.Claims) error {
	if len(items) == 0 {
		return nil
	}
	commentIDs := make([]string, 0, len(items))
	itemsByID := make(map[string]*commentResponse, len(items))
	for index := range items {
		commentIDs = append(commentIDs, items[index].ID)
		itemsByID[items[index].ID] = &items[index]
	}

	type permissionContext struct {
		CommentID      string
		AuthorID       int64
		TargetType     string
		TargetID       int64
		TargetVersion  *int64
		ProjectID      string
		TargetAuthorID int64
		TargetKind     string
		Root           bool
		AcceptedAnswer bool
	}
	rows, err := s.db.Query(ctx, `select comment.public_id,comment.author_id,
		comment.target_type,comment.target_id,comment.target_version_id,
		`+commentOwnershipFieldsSQL+`,comment.parent_id is null,
		coalesce(post.accepted_comment_id=comment.id,false)
		`+commentOwnershipJoinSQL+`
		where comment.public_id=any($1::text[])`, commentIDs)
	if err != nil {
		return err
	}
	contexts := make([]permissionContext, 0, len(items))
	authorSet := make(map[int64]struct{}, len(items))
	for rows.Next() {
		var value permissionContext
		if err = rows.Scan(&value.CommentID, &value.AuthorID, &value.TargetType, &value.TargetID, &value.TargetVersion,
			&value.ProjectID, &value.TargetAuthorID, &value.TargetKind, &value.Root, &value.AcceptedAnswer); err != nil {
			rows.Close()
			return err
		}
		contexts = append(contexts, value)
		if value.ProjectID != "" {
			authorSet[value.AuthorID] = struct{}{}
		}
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	authorIDs := make([]int64, 0, len(authorSet))
	for authorID := range authorSet {
		authorIDs = append(authorIDs, authorID)
	}
	var authorPermissions map[int64]resolvedUserRootPermissions
	if len(authorIDs) > 0 {
		authorPermissions, err = s.resolveUsersRootPermissions(ctx, authorIDs)
		if err != nil {
			return err
		}
	}
	type badgeKey struct {
		user    int64
		project string
	}
	badges := map[badgeKey]string{}
	targetIdentities := make([]commentTargetIdentity, 0, len(contexts))
	for _, value := range contexts {
		targetIdentities = append(targetIdentities, newCommentTargetIdentity(value.TargetType, value.TargetID, value.TargetVersion))
	}
	targetOwnerBlocks, err := s.commentTargetOwnersBlockUser(ctx, targetIdentities, claims.Subject)
	if err != nil {
		return err
	}

	for _, value := range contexts {
		item := itemsByID[value.CommentID]
		if item == nil {
			continue
		}
		if value.ProjectID != "" {
			key := badgeKey{value.AuthorID, value.ProjectID}
			role, seen := badges[key]
			if !seen {
				role = commentProjectRoleFromPermissions(authorPermissions[value.AuthorID].Permissions, value.ProjectID)
				badges[key] = role
			}
			item.Author.ProjectRole = role
		}
		if claims.Subject == 0 {
			continue
		}
		access := commentModerationCapabilities(claims, value.ProjectID, value.TargetKind, value.TargetAuthorID)
		own := claims.Subject == value.AuthorID
		targetOwnerBlocksViewer := targetOwnerBlocks[newCommentTargetIdentity(value.TargetType, value.TargetID, value.TargetVersion)]
		item.CanEdit = !item.Deleted && (access.Moderate || own && claimsAllow(claims, "comment.edit.own"))
		item.CanDelete = !item.Deleted && !value.AcceptedAnswer && (access.Moderate || access.PostAuthor || own && claimsAllow(claims, "comment.delete.own"))
		item.CanPin = value.Root && !item.Deleted && (access.Pin || access.PostAuthor)
		item.CanReply = item.Depth < maxCommentDepth && !item.Deleted && claimsAllow(claims, "comment.create") && !targetOwnerBlocksViewer
		item.CanReact = !item.Deleted && claimsAllow(claims, "comment.react")
		item.CanReport = !item.Deleted && !own && claimsAllow(claims, "report.create")
		item.CanWatch = claimsAllow(claims, "comment.watch")
	}
	return nil
}

func communityPostAuthorModeratesComments(kind string) bool {
	return kind == "tutorial" || kind == "discussion"
}

func commentProjectRoleFromPermissions(permissions []security.PermissionRule, projectID string) string {
	identityPermissions := make([]security.PermissionRule, 0, len(permissions))
	for _, permission := range permissions {
		// Administrative wildcards authorize actions, but must not assert that an
		// administrator belongs to every project. Identity badges require an
		// explicit project identity permission or its dedicated wildcard.
		if permission.Code == "admin.*" || permission.Code == "*" {
			continue
		}
		identityPermissions = append(identityPermissions, permission)
	}
	if permissionRulesAllow(identityPermissions, "project.comment.role.developer."+projectID) {
		return "developer"
	}
	if permissionRulesAllow(identityPermissions, "project.comment.role.editor."+projectID) {
		return "editor"
	}
	return ""
}

func (s *Server) resolveCommentTarget(ctx context.Context, targetType, targetKey string, claims security.Claims) (commentTargetInfo, error) {
	return resolveCommentTargetWithQueryer(ctx, s.db, targetType, targetKey, claims)
}

type commentTargetQueryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

type visibleCommentInfo struct {
	ID     int64
	RootID int64
	Status string
	Target commentTargetInfo
}

func (s *Server) resolveVisibleComment(ctx context.Context, publicID string, claims security.Claims) (visibleCommentInfo, error) {
	return resolveVisibleCommentWithQueryer(ctx, s.db, publicID, claims)
}

func resolveVisibleCommentWithQueryer(ctx context.Context, queryer commentTargetQueryer, publicID string, claims security.Claims) (visibleCommentInfo, error) {
	var result visibleCommentInfo
	var targetType string
	var targetID int64
	var targetVersionID *int64
	err := queryer.QueryRow(ctx, `select id,coalesce(root_id,id),status,target_type,target_id,target_version_id
		from comments where public_id=$1 and status in ('published','deleted')
          and not exists(select 1 from user_blocks b where b.blocker_id=$2 and b.blocked_id=comments.author_id)`,
		strings.ToLower(strings.TrimSpace(publicID)), claims.Subject).Scan(
		&result.ID, &result.RootID, &result.Status, &targetType, &targetID, &targetVersionID,
	)
	if err != nil {
		return visibleCommentInfo{}, err
	}
	result.Target, err = resolveCommentTargetByInternalWithQueryer(ctx, queryer, targetType, targetID, targetVersionID, claims)
	if err != nil {
		return visibleCommentInfo{}, err
	}
	return result, nil
}

func (s *Server) resolveVisibleCommentWatch(ctx context.Context, watchPublicID string, userID int64, claims security.Claims) (visibleCommentInfo, error) {
	var commentPublicID string
	err := s.db.QueryRow(ctx, `select comment.public_id from comment_watches watch
		join comments comment on comment.id=watch.comment_id
		where watch.public_id=$1 and watch.user_id=$2 and watch.status='active'
		  and comment.status in ('published','deleted')`,
		strings.ToLower(strings.TrimSpace(watchPublicID)), userID).Scan(&commentPublicID)
	if err != nil {
		return visibleCommentInfo{}, err
	}
	return s.resolveVisibleComment(ctx, commentPublicID, claims)
}

func resolveCommentTargetWithQueryer(ctx context.Context, queryer commentTargetQueryer, targetType, targetKey string, claims security.Claims) (commentTargetInfo, error) {
	targetType = strings.ToLower(strings.TrimSpace(targetType))
	targetKey = strings.ToLower(strings.TrimSpace(targetKey))
	// The identity lookup is the only public-key-specific part. All route,
	// localization and visibility decisions share the batch projection.
	requested := `select $1::text target_type,internal_id target_id,0::bigint target_version_key from public_routes where entity_type=$1 and public_id=$2`
	switch targetType {
	case "mod_resource":
		resource, version, ok := strings.Cut(targetKey, "~")
		if !ok || !validCatalogPublicID(resource) || !validCatalogPublicID(version) {
			return commentTargetInfo{}, pgx.ErrNoRows
		}
		requested = `select $1::text target_type,e.id target_id,v.id target_version_key from catalog_entities e cross join mod_content_versions v
            where e.public_id=split_part($2,'~',1) and v.public_id=split_part($2,'~',2)`
	case "creator", "player_profile", "ban_record", "tag", "recipe_type":
		table := map[string]string{"creator": "creators", "player_profile": "player_profiles", "ban_record": "ban_records", "tag": "catalog_entities", "recipe_type": "catalog_entities"}[targetType]
		requested = `select $1::text target_type,id target_id,0::bigint target_version_key from ` + table + ` where public_id=$2`
	}
	return querySingleCommentTarget(ctx, queryer, requested, targetType, targetKey, 0, claims)
}

func querySingleCommentTarget(ctx context.Context, q commentTargetQueryer, requested, kind string, key any, version int64, claims security.Claims) (commentTargetInfo, error) {
	var info commentTargetInfo
	branches := commentTargetBranches(map[string]bool{kind: true})
	if len(branches) != 1 {
		return info, pgx.ErrNoRows
	}
	query := `with requested as (select identity.*,$3::bigint version_key,$4::bigint viewer_id,$5::boolean moderator from (` + requested + `) identity) ` + branches[0]
	moderator := claimsAllow(claims, "comment.moderate") || claimsAllow(claims, "admin.*")
	var versionKey int64
	err := q.QueryRow(ctx, query, kind, key, version, claims.Subject, moderator).Scan(&info.Type, &info.InternalID, &versionKey, &info.Key, &info.Title, &info.URL)
	if versionKey != 0 {
		info.VersionID = &versionKey
	}
	return info, err
}

func (s *Server) resolveCommentTargetByInternal(ctx context.Context, targetType string, targetID int64, targetVersionID *int64, claims security.Claims) (commentTargetInfo, error) {
	return resolveCommentTargetByInternalWithQueryer(ctx, s.db, targetType, targetID, targetVersionID, claims)
}

func resolveCommentTargetByInternalWithQueryer(ctx context.Context, queryer commentTargetQueryer, targetType string, targetID int64, targetVersionID *int64, claims security.Claims) (commentTargetInfo, error) {
	identity := newCommentTargetIdentity(targetType, targetID, targetVersionID)
	return querySingleCommentTarget(ctx, queryer, `select $1::text target_type,$2::bigint target_id,$3::bigint target_version_key`, targetType, targetID, identity.VersionKey, claims)
}

func (s *Server) commentIDForTarget(ctx context.Context, publicID string, target commentTargetInfo, viewerID int64) (int64, error) {
	var id int64
	err := s.db.QueryRow(ctx, `select id from comments where public_id=$1 and target_type=$2 and target_id=$3
		and target_version_id is not distinct from $4 and status in ('published','deleted') and not exists(select 1 from user_blocks where blocker_id=$5 and blocked_id=comments.author_id)`,
		publicID, target.Type, target.InternalID, target.VersionID, viewerID).Scan(&id)
	return id, err
}

func (s *Server) queryCommentWatch(ctx context.Context, userID, commentID int64) (commentWatchState, error) {
	return queryCommentWatchWithQueryer(ctx, s.db, userID, commentID)
}

func queryCommentWatchWithQueryer(ctx context.Context, queryer commentTargetQueryer, userID, commentID int64) (commentWatchState, error) {
	var state commentWatchState
	var status string
	err := queryer.QueryRow(ctx, `select public_id,status,muted_until,muted_forever,`+visibleWatchUnreadSQL+`,watched_reply_count
		from comment_watches watch where user_id=$1 and comment_id=$2`, userID, commentID).Scan(
		&state.ID, &status, &state.MutedUntil, &state.MutedForever, &state.UnreadCount, &state.WatchedReplies,
	)
	state.Active = status == "active"
	return state, err
}

const maxActiveCommentWatches = 2_000

var errCommentWatchLimitExceeded = errors.New("watch limit exceeded")

func (s *Server) ensureCommentWatch(ctx context.Context, userID, commentID int64) (commentWatchState, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return commentWatchState{}, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `select pg_advisory_xact_lock(
		hashtextextended('comment-watch-quota:'||$1::bigint::text,0))`, userID); err != nil {
		return commentWatchState{}, err
	}
	state, err := queryCommentWatchWithQueryer(ctx, tx, userID, commentID)
	if err == nil && state.Active {
		if err = tx.Commit(ctx); err != nil {
			return commentWatchState{}, err
		}
		return state, nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return commentWatchState{}, err
	}
	var active int
	if err = tx.QueryRow(ctx, `select count(*) from (
		select 1 from comment_watches where user_id=$1 and status='active' limit $2
	) active_watches`, userID, maxActiveCommentWatches).Scan(&active); err != nil {
		return commentWatchState{}, err
	}
	if active >= maxActiveCommentWatches {
		return commentWatchState{}, errCommentWatchLimitExceeded
	}
	// A new subscription owns a new ID. Cascading the cancelled generation
	// also retires its unread rows and invalidates outstanding delivery intents.
	if _, err = tx.Exec(ctx, `delete from comment_watches where user_id=$1 and comment_id=$2 and status='cancelled'`, userID, commentID); err != nil {
		return commentWatchState{}, err
	}
	_, err = tx.Exec(ctx, `insert into comment_watches(user_id,comment_id) values($1,$2)`, userID, commentID)
	if err != nil {
		return commentWatchState{}, err
	}
	state, err = queryCommentWatchWithQueryer(ctx, tx, userID, commentID)
	if err != nil {
		return commentWatchState{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return commentWatchState{}, err
	}
	return state, nil
}

func isPureCY(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return false
	}
	runes := []rune(value)
	if len(runes) > 0 && strings.ContainsRune("。.!！", runes[len(runes)-1]) {
		value = strings.TrimSpace(string(runes[:len(runes)-1]))
	}
	return value == "cy"
}

// Only strip recognized markup outside code spans. In particular, brackets,
// comparison operators and underscores within a project/version are text.
var (
	commentCodeSpan    = regexp.MustCompile("(?s)```(?:[a-zA-Z0-9_-]*\\r?\\n)?(.*?)```|``(.+?)``|`([^`\\n]+)`")
	commentLink        = regexp.MustCompile(`!?\[([^\]\n]*)\]\((?:[^()\n]|\([^()\n]*\))+\)`)
	commentBlockMarker = regexp.MustCompile(`(?m)^[\t ]{0,3}(?:#{1,6}|>+|[*+-])[\t ]+`)
	commentTag         = regexp.MustCompile(`</?[A-Za-z][A-Za-z0-9-]*(?:\s+[^<>]*)?/?>`)
	commentEmphasis    = regexp.MustCompile(`\*\*([^*\n]+)\*\*|~~([^~\n]+)~~|\*([^*\n]+)\*|(^|[[:space:]])__([^_\n]+)__\b|(^|[[:space:]])_([^_\n]+)_\b`)
)

func plainCommentSummary(value string, maximum int) string {
	var out strings.Builder
	text := func(s string) {
		s = commentBlockMarker.ReplaceAllString(s, "")
		s = commentLink.ReplaceAllString(s, "$1")
		s = commentTag.ReplaceAllString(s, "")
		out.WriteString(commentEmphasis.ReplaceAllString(s, "$1$2$3$4$5$6$7"))
	}
	last := 0
	for _, span := range commentCodeSpan.FindAllStringSubmatchIndex(value, -1) {
		text(value[last:span[0]])
		for i := 2; i < len(span); i += 2 {
			if span[i] >= 0 {
				out.WriteString(value[span[i]:span[i+1]])
				break
			}
		}
		last = span[1]
	}
	text(value[last:])
	return truncateRunes(strings.Join(strings.Fields(out.String()), " "), maximum)
}

func truncateRunes(value string, maximum int) string {
	if utf8.RuneCountInString(value) <= maximum {
		return value
	}
	runes := []rune(value)
	return string(runes[:maximum]) + "…"
}

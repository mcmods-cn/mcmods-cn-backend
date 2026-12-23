package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/jackc/pgx/v5"
	"mcmods-cn-backend/internal/security"
	"strings"
	"time"
)

type reportSnapshotQueryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

type reportTargetVisibility struct {
	RouteType  string
	InternalID int64
	Path       string
}

func (s *Server) validateReportTargetVisibility(
	ctx context.Context,
	queryer reportSnapshotQueryer,
	targetType, publicID string,
	claims security.Claims,
) (reportTargetVisibility, error) {
	if targetType == "comment" {
		var commentTargetType string
		var commentTargetID int64
		var targetVersionID *int64
		err := queryer.QueryRow(ctx, `select target_type,target_id,target_version_id from comments
			where public_id=$1 and status in ('published','deleted')`, publicID).
			Scan(&commentTargetType, &commentTargetID, &targetVersionID)
		if err != nil {
			return reportTargetVisibility{}, err
		}
		if _, err = resolveCommentTargetByInternalWithQueryer(
			ctx, queryer, commentTargetType, commentTargetID, targetVersionID, claims,
		); err != nil {
			return reportTargetVisibility{}, err
		}
		return reportTargetVisibility{}, nil
	}
	if targetType == "user" {
		var exists bool
		if err := queryer.QueryRow(ctx, `select exists(
			select 1 from users where public_id=$1 and status<>'deleted'
		)`, publicID).Scan(&exists); err != nil {
			return reportTargetVisibility{}, err
		}
		if !exists {
			return reportTargetVisibility{}, pgx.ErrNoRows
		}
		return reportTargetVisibility{}, nil
	}
	target, err := resolveFollowProjectTargetWithQueryer(ctx, queryer, publicID, claims)
	if err != nil {
		return reportTargetVisibility{}, err
	}
	actualTargetType := normalizeReportRouteType(target.Type)
	if target.Type == "community_post" {
		var kind string
		if err = queryer.QueryRow(ctx, `select kind from community_posts where id=$1 and status='active'`, target.InternalID).Scan(&kind); err != nil {
			return reportTargetVisibility{}, err
		}
		actualTargetType = normalizeReportRouteType("community_" + kind)
	}
	if actualTargetType != targetType {
		return reportTargetVisibility{}, pgx.ErrNoRows
	}
	return reportTargetVisibility{RouteType: target.Type, InternalID: target.InternalID, Path: target.URL}, nil
}

// Each direction reads at most four index entries (plus the excluded anchor).
// ID ascending breaks timestamp ties on both sides before merging by distance.
func queryReportCommentNeighbors(ctx context.Context, queryer reportSnapshotQueryer, commentID int64, targetType string, targetID int64, versionID *int64, created time.Time) (pgx.Rows, error) {
	return queryer.Query(ctx, `with visible as not materialized (
		select id,created_at from comments where id<>$1 and target_type=$2 and target_id=$3
		and status in ('published','deleted') and coalesce(target_version_id,0)=coalesce($5::bigint,0)
		and target_version_id is not distinct from $5
	), candidates as (
		(select id,created_at from visible where created_at<$4 order by created_at desc,id limit 4)
		union all
		(select id,created_at from visible where created_at>=$4 order by created_at,id limit 4)
	), nearest as (
		select id,abs(extract(epoch from (created_at-$4))) distance from candidates order by distance,id limit 4
	)
	select nearby.public_id,nearby.body,nearby.status,nearby.floor_number,nearby.created_at,author.public_id,author.username
	from nearest join comments nearby on nearby.id=nearest.id join users author on author.id=nearby.author_id
	order by nearest.distance,nearest.id`, commentID, targetType, targetID, created, versionID)
}

func (s *Server) reportTargetSnapshot(
	ctx context.Context,
	queryer reportSnapshotQueryer,
	targetType, publicID string,
	claims security.Claims,
) (map[string]any, reportTargetActor, error) {
	visibility, err := s.validateReportTargetVisibility(ctx, queryer, targetType, publicID, claims)
	if err != nil {
		return nil, reportTargetActor{}, err
	}
	if targetType == "comment" {
		var body, status, authorPublicID, authorName, commentTargetType string
		var commentID, authorID, commentTargetID int64
		var targetVersionID, floorNumber *int64
		var parentPublicID *string
		var created, updated time.Time
		err := queryer.QueryRow(ctx, `select comment.id,comment.body,comment.status,author.id,author.public_id,author.username,
			comment.target_type,comment.target_id,comment.target_version_id,parent.public_id,comment.floor_number,comment.created_at,comment.updated_at
			from comments comment join users author on author.id=comment.author_id
			left join comments parent on parent.id=comment.parent_id
			where comment.public_id=$1 and comment.status in ('published','deleted')`, publicID).
			Scan(&commentID, &body, &status, &authorID, &authorPublicID, &authorName, &commentTargetType, &commentTargetID,
				&targetVersionID, &parentPublicID, &floorNumber, &created, &updated)
		if err != nil {
			return nil, reportTargetActor{}, err
		}
		contextItems := make([]map[string]any, 0, 4)
		rows, queryErr := queryReportCommentNeighbors(ctx, queryer, commentID, commentTargetType, commentTargetID, targetVersionID, created)
		if queryErr != nil {
			return nil, reportTargetActor{}, queryErr
		}
		for rows.Next() {
			var itemID, itemBody, itemStatus, itemAuthorID, itemAuthorName string
			var itemFloor *int64
			var itemCreated time.Time
			if queryErr = rows.Scan(&itemID, &itemBody, &itemStatus, &itemFloor, &itemCreated, &itemAuthorID, &itemAuthorName); queryErr != nil {
				rows.Close()
				return nil, reportTargetActor{}, queryErr
			}
			contextItems = append(contextItems, map[string]any{"id": itemID, "body": itemBody, "status": itemStatus, "floorNumber": itemFloor,
				"createdAt": itemCreated, "authorId": itemAuthorID, "authorName": itemAuthorName})
		}
		if queryErr = rows.Err(); queryErr != nil {
			rows.Close()
			return nil, reportTargetActor{}, queryErr
		}
		rows.Close()
		attachments, queryErr := reportCommentAttachmentSnapshots(ctx, queryer, commentID)
		if queryErr != nil {
			return nil, reportTargetActor{}, queryErr
		}
		return map[string]any{"targetType": "comment", "id": publicID, "body": body, "status": status, "authorId": authorPublicID,
			"authorName": authorName, "commentTargetType": commentTargetType, "commentTargetId": commentTargetID,
			"targetVersionId": targetVersionID, "parentCommentId": parentPublicID, "floorNumber": floorNumber, "createdAt": created,
			"updatedAt": updated, "context": contextItems, "attachments": attachments}, identifiedReportTargetActor(authorID, reportTargetActorAuthor), nil
	}
	if targetType == "user" {
		var id int64
		var username, avatar, signature, status string
		var created, updated time.Time
		err := queryer.QueryRow(ctx, `select id,username,avatar_url,signature,status,created_at,updated_at from users where public_id=$1 and status<>'deleted'`, publicID).
			Scan(&id, &username, &avatar, &signature, &status, &created, &updated)
		return map[string]any{"targetType": "user", "id": publicID, "username": username, "avatarUrl": avatar, "signature": signature, "status": status, "createdAt": created, "updatedAt": updated}, identifiedReportTargetActor(id, reportTargetActorSubject), err
	}
	return s.reportPublicContentSnapshot(
		ctx, queryer, targetType, publicID, visibility.RouteType, visibility.InternalID, visibility.Path,
	)
}

func reportCommentAttachmentSnapshots(ctx context.Context, queryer reportSnapshotQueryer, commentID int64) ([]map[string]any, error) {
	rows, err := queryer.Query(ctx, `select file.public_id,coalesce(nullif(file.source_original_name,''),file.original_name),file.content_type,file.size_bytes,file.sha256,
		binding.kind,binding.processing_status,file.status,file.scan_status,share.public_code,share.status
		from comment_attachments binding join oss_files file on file.id=binding.attachment_file_id
		left join comment_log_bindings log_binding on log_binding.comment_id=binding.comment_id and log_binding.attachment_file_id=binding.attachment_file_id
		left join log_shares share on share.id=log_binding.log_share_id
		where binding.comment_id=$1 order by binding.created_at,binding.attachment_file_id`, commentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var publicID, originalName, contentType, sha256 string
		var sizeBytes int64
		var kind, processingStatus, fileStatus, scanStatus string
		var logShareCode, logShareStatus *string
		if err = rows.Scan(&publicID, &originalName, &contentType, &sizeBytes, &sha256, &kind, &processingStatus, &fileStatus, &scanStatus, &logShareCode, &logShareStatus); err != nil {
			return nil, err
		}
		items = append(items, map[string]any{
			"public_id": publicID, "original_name": originalName, "content_type": contentType,
			"size_bytes": sizeBytes, "sha256": sha256,
			"kind": kind, "processing_status": processingStatus, "file_status": fileStatus, "scan_status": scanStatus,
			"log_share_code": logShareCode, "log_share_status": logShareStatus,
		})
	}
	return items, rows.Err()
}

// reportPublicContentSnapshot captures the mutable public fields reviewers need
// to assess the report later. It deliberately omits private drafts, credentials,
// raw security evidence, and other fields that are not part of the public page.
func (s *Server) reportPublicContentSnapshot(ctx context.Context, queryer reportSnapshotQueryer, targetType, publicID, routeType string, internalID int64, path string) (map[string]any, reportTargetActor, error) {
	var raw []byte
	var actorID *int64
	var actorRole string
	var err error
	switch routeType {
	case "mod":
		actorRole = reportTargetActorSubmitter
		err = queryer.QueryRow(ctx, `select jsonb_build_object(
			'title',mod.primary_name,'secondaryTitle',mod.secondary_name,'summary',mod.summary,'body',mod.body_markdown,
			'category',mod.primary_category,'license',mod.license,'environment',mod.environment,'status',mod.official_status,
			'reviewStatus',mod.review_status,'externalLinks',jsonb_build_object('curseforge',mod.curseforge_project_id,'modrinth',mod.modrinth_project_id,'github',mod.github_project_path),
			'iconUrl',mod.icon_url,'createdAt',mod.created_at,'updatedAt',mod.updated_at,'publishedAt',mod.published_at,
			'submitter',case when submitter.id is null then null else jsonb_build_object('id',submitter.public_id,'name',submitter.username) end),mod.submitted_by
			from mods mod left join users submitter on submitter.id=mod.submitted_by where mod.id=$1`, internalID).Scan(&raw, &actorID)
	case "modpack":
		actorRole = reportTargetActorSubmitter
		err = queryer.QueryRow(ctx, `select jsonb_build_object(
			'title',pack.primary_name,'secondaryTitle',pack.secondary_name,'summary',pack.summary,'body',pack.body_markdown,
			'category',pack.primary_category,'packType',pack.pack_type,'packagingMethod',pack.packaging_method,
			'license',pack.license,'environment',pack.environment,'status',pack.official_status,'sourceStatus',pack.source_status,
			'reviewStatus',pack.review_status,'externalLinks',jsonb_build_object('curseforge',pack.curseforge_project_id,'modrinth',pack.modrinth_project_id),
			'iconUrl',pack.icon_url,'createdAt',pack.created_at,'updatedAt',pack.updated_at,'publishedAt',pack.published_at,
			'submitter',case when submitter.id is null then null else jsonb_build_object('id',submitter.public_id,'name',submitter.username) end),pack.submitted_by
			from modpacks pack left join users submitter on submitter.id=pack.submitted_by where pack.id=$1`, internalID).Scan(&raw, &actorID)
	case "plugin", "map", "resource_pack", "shader_pack", "datapack", "addon":
		actorRole = reportTargetActorSubmitter
		err = queryer.QueryRow(ctx, `select jsonb_build_object(
			'title',project.primary_name,'summary',project.summary,'body',project.body_markdown,'minecraftVersions',project.minecraft_versions,
			'loaders',project.loaders,'categories',project.categories,'features',project.features,'license',project.license,
			'status',project.official_status,'reviewStatus',project.review_status,'iconUrl',project.icon_url,
			'externalLinks',jsonb_build_object('curseforge',project.curseforge_project_id,'modrinth',project.modrinth_project_id),
			'createdAt',project.created_at,'updatedAt',project.updated_at,'publishedAt',project.published_at,
			'submitter',case when submitter.id is null then null else jsonb_build_object('id',submitter.public_id,'name',submitter.username) end),project.submitted_by
			from simple_projects project left join users submitter on submitter.id=project.submitted_by where project.id=$1 and project.project_type=$2`, internalID, routeType).Scan(&raw, &actorID)
	case "community_post":
		actorRole = reportTargetActorAuthor
		err = queryer.QueryRow(ctx, `select jsonb_build_object(
			'title',post.title,'body',post.body_markdown,'kind',post.kind,'category',post.category,'sourceLocale',post.source_locale,
			'minecraftVersions',post.minecraft_versions,'severity',post.severity,'issueUrl',post.issue_url,
			'status',post.status,'reviewStatus',post.review_status,'createdAt',post.created_at,'updatedAt',post.updated_at,'publishedAt',post.published_at,
			'author',jsonb_build_object('id',author.public_id,'name',author.username)),post.author_id
			from community_posts post join users author on author.id=post.author_id where post.id=$1 and post.status='active'`, internalID).Scan(&raw, &actorID)
	case "minecraft_server":
		actorRole = reportTargetActorSubmitter
		err = queryer.QueryRow(ctx, `select jsonb_build_object(
			'title',server.name,'summary',server.short_description,'body',server.body_markdown,'address',server.address,
			'minecraftVersions',server.minecraft_versions,'languages',server.languages,'category',server.primary_tag,
			'dedicatedClient',server.dedicated_client,'whitelist',server.has_whitelist,'onlineMode',server.online_mode,
			'modded',server.modded,'loader',server.loader,'reviewStatus',server.review_status,
			'onlineSnapshot',jsonb_build_object('online',server.last_online,'playersOnline',server.last_players_online,'playersMax',server.last_players_max,'motd',server.last_motd,'minecraftVersion',server.last_minecraft_version,'checkedAt',server.last_checked_at),
			'createdAt',server.created_at,'updatedAt',server.updated_at,'publishedAt',server.published_at,
			'submitter',jsonb_build_object('id',submitter.public_id,'name',submitter.username)),server.submitted_by
			from minecraft_servers server join users submitter on submitter.id=server.submitted_by where server.id=$1`, internalID).Scan(&raw, &actorID)
	case "skin":
		actorRole = reportTargetActorOwner
		err = queryer.QueryRow(ctx, `select jsonb_build_object(
			'title',asset.display_name,'description',asset.description,'kind',asset.kind,'model',asset.model,'tags',asset.tags,
			'visibility',asset.visibility,'reviewStatus',asset.review_status,'status',asset.status,'createdAt',asset.created_at,'updatedAt',asset.updated_at,
			'author',jsonb_build_object('id',author.public_id,'name',author.username)),asset.owner_id
			from skin_assets asset join users author on author.id=asset.owner_id where asset.id=$1 and asset.status='active'`, internalID).Scan(&raw, &actorID)
	case "blueprint":
		actorRole = reportTargetActorOwner
		err = queryer.QueryRow(ctx, `select jsonb_build_object(
			'title',blueprint.title,'body',blueprint.description_markdown,'sourceFormat',blueprint.source_format,
			'dimensions',jsonb_build_array(blueprint.size_x,blueprint.size_y,blueprint.size_z),'blockCount',blueprint.block_count,
			'status',blueprint.status,'reviewStatus',blueprint.review_status,'createdAt',blueprint.created_at,'updatedAt',blueprint.updated_at,
			'author',jsonb_build_object('id',author.public_id,'name',author.username)),blueprint.owner_id
			from blueprints blueprint join users author on author.id=blueprint.owner_id where blueprint.id=$1 and blueprint.status<>'deleted'`, internalID).Scan(&raw, &actorID)
	default:
		return nil, reportTargetActor{}, pgx.ErrNoRows
	}
	if err != nil {
		return nil, reportTargetActor{}, err
	}
	payload := map[string]any{}
	if err = json.Unmarshal(raw, &payload); err != nil {
		return nil, reportTargetActor{}, err
	}
	payload["targetType"] = targetType
	payload["id"] = publicID
	payload["routeEntityType"] = routeType
	payload["canonicalPath"] = path
	payload["capturedAt"] = time.Now().UTC()
	return payload, reportTargetActor{ID: actorID, Role: actorRole}, nil
}

func normalizeReportRouteType(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "shader_pack":
		return "shader"
	case "minecraft_server":
		return "server"
	case "community_discussion":
		return "discussion"
	case "community_bug", "community_issue":
		return "bug"
	case "community_news":
		return "news"
	case "community_tutorial":
		return "tutorial"
	default:
		return strings.ToLower(strings.TrimSpace(value))
	}
}

func reportProjectAccessType(targetType string) (string, bool) {
	switch targetType {
	case "mod", "modpack", "plugin", "map", "resource_pack", "datapack", "addon":
		return targetType, true
	case "shader":
		return "shader_pack", true
	case "server":
		return "minecraft_server", true
	default:
		return "", false
	}
}

func reportModerationRecipientIDs(
	ctx context.Context,
	queryer reportSnapshotQueryer,
	targetType, targetPublicID string,
	actor reportTargetActor,
) ([]int64, error) {
	switch actor.Role {
	case reportTargetActorAuthor, reportTargetActorOwner, reportTargetActorSubject:
		if actor.ID == nil {
			return nil, nil
		}
		return []int64{*actor.ID}, nil
	case reportTargetActorSubmitter:
		projectType, ok := reportProjectAccessType(targetType)
		if !ok {
			return nil, errors.New("report submitter role is only valid for catalog projects")
		}
		rows, err := queryer.Query(ctx, `select distinct user_id from effective_project_access
			where project_type=$1 and project_public_id=$2 and access_level='developer' order by user_id`, projectType, targetPublicID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		recipients := make([]int64, 0)
		for rows.Next() {
			var userID int64
			if err = rows.Scan(&userID); err != nil {
				return nil, err
			}
			recipients = append(recipients, userID)
		}
		return recipients, rows.Err()
	default:
		return nil, errors.New("report target actor role is invalid")
	}
}

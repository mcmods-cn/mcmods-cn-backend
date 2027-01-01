package httpapi

import (
	"context"
	"errors"
	"mcmods-cn-backend/internal/queue"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"mcmods-cn-backend/internal/security"
)

var reviewLockEntityTypes = stringSet(
	"mod", "modpack", "creator", "community_post", "blueprint", "skin",
	"plugin", "map", "resource_pack", "shader_pack", "datapack", "addon",
	"project_changelog",
)

type reviewLockResponse struct {
	Locked       bool       `json:"locked"`
	RequestID    string     `json:"requestId,omitempty"`
	SubmittedAt  *time.Time `json:"submittedAt,omitempty"`
	Subscribed   bool       `json:"subscribed"`
	CanSubscribe bool       `json:"canSubscribe"`
}

func (s *Server) reviewLock(w http.ResponseWriter, r *http.Request) {
	entityType := strings.ToLower(strings.TrimSpace(r.PathValue("entityType")))
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("publicId")))
	if !reviewLockEntityTypes[entityType] || !validCatalogPublicID(publicID) {
		writeError(w, http.StatusBadRequest, "invalid review target")
		return
	}
	claims := currentClaims(r)
	internalID, _, err := resolveReviewLockTarget(r.Context(), s.db, entityType, publicID)
	if err != nil {
		writeReviewLookupError(w, err)
		return
	}
	if allowed, lookupErr := canEditReviewTarget(r.Context(), s.db, currentClaims(r), entityType, internalID, publicID); lookupErr != nil {
		writeReviewLookupError(w, lookupErr)
		return
	} else if !allowed {
		writeError(w, http.StatusForbidden, "permission denied")
		return
	}
	var response reviewLockResponse

	err = s.db.QueryRow(r.Context(), `select request.public_id,request.submitted_at,
		case when $3::bigint>0 then exists(select 1 from review_completion_subscriptions subscription
			where subscription.change_request_id=request.id and subscription.user_id=$3) else false end
		from change_requests request
		where request.aggregate_type=$1 and request.aggregate_key=$2 and request.status='pending'
		order by request.submitted_at,request.id limit 1`, reviewAggregateType(entityType), publicID, claims.Subject).
		Scan(&response.RequestID, &response.SubmittedAt, &response.Subscribed)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusOK, response)
		return
	}
	if err != nil {
		writeReviewLookupError(w, err)
		return
	}
	response.Locked = true
	response.CanSubscribe = claims.Subject > 0 && !response.Subscribed
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) subscribeReviewCompletion(w http.ResponseWriter, r *http.Request) {
	entityType := strings.ToLower(strings.TrimSpace(r.PathValue("entityType")))
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("publicId")))
	if !reviewLockEntityTypes[entityType] || !validCatalogPublicID(publicID) {
		writeError(w, http.StatusBadRequest, "invalid review target")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to start review subscription")
		return
	}
	defer tx.Rollback(r.Context())
	internalID, canonicalPath, err := resolveReviewLockTarget(r.Context(), tx, entityType, publicID)
	if err != nil {
		writeReviewLookupError(w, err)
		return
	}
	if allowed, lookupErr := canEditReviewTarget(r.Context(), tx, currentClaims(r), entityType, internalID, publicID); lookupErr != nil {
		writeReviewLookupError(w, lookupErr)
		return
	} else if !allowed {
		writeError(w, http.StatusForbidden, "permission denied")
		return
	}
	var requestID int64
	if err = tx.QueryRow(r.Context(), `select id from change_requests
		where aggregate_type=$1 and aggregate_key=$2 and status='pending'
		order by submitted_at,id limit 1 for share`, reviewAggregateType(entityType), publicID).Scan(&requestID); errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusConflict, "review has already finished")
		return
	} else if err != nil {
		writeReviewLookupError(w, err)
		return
	}
	targetLabel, targetURL, err := reviewTargetInfoTx(r.Context(), tx, entityType, internalID, publicID, canonicalPath)
	if err != nil {
		writeReviewLookupError(w, err)
		return
	}
	inserted, err := tx.Exec(r.Context(), `insert into review_completion_subscriptions(
		change_request_id,user_id,target_label,target_url) values($1,$2,$3,$4)
		on conflict(change_request_id,user_id) do nothing`, requestID, currentClaims(r).Subject, targetLabel, targetURL)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to subscribe to review completion")
		return
	}
	if inserted.RowsAffected() == 0 {
		skipRequestActivity(r)
	} else if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist review subscription activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save review subscription")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"subscribed": true})
}

// Creator is the shared review aggregate; canonical routes retain the concrete
// author/team kind. Resolve both representations through the authoritative
// creator row, never through a synthetic alias or a same-number foreign route.
func resolveReviewLockTarget(ctx context.Context, query databaseQuery, entityType, publicID string) (int64, string, error) {
	var internalID int64
	var canonicalPath string
	var err error
	if entityType == "creator" {
		err = query.QueryRow(ctx, `select route.internal_id,coalesce(route.canonical_path,'')
   from public_routes route join creators creator
    on creator.id=route.internal_id and creator.public_id=route.public_id and creator.kind=route.entity_type
   where creator.public_id=$1 and route.entity_type in ('author','team')`, publicID).Scan(&internalID, &canonicalPath)
	} else {
		err = query.QueryRow(ctx, `select internal_id,coalesce(canonical_path,'') from public_routes where entity_type=$1 and public_id=$2`, entityType, publicID).Scan(&internalID, &canonicalPath)
	}
	return internalID, canonicalPath, err
}

// Project IDs passed here have already been resolved against their owning row.
func canEditProjectReviewTarget(claims security.Claims, entityType, publicID string) bool {
	if claims.Subject <= 0 {
		return false
	}
	if canReviewAllProjects(claims) {
		return true
	}
	if entityType == "minecraft_server" || entityType == "server" {
		return claimsAllow(claims, "project.edit."+publicID) || claimsAllow(claims, "server.review")
	}
	return canEditProjectRevision(claims, entityType, publicID)
}

func canEditReviewTarget(ctx context.Context, query databaseQuery, claims security.Claims, entityType string, internalID int64, publicID string) (bool, error) {
	if claims.Subject <= 0 {
		return false, nil
	}
	if entityType == "community_post" {
		var authorID int64
		if err := query.QueryRow(ctx, `select author_id from community_posts where id=$1 and status='active'`, internalID).Scan(&authorID); err != nil {
			return false, err
		}
		return claims.Subject == authorID || claimsAllow(claims, "community.edit") || claimsAllow(claims, "admin.*"), nil
	}
	if entityType == "creator" {
		var kind, status string
		var creatorID *int64
		if err := query.QueryRow(ctx, `select kind,review_status,created_by from creators where id=$1 and public_id=$2`, internalID, publicID).Scan(&kind, &status, &creatorID); err != nil {
			return false, err
		}
		visible := status == "approved" || (creatorID != nil && *creatorID == claims.Subject) || claimsAllow(claims, "admin.*") || claimsAllow(claims, "content.review")
		return visible && resolveCreatorCapabilities(claims, kind, publicID).EditProfile, nil
	}

	if changelogTargetTypes[entityType] || entityType == "server" {
		return canEditProjectReviewTarget(claims, entityType, publicID), nil
	}
	if canReviewAllProjects(claims) {
		return true, nil
	}
	switch entityType {
	case "project_changelog":
		var targetType, targetPublicID string
		var targetInternalID int64
		if err := query.QueryRow(ctx, `select target.entity_type,target.internal_id,target.public_id
			from project_changelogs entry join public_routes target on target.id=entry.object_route_id where entry.id=$1`, internalID).
			Scan(&targetType, &targetInternalID, &targetPublicID); err != nil {
			return false, err
		}
		return canEditReviewTarget(ctx, query, claims, targetType, targetInternalID, targetPublicID)
	case "blueprint":
		// Blueprint authors can edit their own uploads without a project grant.
		// The editor reads this lock before it can load the saved cover.
		var ownerID int64
		if err := query.QueryRow(ctx, `select owner_id from blueprints
			where id=$1 and public_id=$2 and status<>'deleted'`, internalID, publicID).Scan(&ownerID); err != nil {
			return false, err
		}
		return claims.Subject == ownerID || claimsAllow(claims, "project.edit."+publicID) || claimsAllow(claims, "blueprint.review"), nil
	case "skin":
		return claimsAllow(claims, "project.edit."+publicID) || claimsAllow(claims, "skin.review"), nil
	default:
		return false, nil
	}
}

func reviewTargetInfoTx(ctx context.Context, tx pgx.Tx, entityType string, internalID int64, publicID, canonicalPath string) (string, string, error) {
	var err error
	label := publicID
	switch entityType {
	case "mod":
		err = tx.QueryRow(ctx, `select primary_name from mods where id=$1`, internalID).Scan(&label)
	case "modpack":
		err = tx.QueryRow(ctx, `select primary_name from modpacks where id=$1`, internalID).Scan(&label)
	case "plugin", "map", "resource_pack", "shader_pack", "datapack", "addon":
		err = tx.QueryRow(ctx, `select primary_name from simple_projects where id=$1 and project_type=$2`, internalID, entityType).Scan(&label)
	case "creator":
		err = tx.QueryRow(ctx, `select name from creators where id=$1`, internalID).Scan(&label)
	case "community_post":
		err = tx.QueryRow(ctx, `select title from community_posts where id=$1`, internalID).Scan(&label)
	case "blueprint":
		err = tx.QueryRow(ctx, `select title from blueprints where id=$1`, internalID).Scan(&label)
	case "skin":
		err = tx.QueryRow(ctx, `select display_name from skin_assets where id=$1`, internalID).Scan(&label)
	case "project_changelog":
		err = tx.QueryRow(ctx, `select target_label from (
			select coalesce(mod.primary_name,modpack.primary_name,project.primary_name,server.name,target.public_id)||' - '||entry.project_version target_label
			from project_changelogs entry join public_routes target on target.id=entry.object_route_id
			left join mods mod on target.entity_type='mod' and mod.id=target.internal_id
			left join modpacks modpack on target.entity_type='modpack' and modpack.id=target.internal_id
			left join simple_projects project on target.entity_type=project.project_type and project.id=target.internal_id
			left join minecraft_servers server on target.entity_type='minecraft_server' and server.id=target.internal_id
			where entry.id=$1) value`, internalID).Scan(&label)
	}
	if strings.TrimSpace(canonicalPath) == "" {
		canonicalPath = "/"
	}
	return label, canonicalPath, err
}

func reviewAggregateType(entityType string) string {
	if simpleProjectTypes[entityType] {
		return simpleProjectAggregate
	}
	return entityType
}

func createReviewCompletionNotificationsTx(ctx context.Context, tx pgx.Tx, requestID int64, status string) error {
	// Admission also locks the request and requires pending status. The high
	// watermark plus notified_at therefore defines a stable, restartable audience.
	var through int64
	var large bool
	if err := tx.QueryRow(ctx, `select coalesce(max(user_id),0),exists(select from review_completion_subscriptions
 where change_request_id=$1 and notified_at is null offset 32 limit 1)
 from review_completion_subscriptions where change_request_id=$1`, requestID).Scan(&through, &large); err != nil {
		return err
	}
	event := notificationEvent{Action: "review_completion_batch", RequestID: requestID, ReviewStatus: status, ThroughUserID: through}
	if large {
		return enqueueReviewPage(ctx, tx, event)
	}
	return drainReviewPage(ctx, tx, event)
}
func enqueueReviewPage(ctx context.Context, tx pgx.Tx, event notificationEvent) error {
	return enqueueNotificationTaskTx(ctx, tx, "review.completion.batch", "change_request", strconv.FormatInt(event.RequestID, 10), "", event)
}
func drainReviewPage(ctx context.Context, tx pgx.Tx, event notificationEvent) error {
	rows, err := tx.Query(ctx, `with selected as (
 select user_id from review_completion_subscriptions where change_request_id=$1 and notified_at is null and user_id<=$2 and user_id>$3
 order by user_id limit 512 for update
 )
 update review_completion_subscriptions s set notified_at=now()
 from selected,change_requests r where r.id=$1 and s.change_request_id=r.id and s.user_id=selected.user_id and s.notified_at is null
 returning s.user_id,s.target_label,s.target_url,r.public_id`, event.RequestID, event.ThroughUserID, event.AfterUserID)
	if err != nil {
		return err
	}
	batch, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (queue.OutboxEntry, error) {
		var userID int64
		var label, url, publicID string
		if err := row.Scan(&userID, &label, &url, &publicID); err != nil {
			return queue.OutboxEntry{}, err
		}
		if userID <= 0 {
			return queue.OutboxEntry{}, errors.New("invalid review recipient")
		}
		return queue.OutboxEntry{EventType: "review.completed", AggregateID: strconv.FormatInt(userID, 10), Payload: notificationEvent{
			Action: "direct", RecipientID: userID, Kind: "system", TemplateKey: "review_completed", TemplateValues: map[string]string{"name": label},
			Data: map[string]any{"targetLabel": label, "url": url, "reviewStatus": event.ReviewStatus, "changeRequestId": publicID},
		}}, nil
	})
	if err != nil {
		return err
	}
	if err = queue.EnqueueBatchTx(ctx, tx, notificationTaskCode, "user", batch); err != nil {
		return err
	}
	if len(batch) < 512 {
		return nil
	}
	for _, entry := range batch {
		uid, err := strconv.ParseInt(entry.AggregateID, 10, 64)
		if err != nil {
			return err
		}
		event.AfterUserID = max(event.AfterUserID, uid)
	}
	return enqueueReviewPage(ctx, tx, event)
}

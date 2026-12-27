package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/activity"
	"mcmods-cn-backend/internal/searchindex"
	"mcmods-cn-backend/internal/security"
)

type creatorLinkPayload struct {
	Type  string `json:"type"`
	URL   string `json:"url"`
	Label string `json:"label"`
}

type creatorMemberPayload struct {
	CreatorID string `json:"creatorId"`
	RoleID    string `json:"roleId"`
	Title     string `json:"title"`
}

type creatorSnapshot struct {
	Kind                string                    `json:"kind"`
	Name                string                    `json:"name"`
	DescriptionMarkdown string                    `json:"descriptionMarkdown"`
	DefaultLocale       string                    `json:"defaultLocale"`
	Localizations       []creatorLocalizationEdit `json:"localizations"`
	AvatarURL           string                    `json:"avatarUrl"`
	AvatarFileID        *string                   `json:"avatarFileId,omitempty"`
	AvatarInternalID    *int64                    `json:"-"`
	Links               []creatorLinkPayload      `json:"links"`
	Members             []creatorMemberPayload    `json:"members,omitempty"`
}

type creatorLocalizationEdit struct {
	Locale          string `json:"locale"`
	ContentMarkdown string `json:"contentMarkdown"`
}

type creatorClaimAttachment struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	SizeBytes int64  `json:"sizeBytes"`
}

type creatorClaimReviewResponse struct {
	ID            string                   `json:"id"`
	InternalID    int64                    `json:"-"`
	CreatorID     string                   `json:"creatorId"`
	Kind          string                   `json:"kind"`
	Name          string                   `json:"name"`
	UserID        string                   `json:"userId"`
	Username      string                   `json:"username"`
	ProofMarkdown string                   `json:"proofMarkdown"`
	Attachments   []creatorClaimAttachment `json:"attachments"`
	Status        string                   `json:"status"`
	CreatedAt     time.Time                `json:"createdAt"`
}

const (
	creatorClaimMaxFiles      = 5
	creatorClaimMaxTotalBytes = int64(10 << 20)
)

type creatorSummary struct {
	PublicID     string `json:"publicId"`
	Kind         string `json:"kind"`
	Name         string `json:"name"`
	AvatarURL    string `json:"avatarUrl"`
	ReviewStatus string `json:"reviewStatus,omitempty"`
	WorkCount    int    `json:"workCount"`
	Claimed      bool   `json:"claimed"`
}

type creatorRoleResponse struct {
	ID           string         `json:"id"`
	Code         string         `json:"code"`
	Name         string         `json:"name"`
	Description  string         `json:"description"`
	Translations map[string]any `json:"translations"`
	Custom       bool           `json:"custom"`
}

type creatorCapabilitySet struct {
	EditProfile   bool
	ManageMembers bool
	CreateRoles   bool
}

func resolveCreatorCapabilities(claims security.Claims, kind, publicID string) creatorCapabilitySet {
	admin := claimsAllow(claims, "admin.*")
	return creatorCapabilitySet{
		EditProfile:   admin || claimsAllow(claims, "creator.edit") || claimsAllow(claims, "creator.edit."+publicID),
		ManageMembers: kind == "team" && (admin || claimsAllow(claims, "team.members.manage")),
		CreateRoles:   admin || claimsAllow(claims, "creator.role.write"),
	}
}

func (s *Server) creators(w http.ResponseWriter, r *http.Request) {
	claims := currentClaims(r)
	admin := claimsAllow(claims, "admin.*") || claimsAllow(claims, "content.review")
	request, err := parseCreatorPageRequest(r.URL.Query(), claims.Subject, admin)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	kind, query := request.Kind, request.Query
	indexedOffset := 0
	if request.Cursor != nil && request.Cursor.Mode == creatorPageModeIndex {
		indexedOffset = request.Cursor.Offset
	}
	var rankedIDs []int64
	indexed := false
	if query != "" && catalogSortUsesSearchIndex(request.Sort) && (request.Cursor == nil || request.Cursor.Mode == creatorPageModeIndex) {
		if searchPageSupported(s.search, request.Limit, indexedOffset) {
			rankedIDs, indexed = s.boundedSearchCandidateIDs(r.Context(), searchindex.SearchRequest{
				Collection: "creators", Query: query, QueryBy: []string{"name", "text"},
				Infix: []string{"fallback", "off"}, SortBy: "_text_match:desc,updated_at:desc",
			})
		}
		if request.Cursor != nil && !indexed {
			writeError(w, http.StatusServiceUnavailable, "creator search cursor is temporarily unavailable")
			return
		}
	}
	if !indexed && query != "" {
		bounded, release := searchSQLBudget(w, r)
		if release == nil {
			return
		}
		defer release()
		r = bounded
	}
	// Count and materialize against one visibility snapshot, including when a
	// moderation change commits while the external index is serving candidates.
	tx, err := s.db.BeginTx(r.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		writeSearchError(w, r, "failed to load creators")
		return
	}
	defer tx.Rollback(r.Context())
	const matched = `(($4 and creator.id=any($5::bigint[])) or
		(not $4 and ($1='' or creator.name ilike '%' || $1 || '%' or creator.description_markdown ilike '%'||$1||'%' or exists(
        select from content_localizations l where l.subject_type=creator.kind and l.subject_id=creator.id and l.review_status='approved' and l.content_markdown ilike '%'||$1||'%'))))
		and (creator.review_status='approved' or creator.created_by=$2 or $3)`
	// Both counts describe the full search, independent of the selected tab.
	queryArguments := []any{query, claims.Subject, admin, indexed, rankedIDs}
	var authorCount, teamCount int
	if err = tx.QueryRow(r.Context(), `
		select count(*) filter(where creator.kind='author'), count(*) filter(where creator.kind='team')
		from creators creator where `+matched, queryArguments...).Scan(&authorCount, &teamCount); err != nil {
		writeSearchError(w, r, "failed to count creators")
		return
	}
	orderSQL := catalogOrderSQL(request.Sort, request.Direction, indexed, 5,
		"creator.created_at", "creator.updated_at", "creator.id", "creator.name")
	queryArguments = append(queryArguments, kind)
	cursorPredicate := ""
	if request.Cursor != nil && request.Cursor.Mode == creatorPageModeSQL {
		var cursorArguments []any
		cursorPredicate, cursorArguments = creatorCursorPredicateSQL(request.Cursor, len(queryArguments)+1)
		queryArguments = append(queryArguments, cursorArguments...)
	}
	pageLimit := request.Limit + 1
	queryArguments = append(queryArguments, pageLimit, indexedOffset)
	limitParameter := len(queryArguments) - 1
	rows, err := tx.Query(r.Context(), fmt.Sprintf(`
		with page as materialized (select creator.public_id,creator.kind,creator.name,creator.avatar_url,creator.review_status,
        creator.id,creator.created_at,creator.updated_at,lower(creator.name) sort_name,
        coalesce(popularity.heat_score,0)::text heat,coalesce(popularity.download_count,0)::text downloads,
        coalesce(popularity.favorite_count,0)::text favorites,coalesce(popularity.bayesian_rating,0)::text rating,
        coalesce(popularity.rating_count,0) ratings,coalesce(popularity.view_count,0)::text views,coalesce(popularity.comment_count,0)::text comments,
        row_number() over(order by %s) position
        from creators creator
        left join public_routes popularity_route on popularity_route.entity_type=creator.kind and popularity_route.internal_id=creator.id
		left join content_popularity_stats popularity on popularity.object_route_id=popularity_route.id
		where ($6='' or creator.kind=$6) and %s %s
		order by %s limit $%d offset $%d)
        select p.public_id,p.kind,p.name,p.avatar_url,p.review_status,
          exists(select from creator_claims c where c.creator_id=p.id and c.status='approved'),
          coalesce(w.n,0),p.id,p.created_at,p.updated_at,p.sort_name,p.heat,p.downloads,p.favorites,p.rating,p.ratings,p.views,p.comments
        from page p left join (
          select b.creator_id,count(distinct pr.id) n from page join content_creator_bindings b on b.creator_id=page.id and b.status='approved'
          join published_project_routes pr on pr.entity_type=b.subject_type and pr.internal_id=b.subject_id group by b.creator_id
        ) w on w.creator_id=p.id order by p.position`, orderSQL, matched, cursorPredicate, orderSQL, limitParameter, limitParameter+1), queryArguments...)
	if err != nil {
		writeSearchError(w, r, "failed to load creators")
		return
	}
	defer rows.Close()
	pageRows := make([]creatorPageRow, 0, pageLimit)
	for rows.Next() {
		var row creatorPageRow
		if err = rows.Scan(
			&row.Summary.PublicID, &row.Summary.Kind, &row.Summary.Name, &row.Summary.AvatarURL,
			&row.Summary.ReviewStatus, &row.Summary.Claimed, &row.Summary.WorkCount, &row.InternalID,
			&row.CreatedAt, &row.UpdatedAt, &row.SortName, &row.Heat, &row.Downloads, &row.Favorites,
			&row.Rating, &row.RatingCount, &row.Views, &row.Comments,
		); err != nil {
			writeSearchError(w, r, "failed to decode creators")
			return
		}
		pageRows = append(pageRows, row)
	}
	if err = rows.Err(); err != nil {
		writeSearchError(w, r, "failed to load creators")
		return
	}
	rows.Close()
	if err = tx.Commit(r.Context()); err != nil {
		writeSearchError(w, r, "failed to load creators")
		return
	}
	hasMore := len(pageRows) > request.Limit
	nextCursor := ""
	if hasMore {
		pageRows = pageRows[:request.Limit]
		if indexed {
			nextCursor = creatorIndexPageCursor(request, indexedOffset+request.Limit)
		} else {
			nextCursor = creatorSQLPageCursor(request, pageRows[len(pageRows)-1])
		}
	}
	items := make([]creatorSummary, 0, len(pageRows))
	ossCfg := s.ossConfigFromSettings(r.Context())
	avatarURLs := make([]string, len(pageRows))
	for index, row := range pageRows {
		avatarURLs[index] = row.Summary.AvatarURL
	}
	avatarURLs, err = s.resolveStoredOSSImageURLsWithConfig(r.Context(), ossCfg, avatarURLs)
	if err != nil {
		writeError(w, http.StatusBadGateway, "failed to generate creator avatar URL")
		return
	}
	for index, row := range pageRows {
		row.Summary.AvatarURL = avatarURLs[index]
		items = append(items, row.Summary)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items": items, "counts": map[string]int{"author": authorCount, "team": teamCount},
		"hasMore": hasMore, "nextCursor": nextCursor,
	})
}

func (s *Server) creatorDetail(w http.ResponseWriter, r *http.Request) {
	publicID := strings.TrimSpace(strings.ToLower(r.PathValue("publicId")))
	claims := currentClaims(r)
	admin := claimsAllow(claims, "admin.*") || claimsAllow(claims, "content.review")
	var id int64
	var item creatorSummary
	var description string
	var avatarFileID *string
	var createdBy *int64
	var publishedRevisionPublicID *string
	var claimedUserID *int64
	var currentClaimStatus string
	var userPublicID, username, avatarURL string
	err := s.db.QueryRow(r.Context(), `
		select id,public_id,kind,name,avatar_url,description_markdown,review_status,created_by,
        (select public_id from content_revisions where id=creators.published_revision_id),
        (select public_id from oss_files where id=creators.avatar_file_id),
        (select user_id from creator_claims where creator_id=creators.id and status='approved'),
        coalesce((select status from creator_claims where creator_id=creators.id and user_id=$2 order by created_at desc,id desc limit 1),''),
        (select count(distinct pr.id) from content_creator_bindings b join published_project_routes pr on pr.entity_type=b.subject_type and pr.internal_id=b.subject_id where b.creator_id=creators.id and b.status='approved')
        from creators where public_id=$1 and (review_status='approved' or created_by=$2 or $3)`,
		publicID, claims.Subject, admin,
	).Scan(&id, &item.PublicID, &item.Kind, &item.Name, &item.AvatarURL, &description, &item.ReviewStatus, &createdBy, &publishedRevisionPublicID, &avatarFileID, &claimedUserID, &currentClaimStatus, &item.WorkCount)
	if err != nil {
		writeProjectReadError(w, err, "creator")
		return
	}
	item.Claimed = claimedUserID != nil
	ossCfg := s.ossConfigFromSettings(r.Context())
	avatarStorageURL := item.AvatarURL
	avatarNeedsVerification := temporaryCreatorAvatarReference(avatarStorageURL)
	verifiedAvatarKey := ""
	if avatarNeedsVerification {
		avatarStorageURL = ""
		if avatarFileID != nil {
			file, loadErr := resolveTrustedRasterOSSFilePublicID(r.Context(), s.db, *avatarFileID, ossRasterBindingScope{AllowAnyUploader: true})
			if loadErr != nil && !errors.Is(loadErr, pgx.ErrNoRows) && !errors.Is(loadErr, errOSSFileNotBindable) {
				writeError(w, http.StatusInternalServerError, "failed to verify creator avatar reference")
				return
			}
			if loadErr == nil && creatorAvatarReferenceMatchesFile(ossCfg, item.AvatarURL, file.ObjectKey) {
				allowed, authErr := storedRasterOSSFileAuthorized(r.Context(), s.db, ossCfg, file.ObjectKey, claims.Subject, false)
				if authErr != nil {
					writeError(w, http.StatusInternalServerError, "failed to authorize creator avatar reference")
					return
				}
				if allowed {
					avatarStorageURL = ossStoredObjectURL(ossCfg, file.ObjectKey)
					verifiedAvatarKey = file.ObjectKey
					avatarNeedsVerification = false
				}
			}
		}
	}
	if verifiedAvatarKey != "" {
		var access ossObjectAccess
		access, err = s.resolveOSSObjectAccessWithConfig(r.Context(), ossCfg, verifiedAvatarKey, ossObjectAccessOptions{})
		item.AvatarURL = access.URL
	} else {
		item.AvatarURL, err = s.resolveStoredOSSObjectAccessURLWithConfig(r.Context(), ossCfg, item.AvatarURL)
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, "failed to generate creator avatar URL")
		return
	}
	links, err := s.creatorLinks(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load creator links")
		return
	}
	limit := boundedLimit(r.URL.Query().Get("limit"), 24, 100)
	workOffset := boundedOffset(r.URL.Query().Get("worksOffset"))
	collabOffset := boundedOffset(r.URL.Query().Get("collaboratorsOffset"))
	collaborators, err := s.creatorCollaborators(r.Context(), id, limit+1, collabOffset)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load collaborators")
		return
	}
	members := make([]map[string]any, 0)
	teams := make([]map[string]any, 0)
	if item.Kind == "team" {
		members, err = s.creatorMembers(r.Context(), id, claims.Subject, admin)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to load team members")
			return
		}
	} else {
		teams, err = s.creatorTeams(r.Context(), id)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to load creator teams")
			return
		}
	}
	works, err := s.creatorWorks(r.Context(), id, limit+1, workOffset)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load creator works")
		return
	}
	defaultLocale, localizations, err := s.creatorLocalizations(r.Context(), id, item.Kind, item.Name, description)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load creator localizations")
		return
	}
	var claimedUser any
	if claimedUserID != nil {

		if scanErr := s.db.QueryRow(r.Context(), `select public_id,username,avatar_url from users where id=$1`, *claimedUserID).
			Scan(&userPublicID, &username, &avatarURL); scanErr != nil {
			writeError(w, http.StatusInternalServerError, "failed to load claimed user")
			return
		}
		claimedUser = map[string]any{"id": userPublicID, "publicId": userPublicID, "username": username, "avatarUrl": avatarURL}
	}
	capabilities := resolveCreatorCapabilities(claims, item.Kind, publicID)
	var management []creatorTeamMemberAuditFact
	var version string
	if capabilities.ManageMembers {
		management, err = creatorTeamMemberAuditSnapshotTx(r.Context(), s.db, id)
		if err != nil {
			reviewReadError(w, err, "team membership")
			return
		}
		version = creatorMembersVersion(management)
	}
	moreWorks, moreCollaborators := len(works) > limit, len(collaborators) > limit
	works = works[:min(len(works), limit)]
	collaborators = collaborators[:min(len(collaborators), limit)]
	if err = s.resolveCreatorDetailImages(r.Context(), ossCfg, collaborators, members, teams, works, claimedUser); err != nil {
		writeError(w, 502, "failed to resolve creator images")
		return
	}
	reason := claimUnavailableReason(claims, item, currentClaimStatus)
	writeJSON(w, http.StatusOK, map[string]any{
		"creator": item, "descriptionMarkdown": description, "links": links,
		"membersVersion": version, "managedMembers": management, "worksHasMore": moreWorks, "collaboratorsHasMore": moreCollaborators, "claimUnavailableReason": reason,
		"collaborators": collaborators, "members": members, "teams": teams, "works": works,
		"defaultLocale": defaultLocale, "localizations": localizations,
		"claimedUser": claimedUser, "canEditProfile": capabilities.EditProfile, "canManageMembers": capabilities.ManageMembers,
		"canCreateRoles": capabilities.CreateRoles, "claimStatus": currentClaimStatus,
		"avatarFileId":                     avatarFileID,
		"avatarStorageUrl":                 avatarStorageURL,
		"avatarReferenceNeedsVerification": avatarNeedsVerification,
		"canClaim":                         reason == "",
		"publishedRevisionId":              publishedRevisionPublicID,
	})
}

func (s *Server) createCreator(w http.ResponseWriter, r *http.Request) {
	var snapshot creatorSnapshot
	if err := decodeJSON(r, &snapshot); err != nil {
		writeError(w, http.StatusBadRequest, "invalid creator payload")
		return
	}
	if snapshot.Members != nil {
		writeError(w, http.StatusBadRequest, "team members must be updated through the members endpoint")
		return
	}
	if err := normalizeCreatorSnapshot(&snapshot); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	claims := currentClaims(r)
	reviewRequired := creatorReviewRequired(loadReviewConfig(r.Context(), s.db), snapshot.Kind, "create") &&
		!claimsAllow(claims, "admin.*")
	status := "approved"
	if reviewRequired || antiAbuseModerationRequired(r) {
		status = "pending"
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create creator")
		return
	}
	defer tx.Rollback(r.Context())
	if err = s.resolveCreatorAvatarTx(r.Context(), tx, claims.Subject, &snapshot); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	_, publicID, created, err := createCreatorTx(r.Context(), tx, snapshot, claims.Subject, status, false, r)
	if err != nil {
		if isUniqueViolation(err) {
			writeError(w, http.StatusConflict, "creator already exists")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to create creator")
		return
	}
	if err = activity.EnqueueDurableTx(r.Context(), tx, activity.Event{UserID: claims.Subject, ActionID: activity.ActionCreate, ObjectTypeID: creatorObjectType(snapshot.Kind), ObjectPublicID: publicID, MarkdownAddedBytes: len(snapshot.DescriptionMarkdown), MarkdownDeletedBytes: 0}); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist creator activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit creator")
		return
	}
	if !s.requireSecurityVersionRefresh(w, r, "create_creator", 0, s.refreshProjectACLVersion(r.Context())) {
		return
	}
	skipRequestActivity(r)
	writeJSON(w, http.StatusCreated, map[string]any{"publicId": publicID, "revisionId": created.RevisionPublicID, "changeRequestId": created.ChangeRequestPublicID, "reviewStatus": status})
}

const updateCreatorRoute = "PUT /api/v1/creators/{publicId}"

func (s *Server) updateCreator(w http.ResponseWriter, r *http.Request) {
	publicID := strings.TrimSpace(strings.ToLower(r.PathValue("publicId")))
	var request struct {
		creatorSnapshot
		BaseRevisionID *string `json:"baseRevisionId"`
	}
	if err := decodeJSON(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid creator payload")
		return
	}
	snapshot := request.creatorSnapshot
	if snapshot.Members != nil {
		writeError(w, http.StatusBadRequest, "team members must be updated through the members endpoint")
		return
	}
	if err := normalizeCreatorSnapshot(&snapshot); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update creator")
		return
	}
	defer tx.Rollback(r.Context())
	var id int64
	var kind, previousDescription string
	var createdBy, baseRevisionID *int64
	var currentAvatarFileID *string
	var currentAvatarInternalID *int64
	var currentAvatarURL, publishedRevision string
	err = tx.QueryRow(r.Context(), `select id,kind,description_markdown,created_by,published_revision_id,avatar_file_id,avatar_url
		from creators where public_id=$1 for update`, publicID).
		Scan(&id, &kind, &previousDescription, &createdBy, &baseRevisionID, &currentAvatarInternalID, &currentAvatarURL)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "creator not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load creator")
		return
	}
	claims, ok := requireCurrentWriteActor(w, r, tx)
	if !ok {
		return
	}
	if !resolveCreatorCapabilities(claims, kind, publicID).EditProfile {
		writeError(w, http.StatusForbidden, "permission denied")
		return
	}
	// Sending a revision precondition can release the duplicate claim in Redis.
	// End the transaction before that network operation or the client's retry.
	rejectEdit := func(status int, code, message string) {
		if err := tx.Rollback(r.Context()); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to close creator update")
			return
		}
		writeAPIError(w, status, code, message, 0, nil)
	}
	if request.BaseRevisionID == nil {
		rejectEdit(http.StatusPreconditionRequired, "CREATOR_REVISION_REQUIRED", "load the creator profile before editing")
		return
	}
	// A publication can commit while the row lock is pending. Read the
	// referenced objects in a fresh statement using the locked row's IDs.
	if err = tx.QueryRow(r.Context(), `select
		coalesce((select public_id from content_revisions where id=$1),''),
		(select public_id from oss_files where id=$2)`, baseRevisionID, currentAvatarInternalID).
		Scan(&publishedRevision, &currentAvatarFileID); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load creator revision")
		return
	}
	if *request.BaseRevisionID != publishedRevision {
		rejectEdit(http.StatusConflict, "CREATOR_EDIT_CONFLICT", "the creator profile changed after it was loaded")
		return
	}
	if snapshot.Kind != kind {
		writeError(w, http.StatusBadRequest, "creator kind cannot be changed")
		return
	}
	if err = s.resolveCreatorAvatarUpdateTx(r.Context(), tx, claims.Subject, currentAvatarFileID, currentAvatarURL, &snapshot); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	status := "approved"
	if antiAbuseModerationRequired(r) || creatorReviewRequired(loadReviewConfig(r.Context(), tx), kind, "edit") &&
		!claimsAllow(claims, "admin.*") {
		status = "pending"
	}
	raw, _ := json.Marshal(snapshot)
	created, err := createContentRevisionTx(r.Context(), tx, createContentRevisionParams{
		EntityType: kind, EntityID: id, AggregateType: "creator", AggregateKey: publicID, BaseRevision: baseRevisionID,
		Snapshot: raw, Reason: "Update creator profile", ActorID: claims.Subject,
		Source: "user", Status: status, Metadata: map[string]any{"creatorId": publicID, "kind": kind}, Request: r,
	})
	if err != nil {
		if errors.Is(err, errReviewInProgress) {
			rejectEdit(http.StatusConflict, "", errReviewInProgress.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to create creator revision")
		return
	}
	if status == "approved" {
		if err = s.applyCreatorSnapshotTx(r.Context(), tx, id, created.RevisionID, claims.Subject,
			claims.Subject, false, snapshot); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to publish creator revision")
			return
		}
		if err = appendReviewResolutionTx(r.Context(), tx, created.ChangeRequestID, "approved", claims.Subject, "automatic approval", r); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to record creator approval")
			return
		}
	}
	addedBytes, deletedBytes := activity.MarkdownDeltaBytes(previousDescription, snapshot.DescriptionMarkdown)
	if err = activity.EnqueueDurableTx(r.Context(), tx, activity.Event{UserID: claims.Subject, ActionID: activity.ActionEdit, ObjectTypeID: creatorObjectType(kind), ObjectPublicID: publicID, MarkdownAddedBytes: addedBytes, MarkdownDeletedBytes: deletedBytes}); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist creator activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit creator revision")
		return
	}
	if !s.requireSecurityVersionRefresh(w, r, "update_creator", 0, s.refreshProjectACLVersion(r.Context())) {
		return
	}
	skipRequestActivity(r)
	writeJSON(w, http.StatusOK, map[string]any{"revisionId": created.RevisionPublicID, "changeRequestId": created.ChangeRequestPublicID, "reviewStatus": status})
}

func (s *Server) claimCreator(w http.ResponseWriter, r *http.Request) {
	publicID := strings.TrimSpace(strings.ToLower(r.PathValue("publicId")))
	var request struct {
		ProofMarkdown string   `json:"proofMarkdown"`
		ProofFileIDs  []string `json:"proofFileIds"`
	}
	if err := decodeJSON(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid claim payload")
		return
	}
	request.ProofMarkdown = strings.TrimSpace(request.ProofMarkdown)
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create claim")
		return
	}
	defer tx.Rollback(r.Context())
	var creatorID int64
	var kind, name string
	err = tx.QueryRow(r.Context(), `select id,kind,name from creators where public_id=$1 and review_status='approved' for update`, publicID).
		Scan(&creatorID, &kind, &name)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "creator not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load creator")
		return
	}
	claims, ok := requireCurrentWriteActor(w, r, tx)
	if !ok {
		return
	}
	if claimUnavailableReason(claims, creatorSummary{Kind: kind, ReviewStatus: "approved"}, "") == "permission" {
		writeError(w, http.StatusForbidden, "permission denied")
		return
	}
	if kind != "author" {
		writeError(w, http.StatusConflict, "teams cannot be claimed; claim a personal author identity")
		return
	}
	var alreadyClaimed bool
	if err = tx.QueryRow(r.Context(), `select exists(select 1 from creator_claims where creator_id=$1 and status='approved')`, creatorID).Scan(&alreadyClaimed); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to inspect author claim")
		return
	}
	if alreadyClaimed {
		writeError(w, http.StatusConflict, "author has already been claimed")
		return
	}
	request.ProofFileIDs, err = proofPublicIDs(request.ProofFileIDs)
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}
	proofFiles, err := resolveCreatorClaimProofFiles(r.Context(), tx, claims.Subject, request.ProofFileIDs)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if (request.ProofMarkdown == "" && len(proofFiles) == 0) || utf8.RuneCountInString(request.ProofMarkdown) > 10000 {
		writeError(w, http.StatusBadRequest, "provide a proof attachment or text of at most 10000 characters")
		return
	}
	// Identity claims always require an independent review. Content-review
	// preferences and administrator status must not self-grant derived project
	// developer access.
	status := "pending"
	var claimID int64
	var claimPublicID string
	err = tx.QueryRow(r.Context(), `insert into creator_claims(creator_id,user_id,proof_markdown,status,reviewed_by,reviewed_at)
		values($1,$2,$3,$4,null,null)
		returning id,public_id`, creatorID, claims.Subject, request.ProofMarkdown, status).Scan(&claimID, &claimPublicID)
	if err != nil {
		if isUniqueViolation(err) {
			writeError(w, http.StatusConflict, "a claim is already pending")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to create claim")
		return
	}
	for index, file := range proofFiles {
		if _, err = tx.Exec(r.Context(), `insert into creator_claim_attachments(claim_id,oss_file_id,display_order)
			values($1,$2,$3)`, claimID, file.InternalID, index); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to save claim attachments")
			return
		}
	}
	if err = activity.EnqueueDurableTx(r.Context(), tx, activity.Event{UserID: claims.Subject, ActionID: activity.ActionClaim, ObjectTypeID: creatorObjectType(kind), ObjectPublicID: publicID, MarkdownAddedBytes: len(request.ProofMarkdown), MarkdownDeletedBytes: 0}); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist creator activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit claim")
		return
	}
	skipRequestActivity(r)
	writeJSON(w, http.StatusCreated, map[string]any{"id": claimPublicID, "attachmentCount": len(proofFiles), "status": status, "name": name})
}

func (s *Server) adminCreatorClaims(w http.ResponseWriter, r *http.Request) {
	request, err := parseCreatorClaimPageRequest(r.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	items, hasMore, err := s.queryCreatorClaimPage(r.Context(), request)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load creator claims")
		return
	}
	nextCursor := ""
	if hasMore && len(items) > 0 {
		last := items[len(items)-1]
		nextCursor = encodeCreatorClaimPageCursor(creatorClaimPageCursor{
			Version: creatorClaimCursorVersion,
			Scope:   request.Scope, CreatedAt: last.CreatedAt, ID: last.InternalID,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items": items, "limit": request.Limit, "hasMore": hasMore, "nextCursor": nextCursor,
	})
}

func (s *Server) queryCreatorClaimPage(ctx context.Context, request creatorClaimPageRequest) ([]creatorClaimReviewResponse, bool, error) {
	var cursorTime *time.Time
	var cursorID int64
	if request.Cursor != nil {
		cursorTime = &request.Cursor.CreatedAt
		cursorID = request.Cursor.ID
	}
	rows, err := s.db.Query(ctx, `select claim.public_id,claim.id,creator.public_id,creator.kind,creator.name,
		account.public_id,account.username,claim.proof_markdown,claim.status,claim.created_at
		from creator_claims claim
		join creators creator on creator.id=claim.creator_id
		join users account on account.id=claim.user_id
		where claim.status='pending' and creator.kind='author'
		  and ($1::timestamptz is null or (claim.created_at,claim.id)>($1,$2))
		order by claim.created_at,claim.id limit $3`, cursorTime, cursorID, request.Limit+1)
	if err != nil {
		return nil, false, err
	}
	items := make([]creatorClaimReviewResponse, 0, request.Limit+1)
	claimIDs := make([]int64, 0, request.Limit+1)
	for rows.Next() {
		var item creatorClaimReviewResponse
		if err = rows.Scan(&item.ID, &item.InternalID, &item.CreatorID, &item.Kind, &item.Name,
			&item.UserID, &item.Username, &item.ProofMarkdown, &item.Status, &item.CreatedAt); err != nil {
			rows.Close()
			return nil, false, err
		}
		item.Attachments = []creatorClaimAttachment{}
		items = append(items, item)
		claimIDs = append(claimIDs, item.InternalID)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return nil, false, err
	}
	rows.Close()
	hasMore := len(items) > request.Limit
	if hasMore {
		items = items[:request.Limit]
		claimIDs = claimIDs[:request.Limit]
	}
	attachments, err := s.creatorClaimAttachments(ctx, claimIDs)
	if err != nil {
		return nil, false, err
	}
	for index := range items {
		if attached := attachments[items[index].InternalID]; attached != nil {
			items[index].Attachments = attached
		}
	}
	return items, hasMore, nil
}

func (s *Server) reviewCreatorClaim(w http.ResponseWriter, r *http.Request) {
	claimPublicID := strings.ToLower(strings.TrimSpace(r.PathValue("id")))
	if !validCatalogPublicID(claimPublicID) {
		writeError(w, http.StatusBadRequest, "invalid claim")
		return
	}
	var request struct {
		Status string `json:"status"`
		Note   string `json:"note"`
	}
	if decodeJSON(r, &request) != nil || (request.Status != "approved" && request.Status != "rejected") {
		writeError(w, http.StatusBadRequest, "invalid review result")
		return
	}
	claims := currentClaims(r)
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to review creator claim")
		return
	}
	defer tx.Rollback(r.Context())
	var claimID, creatorID, userID int64
	var publicID, kind, name, status string
	// Every competing review and new claim takes the creator lock first.
	// Locking separate claims first can deadlock when approval rejects peers.
	if err = tx.QueryRow(r.Context(), `select creator_id from creator_claims where public_id=$1`, claimPublicID).Scan(&creatorID); errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "claim not found")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to resolve creator claim")
		return
	}
	if err = tx.QueryRow(r.Context(), `select id from creators where id=$1 for update`, creatorID).Scan(&creatorID); errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "creator not found")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to lock claim creator")
		return
	}
	err = tx.QueryRow(r.Context(), `select claim.id,creator.id,claim.user_id,creator.public_id,creator.kind,creator.name,claim.status
		from creator_claims claim join creators creator on creator.id=claim.creator_id
		where claim.public_id=$1 for update of claim`, claimPublicID).
		Scan(&claimID, &creatorID, &userID, &publicID, &kind, &name, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "claim not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load creator claim")
		return
	}
	if !requireGovernancePermissions(w, r, tx, "creator.claim.review") {
		return
	}
	if status != "pending" {
		writeError(w, http.StatusConflict, "claim cannot be reviewed")
		return
	}
	if userID == claims.Subject {
		writeAPIError(w, http.StatusForbidden, "CREATOR_CLAIM_INDEPENDENT_REVIEW_REQUIRED", "an author identity claim must be reviewed by another account", 0, nil)
		return
	}
	if kind != "author" {
		writeError(w, http.StatusConflict, "teams cannot be claimed")
		return
	}
	if _, err = tx.Exec(r.Context(), `update creator_claims set status=$2,reviewed_by=$3,review_note=$4,reviewed_at=now() where id=$1`,
		claimID, request.Status, claims.Subject, strings.TrimSpace(request.Note)); err != nil {
		if isUniqueViolation(err) {
			writeError(w, http.StatusConflict, "author has already been claimed")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to save claim review")
		return
	}
	if request.Status == "approved" {
		if _, err = tx.Exec(r.Context(), `insert into permission_audit_logs(operator_id,target_user_id,action,payload)
			values($1,$2,'author_claim.approve',jsonb_build_object('claimId',$3::text,'authorId',$4::text))`, claims.Subject, userID, claimPublicID, publicID); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to record author claim approval")
			return
		}
		_, err = tx.Exec(r.Context(), `with closed as (
 update creator_claims set status='rejected',review_note='another claim was approved',
 reviewed_by=$2,reviewed_at=now() where creator_id=$1 and id<>$3 and status='pending' returning user_id,public_id)
 insert into nats_outbox(event_id,event_type,schema_version,subject,aggregate_type,aggregate_id,trace_id,payload,occurred_at,status,available_at,operation_id,delivery_id)
 select gen_random_uuid()::text,'creator.claim.rejected',1,$4,'user',user_id::text,'',
 jsonb_build_object('action','direct','kind','system','recipientId',user_id,'actorId',$2::bigint,'templateKey','creator_claim_rejected',
 'templateValues',jsonb_build_object('name',$5::text,'reason','another claim was approved'),
 'data',jsonb_build_object('creatorId',$6::text,'claimId',public_id,'targetLabel',$5::text,'url',$7::text)),
 now(),'pending',now(),'creator-claim-rejected:'||public_id,gen_random_uuid()::text from closed order by user_id`,
			creatorID, claims.Subject, claimID, notificationTaskCode, name, publicID, creatorPath(kind, publicID))
		if err != nil {
			reviewReadError(w, err, "competing claim notifications")
			return
		}
	}
	code := "creator_claim_approved"
	if request.Status == "rejected" {
		code = "creator_claim_rejected"
	}
	if err = enqueueTemplatedNotificationTx(r.Context(), tx, "creator.claim."+request.Status, userID, claims.Subject, code,
		map[string]string{"name": name, "reason": request.Note},
		map[string]any{"creatorId": publicID, "claimId": claimPublicID, "targetLabel": name, "url": creatorPath(kind, publicID)}, r.Header.Get("X-Request-ID")); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to queue author claim review notification")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist governance activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit claim review")
		return
	}
	if request.Status == "approved" {
		if !s.requireSecurityVersionRefresh(w, r, "approve_creator_claim", userID,
			s.refreshPermissionVersion(r.Context(), userID)) {
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": claimPublicID, "status": request.Status})
}

func (s *Server) revokeCreatorClaim(w http.ResponseWriter, r *http.Request) {
	claimPublicID := strings.ToLower(strings.TrimSpace(r.PathValue("id")))
	var request struct {
		Reason string `json:"reason"`
	}
	if !validCatalogPublicID(claimPublicID) || decodeJSON(r, &request) != nil {
		writeError(w, http.StatusBadRequest, "invalid author claim revocation")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to revoke author claim")
		return
	}
	defer tx.Rollback(r.Context())
	var claimID, userID int64
	var authorID, authorName string
	err = tx.QueryRow(r.Context(), `select claim.id,claim.user_id,author.public_id,author.name
		from creator_claims claim join creators author on author.id=claim.creator_id
		where claim.public_id=$1 and claim.status='approved' and author.kind='author' for update of claim`, claimPublicID).
		Scan(&claimID, &userID, &authorID, &authorName)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "approved author claim not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load author claim")
		return
	}
	if !requireGovernancePermissions(w, r, tx, "creator.claim.review") {
		return
	}
	claims := currentClaims(r)
	request.Reason = strings.TrimSpace(request.Reason)
	if _, err = tx.Exec(r.Context(), `update creator_claims set status='revoked',reviewed_by=$2,
		review_note=$3,revoked_at=now(),reviewed_at=now() where id=$1`, claimID, claims.Subject, request.Reason); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to revoke author claim")
		return
	}
	payload, _ := json.Marshal(map[string]any{"claimId": claimPublicID, "authorId": authorID, "reason": request.Reason})
	if _, err = tx.Exec(r.Context(), `insert into permission_audit_logs(operator_id,target_user_id,action,payload)
		values($1,$2,'author_claim.revoke',$3::jsonb)`, claims.Subject, userID, payload); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to record author claim revocation")
		return
	}
	if err = enqueueTemplatedNotificationTx(r.Context(), tx, "creator.claim.revoked", userID, claims.Subject, "creator_claim_revoked",
		map[string]string{"name": authorName, "reason": request.Reason},
		map[string]any{"creatorId": authorID, "claimId": claimPublicID, "url": "/authors/" + authorID},
		r.Header.Get("X-Request-ID")); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to queue author claim revocation notification")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist governance activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit author claim revocation")
		return
	}
	if !s.requireSecurityVersionRefresh(w, r, "revoke_creator_claim", userID,
		s.refreshPermissionVersion(r.Context(), userID)) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "revoked"})
}

func (s *Server) creatorRoles(w http.ResponseWriter, r *http.Request) {
	rows, err := s.db.Query(r.Context(), `select public_id,code,name,description,translations,is_custom
		from creator_role_definitions order by is_custom,id`)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load creator roles")
		return
	}
	defer rows.Close()
	items := make([]creatorRoleResponse, 0)
	for rows.Next() {
		var item creatorRoleResponse
		var translationsRaw []byte
		if err = rows.Scan(&item.ID, &item.Code, &item.Name, &item.Description, &translationsRaw, &item.Custom); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode creator roles")
			return
		}
		if err = json.Unmarshal(translationsRaw, &item.Translations); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode creator role translations")
			return
		}
		if item.Translations == nil {
			item.Translations = map[string]any{}
		}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load creator roles")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) presignCreatorClaimAttachment(w http.ResponseWriter, r *http.Request) {
	claimID := strings.ToLower(strings.TrimSpace(r.PathValue("id")))
	fileID := strings.ToLower(strings.TrimSpace(r.PathValue("fileId")))
	if !validCatalogPublicID(claimID) || !validCatalogPublicID(fileID) {
		writeError(w, http.StatusBadRequest, "invalid claim attachment")
		return
	}
	file, err := lookupReviewAttachment(r.Context(), s.db, reviewAttachmentLookup{
		Kind: reviewAttachmentForCreatorClaim, SubjectPublicID: claimID,
	}, fileID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "claim attachment was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load claim attachment")
		return
	}
	s.presignOSSFileWithRequest(w, r, ossPresignRequest{ObjectKey: file.ObjectKey}, reviewTicketCheck(r, "creator.claim.review", reviewAttachmentLookup{Kind: reviewAttachmentForCreatorClaim, SubjectPublicID: claimID}, file))
}

// The current binding is already part of this editable creator. Retaining it
// grants no right to replace it with another uploader's candidate. Legacy
// unbound references are preserved only when exactly unchanged; this is not a
// new validation/ownership proof for historical bytes.
func (s *Server) resolveCreatorAvatarUpdateTx(ctx context.Context, tx pgx.Tx, actorID int64, currentFileID *string, currentURL string, snapshot *creatorSnapshot) error {
	if snapshot.AvatarFileID != nil {
		normalized := strings.ToLower(strings.TrimSpace(*snapshot.AvatarFileID))
		if normalized == "" {
			snapshot.AvatarFileID = nil
		} else {
			snapshot.AvatarFileID = &normalized
		}
	}
	if snapshot.AvatarFileID == nil && snapshot.AvatarURL != "" {
		if snapshot.AvatarURL != currentURL {
			return errors.New("creator avatar changes require an uploaded file")
		}
		if currentFileID == nil {
			if temporaryCreatorAvatarReference(currentURL) {
				return errors.New("creator avatar legacy reference requires verification")
			}
			snapshot.AvatarInternalID = nil
			return nil
		}
		value := *currentFileID
		snapshot.AvatarFileID = &value
	}
	if snapshot.AvatarFileID != nil && currentFileID != nil && *snapshot.AvatarFileID == *currentFileID {
		file, err := resolveTrustedRasterOSSFilePublicID(ctx, tx, *currentFileID, ossRasterBindingScope{AllowAnyUploader: true})
		if err != nil {
			return errors.New("creator avatar file was not found")
		}
		cfg, configErr := s.ossConfigFromSettingsStrictWithQueryer(ctx, tx)
		if configErr != nil {
			return configErr
		}
		canonical := ossStoredObjectURL(cfg, file.ObjectKey)
		if creatorAvatarReferenceMatchesFile(cfg, currentURL, file.ObjectKey) {
			snapshot.AvatarInternalID = &file.ID
			snapshot.AvatarURL = canonical
			return nil
		}
	}
	return s.resolveCreatorAvatarTx(ctx, tx, actorID, snapshot)
}

func claimUnavailableReason(claims security.Claims, c creatorSummary, status string) string {
	switch {
	case claims.Subject <= 0 || !claimsAllow(claims, "creator.claim"):
		return "permission"
	case c.Kind != "author":
		return "team"
	case c.ReviewStatus != "approved":
		return "unpublished"
	case c.Claimed:
		return "claimed"
	case status == "pending":
		return "pending"
	}
	return ""
}

package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/querycache"
)

type metricTarget struct {
	RouteID    int64
	InternalID int64
	PublicID   string
	Type       string
}

const (
	metricViewSourceWindow        = 5 * time.Minute
	metricViewSharedSourceLimit   = 60
	metricViewLocalSourceLimit    = 12
	metricViewDeduplicationWindow = 24 * time.Hour
)

var errMetricPageInvalid = errors.New("metric page is not registered")

type metricPageQueryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

type contentMetricActor struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	AvatarURL  string    `json:"avatarUrl,omitempty"`
	OccurredAt time.Time `json:"occurredAt"`
	Count      int64     `json:"count,omitempty"`
	URL        string    `json:"url"`
}

type contentMetricDeveloper struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	AvatarURL string `json:"avatarUrl,omitempty"`
	Role      string `json:"role,omitempty"`
	URL       string `json:"url"`
}

type contentMetricEditor struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	AvatarURL string `json:"avatarUrl,omitempty"`
	Role      string `json:"role"`
	URL       string `json:"url"`
}

type contentMetricReference struct {
	rank        int
	ID          string    `json:"id"`
	Kind        string    `json:"kind"`
	Title       string    `json:"title"`
	URL         string    `json:"url"`
	PublishedAt time.Time `json:"publishedAt"`
}

type contentMetricsResponse struct {
	EditorPage       collectionWindow         `json:"editorPage"`
	DeveloperPage    collectionWindow         `json:"developerPage"`
	ReferenceHasMore map[string]bool          `json:"referenceHasMore"`
	ID               string                   `json:"id"`
	Type             string                   `json:"type"`
	CreatedAt        time.Time                `json:"createdAt"`
	LastEditedAt     *time.Time               `json:"lastEditedAt"`
	EditCount        int64                    `json:"editCount"`
	DirectViews      int64                    `json:"directViews"`
	ChildViews       int64                    `json:"childViews"`
	TotalViews       int64                    `json:"totalViews"`
	HeatScore        *float64                 `json:"heatScore,omitempty"`
	RecentEditors    []contentMetricActor     `json:"recentEditors"`
	Editors          []contentMetricEditor    `json:"editors"`
	Developers       []contentMetricDeveloper `json:"developers"`
	Tutorials        []contentMetricReference `json:"tutorials"`
	Issues           []contentMetricReference `json:"issues"`
	News             []contentMetricReference `json:"news"`
	Discussions      []contentMetricReference `json:"discussions"`
	StatisticsAsOf   time.Time                `json:"statisticsAsOf"`
	IncludesChildren bool                     `json:"includesChildren"`
}

var metricProjectTypes = map[string]bool{
	"mod": true, "modpack": true, "plugin": true, "map": true,
	"resource_pack": true, "shader_pack": true, "datapack": true,
	"addon": true, "minecraft_server": true,
}

func (s *Server) contentMetrics(w http.ResponseWriter, r *http.Request) {
	target, err := s.resolveMetricTarget(r.Context(), r.PathValue("publicId"))
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "content statistics target not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to resolve content statistics target")
		return
	}
	ep, ok := readWindow(w, r, "editor", 25)
	if !ok {
		return
	}
	dp, ok := readWindow(w, r, "developer", 25)
	if !ok {
		return
	}
	response := contentMetricsResponse{EditorPage: ep, DeveloperPage: dp,
		ID: target.PublicID, Type: target.Type, RecentEditors: []contentMetricActor{},
		Editors: []contentMetricEditor{}, Developers: []contentMetricDeveloper{}, Tutorials: []contentMetricReference{}, Issues: []contentMetricReference{},
		News: []contentMetricReference{}, Discussions: []contentMetricReference{}, IncludesChildren: target.Type == "mod",
	}
	var hasMetrics bool
	err = s.db.QueryRow(r.Context(), `select route.created_at,
		coalesce(metrics.direct_view_count,0),coalesce(metrics.child_view_count,0),
		coalesce(metrics.total_view_count,0),coalesce(metrics.updated_at,route.created_at),metrics.object_route_id is not null
		from public_routes route left join content_route_metrics metrics on metrics.object_route_id=route.id
		where route.id=$1`, target.RouteID).Scan(&response.CreatedAt,
		&response.DirectViews, &response.ChildViews, &response.TotalViews, &response.StatisticsAsOf, &hasMetrics)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load content statistics")
		return
	}
	if metricProjectTypes[target.Type] {
		var heat float64
		if scanErr := s.db.QueryRow(r.Context(), `select coalesce(heat_score,0) from content_popularity_stats
			where object_route_id=$1`, target.RouteID).Scan(&heat); scanErr == nil {
			response.HeatScore = &heat
		} else if !errors.Is(scanErr, pgx.ErrNoRows) {
			writeError(w, http.StatusInternalServerError, "failed to load content heat")
			return
		}
	}
	if err = s.loadMetricEditHistory(r.Context(), target, &response); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load recent content editors")
		return
	}
	if metricProjectTypes[target.Type] {
		if response.Editors, err = s.metricProjectEditorRows(r.Context(), target, ep); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to load content editors")
			return
		}
		if response.Developers, err = s.metricDeveloperRows(r.Context(), target, dp); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to load content developers")
			return
		}
	}
	response.Editors = finishWindow(response.Editors, &response.EditorPage)
	response.Developers = finishWindow(response.Developers, &response.DeveloperPage)
	if err = s.resolveMetricImages(r.Context(), &response); err != nil {
		writeError(w, 500, "failed to resolve contributor images")
		return
	}
	locale := normalizeContentLocale(strings.TrimSpace(r.URL.Query().Get("locale")))
	if locale == "" {
		locale = "zh-CN"
	}
	references, err := s.loadMetricReferences(r.Context(), target, locale)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load related community content")
		return
	}
	response.ReferenceHasMore = map[string]bool{"tutorial": false, "issue": false, "news": false, "discussion": false}
	for _, reference := range references {
		if reference.rank > 8 {
			response.ReferenceHasMore[reference.Kind] = true
			continue
		}
		switch reference.Kind {
		case "tutorial":
			response.Tutorials = append(response.Tutorials, reference)
		case "issue":
			response.Issues = append(response.Issues, reference)
		case "news":
			response.News = append(response.News, reference)
		case "discussion":
			response.Discussions = append(response.Discussions, reference)
		}
	}
	if !hasMetrics || response.StatisticsAsOf.Before(time.Now().Add(-5*time.Minute)) {
		_, _ = s.db.Exec(r.Context(), `select enqueue_content_stats_refresh($1,true,$2)`, target.RouteID, metricProjectTypes[target.Type])
	}
	writeLimitedPage(w, response, collectionResponseBytes)
}

func (s *Server) metricProjectEditorRows(ctx context.Context, target metricTarget, page collectionWindow) ([]contentMetricEditor, error) {
	rows, err := s.db.Query(ctx, `with candidates as (
		select access.user_id,access.access_level role_code,
			case when access.access_level='developer' then 0 else 1 end priority
		from effective_project_access access
		where access.project_type=$1 and access.project_id=$2
	), selected as (
		select distinct on(user_id) user_id,role_code from candidates where user_id is not null
		order by user_id,priority
	)
	select account.public_id,account.username,account.avatar_url,selected.role_code
	from selected join users account on account.id=selected.user_id and account.status='active'
	order by selected.role_code,lower(account.username),account.id limit $3 offset $4`, target.Type, target.InternalID, page.Limit+1, page.Offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]contentMetricEditor, 0)
	for rows.Next() {
		var item contentMetricEditor
		if err = rows.Scan(&item.ID, &item.Name, &item.AvatarURL, &item.Role); err != nil {
			return nil, err
		}
		item.URL = "/" + item.ID
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func (s *Server) recordMetricView(w http.ResponseWriter, r *http.Request) {
	target, err := s.resolveMetricTarget(r.Context(), r.PathValue("publicId"))
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "content statistics target not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to resolve content statistics target")
		return
	}
	var rejection *querycache.RateLimitError
	if err = s.recordContentRouteView(r.Context(), r, target); errors.Is(err, errMetricPageInvalid) {
		writeAPIError(w, http.StatusBadRequest, "METRIC_PAGE_INVALID", "content statistics page is not registered", 0, nil)
		return
	} else if errors.As(err, &rejection) {
		writeRateLimitError(w, rejection.Result, "METRIC_VIEW_RATE_LIMIT", "content view rate exceeded")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to record content view")
		return
	}
	skipRequestActivity(r)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) resolveMetricTarget(ctx context.Context, publicID string) (metricTarget, error) {
	publicID = strings.ToLower(strings.TrimSpace(publicID))
	if !validCatalogPublicID(publicID) {
		return metricTarget{}, pgx.ErrNoRows
	}
	var target metricTarget
	target.PublicID = publicID
	if err := s.db.QueryRow(ctx, `select id,entity_type,internal_id from public_routes where public_id=$1
		and entity_type in ('resource','mod','modpack','plugin','map','resource_pack','shader_pack','datapack','addon','minecraft_server')`,
		publicID).Scan(&target.RouteID, &target.Type, &target.InternalID); err != nil {
		return metricTarget{}, err
	}
	var visible bool
	var err error
	switch target.Type {
	case "resource":
		err = s.db.QueryRow(ctx, `select status in ('active','placeholder') and archived_at is null
		 and `+publicCatalogEntitySQL("entity", "resource")+` from catalog_entities entity where id=$1`, target.InternalID).Scan(&visible)
	case "mod":
		err = s.db.QueryRow(ctx, `select review_status='approved' from mods where id=$1`, target.InternalID).Scan(&visible)
	case "modpack":
		err = s.db.QueryRow(ctx, `select review_status='approved' from modpacks where id=$1`, target.InternalID).Scan(&visible)
	case "minecraft_server":
		err = s.db.QueryRow(ctx, `select review_status='approved' from minecraft_servers where id=$1`, target.InternalID).Scan(&visible)
	default:
		err = s.db.QueryRow(ctx, `select review_status='approved' from simple_projects where id=$1 and project_type=$2`,
			target.InternalID, target.Type).Scan(&visible)
	}
	if err != nil {
		return metricTarget{}, err
	}
	if !visible {
		return metricTarget{}, pgx.ErrNoRows
	}
	return target, nil
}

func (s *Server) recordContentRouteView(ctx context.Context, r *http.Request, target metricTarget) (resultErr error) {
	viewerID := currentClaims(r).Subject
	_, _, source := s.presenceIdentity(viewerID, s.requestClientLocation(r).IP, r.UserAgent())
	viewerIdentity := source
	if viewerID <= 0 {
		viewerIdentity = source.WithPrefix("anonymous:")
	}
	limit := s.cache.ConsumeRateLimitPolicyWithKeys(ctx, source.WithPrefix("metric-view:"),
		metricViewSharedSourceLimit, metricViewLocalSourceLimit, metricViewSourceWindow)
	if !limit.Allowed {
		return &querycache.RateLimitError{Result: limit}
	}
	pageKey, err := resolveMetricPageKey(ctx, s.db, target, r.URL.Query().Get("pageKey"))
	if err != nil {
		return err
	}
	viewerHash := sha256.Sum256([]byte(viewerIdentity.Current))
	pageHash := sha256.Sum256([]byte(pageKey))
	deduplicationKey := viewerIdentity
	deduplicationKey.Current = hex.EncodeToString(viewerHash[:8])
	if viewerIdentity.Previous != "" {
		previousHash := sha256.Sum256([]byte(viewerIdentity.Previous))
		deduplicationKey.Previous = hex.EncodeToString(previousHash[:8])
	}
	prefix := "metric-view-deduplicate:" + strconv.FormatInt(target.RouteID, 10) + ":" + hex.EncodeToString(pageHash[:8]) + ":"
	reservation, claimed, err := s.cache.ClaimThrottleLeaseWithKeys(ctx, deduplicationKey.WithPrefix(prefix), metricViewDeduplicationWindow)
	if err != nil {
		return err
	}
	if !claimed {
		return nil
	}
	committed := false
	defer func() {
		if !committed {
			releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer cancel()
			if releaseErr := reservation.Release(releaseCtx); releaseErr != nil {
				resultErr = errors.Join(resultErr, fmt.Errorf("release failed content metric reservation: %w", releaseErr))
			}
		}
	}()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	shard := int16(viewerHash[0] % 32)
	if _, err = tx.Exec(ctx, `insert into content_view_daily(object_route_id,view_date,counter_shard,views)
		values($1,current_date,$2,1) on conflict(object_route_id,view_date,counter_shard) do update
		set views=content_view_daily.views+1`, target.RouteID, shard); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `insert into site_view_daily(metric_date,counter_shard,views)
		values(current_date,$1,1) on conflict(metric_date,counter_shard) do update
		set views=site_view_daily.views+1`, shard); err != nil {
		return err
	}
	var nullableViewerID any
	if viewerID > 0 {
		nullableViewerID = viewerID
	}
	if _, err = tx.Exec(ctx, `insert into content_unique_views(object_route_id,viewer_hash,viewer_user_id)
		values($1,$2,$3) on conflict(object_route_id,viewer_hash) do update set last_seen_at=now(),
		viewer_user_id=coalesce(content_unique_views.viewer_user_id,excluded.viewer_user_id)`,
		target.RouteID, viewerHash[:], nullableViewerID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `insert into content_project_pages(object_route_id,page_hash)
		values($1,$2) on conflict do nothing`, target.RouteID, pageHash[:]); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `select enqueue_content_stats_refresh($1,true,$2),enqueue_parent_project_metrics($1)`,
		target.RouteID, metricProjectTypes[target.Type]); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	committed = true
	return nil
}

func parseMetricPageKey(raw string) (kind, publicID string, err error) {
	value := strings.ToLower(strings.TrimSpace(raw))
	if value == "" || value == "detail" {
		return "detail", "", nil
	}
	if strings.Count(value, ":") == 1 && strings.HasPrefix(value, "version:") {
		publicID = strings.TrimPrefix(value, "version:")
		if validCatalogPublicID(publicID) {
			return "version", publicID, nil
		}
	}
	return "", "", errMetricPageInvalid
}

func resolveMetricPageKey(ctx context.Context, queryer metricPageQueryer, target metricTarget, raw string) (string, error) {
	kind, publicID, err := parseMetricPageKey(raw)
	if err != nil {
		return "", err
	}
	if kind == "detail" {
		return "detail", nil
	}
	if target.Type != "resource" || target.InternalID <= 0 {
		return "", errMetricPageInvalid
	}
	var exists bool
	if err = queryer.QueryRow(ctx, `select exists(
		select 1 `+publicResourceVersionsFromSQL+`
     where resource.entity_id=$1 and version.public_id=$2 and entity.status='active' and entity.archived_at is null
       and (version_detail.resource_id is not null or snapshot.revision_id is not null)
	)`, target.InternalID, publicID).Scan(&exists); err != nil {
		return "", err
	}
	if !exists {
		return "", errMetricPageInvalid
	}
	return "version:" + publicID, nil
}

// The same visible edits supply the counts and the author list. Source withdrawal
// therefore applies immediately even when the statistics worker has not run yet.
func (s *Server) loadMetricEditHistory(ctx context.Context, target metricTarget, response *contentMetricsResponse) error {
	rows, err := s.db.Query(ctx, `select m.edit_count,m.last_edit,coalesce(u.public_id,''),coalesce(u.username,''),coalesce(u.avatar_url,''),a.occurred_at,coalesce(a.n,0)
 from metric_editor_summary($1) m
 left join lateral jsonb_to_recordset(m.recent) a(actor_id bigint,occurred_at timestamptz,n bigint) on true
 left join users u on u.id=a.actor_id order by a.occurred_at desc,a.actor_id desc`, target.RouteID)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := make([]contentMetricActor, 0, 8)
	for rows.Next() {
		var item contentMetricActor
		var occurredAt *time.Time
		if err = rows.Scan(&response.EditCount, &response.LastEditedAt, &item.ID, &item.Name, &item.AvatarURL, &occurredAt, &item.Count); err != nil {
			return err
		}
		if occurredAt != nil && item.ID != "" {
			item.OccurredAt = *occurredAt
			item.URL = "/" + item.ID
			items = append(items, item)
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	rows.Close()
	response.RecentEditors = items
	return nil
}

func (s *Server) metricDeveloperRows(ctx context.Context, target metricTarget, page collectionWindow) ([]contentMetricDeveloper, error) {
	rows, err := s.db.Query(ctx, `select creator.public_id,creator.kind,creator.name,creator.avatar_url,
		coalesce(nullif(binding.role_snapshot,''),role.name,role.code,'')
		from content_creator_bindings binding join creators creator on creator.id=binding.creator_id
		left join creator_role_definitions role on role.id=binding.role_id
		where binding.subject_type=$1 and binding.subject_id=$2 and binding.status='approved'
		  and creator.review_status='approved'
		order by binding.display_order,binding.id limit $3 offset $4`, target.Type, target.InternalID, page.Limit+1, page.Offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]contentMetricDeveloper, 0)
	for rows.Next() {
		var item contentMetricDeveloper
		if err = rows.Scan(&item.ID, &item.Kind, &item.Name, &item.AvatarURL, &item.Role); err != nil {
			return nil, err
		}
		item.URL = "/authors/" + item.ID
		if item.Kind == "team" {
			item.URL = "/teams/" + item.ID
		}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func (s *Server) loadMetricReferences(ctx context.Context, target metricTarget, locale string) ([]contentMetricReference, error) {
	// If the active glossary cannot be established, use original titles.
	var glossary *string
	if cfg, e := readAIConfigFromSettings(ctx, s.db, s.cfg.SettingsEncryptionKey, s.cfg.SettingsEncryptionKeyPrevious); e == nil {
		hash := glossaryFingerprint(cfg.Translation.Glossary)
		glossary = &hash
	}
	rows, err := s.db.Query(ctx, `select * from (select post.public_id,post.kind,coalesce(nullif(translation.title,''),post.title),post.published_at,row_number() over(partition by post.kind order by post.published_at desc,post.id desc) as pos
		from community_posts post
		left join community_post_translations translation on translation.post_id=post.id and translation.locale=$3 and translation.source_revision_id=post.published_revision_id and translation.glossary_hash=$4
		where post.kind in ('tutorial','issue','discussion','news') and post.status='active' and post.review_status='approved' and post.published_at is not null and (
			($1='resource' and exists(select 1 from community_post_resource_refs reference
				where reference.post_id=post.id and reference.resource_id=$2))
			or ($1<>'resource' and exists(select 1 from community_post_project_refs reference
				where reference.post_id=post.id and reference.target_type=$1 and reference.target_id=$2))
		)) ranked where pos<=9 order by kind,pos`, target.Type, target.InternalID, locale, glossary)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]contentMetricReference, 0)
	for rows.Next() {
		var item contentMetricReference
		if err = rows.Scan(&item.ID, &item.Kind, &item.Title, &item.PublishedAt, &item.rank); err != nil {
			return nil, err
		}
		item.URL = communityPostPath(item.Kind, item.ID)
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Server) resolveMetricImages(ctx context.Context, response *contentMetricsResponse) error {
	fields := make([]*string, 0, len(response.Editors)+len(response.RecentEditors)+len(response.Developers))
	for i := range response.Editors {
		fields = append(fields, &response.Editors[i].AvatarURL)
	}
	for i := range response.RecentEditors {
		fields = append(fields, &response.RecentEditors[i].AvatarURL)
	}
	for i := range response.Developers {
		fields = append(fields, &response.Developers[i].AvatarURL)
	}
	if len(fields) > 0 {
		return s.resolveProjectImageFields(ctx, s.ossConfigFromSettings(ctx), fields)
	}
	return nil
}

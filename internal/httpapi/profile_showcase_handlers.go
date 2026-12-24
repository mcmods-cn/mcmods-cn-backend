package httpapi

import (
	"context"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"html"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

type userShowcaseItem struct {
	EntityType string    `json:"entityType"`
	PublicID   string    `json:"publicId"`
	Name       string    `json:"name"`
	Summary    string    `json:"summary"`
	IconURL    string    `json:"iconUrl"`
	Href       string    `json:"href"`
	Roles      []string  `json:"roles"`
	UpdatedAt  time.Time `json:"updatedAt"`
}

type userContributionDay struct {
	Date  string `json:"date"`
	Count int    `json:"count"`
}

type userContributionActivity struct {
	ID         string    `json:"id"`
	EntityType string    `json:"entityType"`
	Action     string    `json:"action"`
	Name       string    `json:"name"`
	Href       string    `json:"href"`
	OccurredAt time.Time `json:"occurredAt"`
}

type userContributionsPayload struct {
	Year                    int                        `json:"year"`
	From                    string                     `json:"from"`
	To                      string                     `json:"to"`
	Total                   int                        `json:"total"`
	Days                    []userContributionDay      `json:"days"`
	Years                   []int                      `json:"years"`
	RecentActivity          []userContributionActivity `json:"recentActivity"`
	RecentActivityTruncated bool                       `json:"recentActivityTruncated"`
}

func userContributionRecentActivityQuery() string {
	return `select request.public_id,route.entity_type,
		case when request.base_revision_id is null then 'created' else 'edited' end,
		coalesce(` + followProjectTargetNameSQL("route") + `,route.public_id),
		route.canonical_path,coalesce(request.resolved_at,request.submitted_at)
		from change_requests request
		join public_routes route on route.entity_type=request.entity_type and route.internal_id=request.entity_id
		where request.submitted_by=$1 and request.status='approved' and request.entity_type is not null
		  and coalesce(request.resolved_at,request.submitted_at)>=$2
		  and ` + publicContributionTargetVisibilitySQL("route") + `
		order by coalesce(request.resolved_at,request.submitted_at) desc,request.id desc
		limit 101`
}

func publicContributionTargetVisibilitySQL(route string) string {
	return publicProjectVisibility(route, false)
}

const userShowcaseProjectsQuery = `with qualified_access as materialized (
	select access.project_type,access.project_id,
		bool_or(access.access_level='developer') is_developer,
		bool_or(access.access_level='editor') is_editor
	from effective_project_access access
	where access.user_id=$1 and access.access_level in ('developer','editor')
	group by access.project_type,access.project_id
), projects as (
	select access.project_id id,access.project_type entity_type,mod.primary_name name,mod.summary,mod.icon_url,mod.updated_at,
		access.is_developer,access.is_editor
	from qualified_access access join mods mod
		on access.project_type='mod' and mod.id=access.project_id
	where mod.review_status='approved'
	union all
	select access.project_id,access.project_type,pack.primary_name,pack.summary,pack.icon_url,pack.updated_at,
		access.is_developer,access.is_editor
	from qualified_access access join modpacks pack
		on access.project_type='modpack' and pack.id=access.project_id
	where pack.review_status='approved'
	union all
	select access.project_id,access.project_type,project.primary_name,project.summary,project.icon_url,project.updated_at,
		access.is_developer,access.is_editor
	from qualified_access access join simple_projects project
		on project.project_type=access.project_type and project.id=access.project_id
	where project.review_status='approved'
	union all
	select access.project_id,access.project_type,server.name,server.body_markdown,'',server.updated_at,
		access.is_developer,access.is_editor
	from qualified_access access join minecraft_servers server
		on access.project_type='minecraft_server' and server.id=access.project_id
	where server.review_status='approved'
	union all
	select access.project_id,access.project_type,blueprint.title,blueprint.description_markdown,coalesce((select public_id from oss_files where id=blueprint.cover_file_id),''),blueprint.updated_at,
		access.is_developer,access.is_editor
	from qualified_access access join blueprints blueprint
		on access.project_type='blueprint' and blueprint.id=access.project_id
	where blueprint.status in ('ready','partial') and blueprint.review_status in ('not_required','approved')
	union all
	select access.project_id,access.project_type,asset.display_name,asset.description,blob.hash,asset.updated_at,
		access.is_developer,access.is_editor
	from qualified_access access join skin_assets asset
		on access.project_type='skin' and asset.id=access.project_id
	join skin_texture_blobs blob on blob.hash=asset.blob_hash
	where asset.status='active' and asset.visibility='public' and asset.review_status='approved'
	union all
	select access.project_id,access.project_type,post.title,post.body_markdown,'',post.updated_at,
		access.is_developer,access.is_editor
	from qualified_access access join community_posts post
		on access.project_type='community_post' and post.id=access.project_id
	where post.status='active' and post.review_status='approved'
)
select project.entity_type,route.public_id,project.name,left(project.summary,4096),project.icon_url,
	route.canonical_path,project.is_developer,project.is_editor,project.updated_at
from projects project
join public_routes route on route.entity_type=project.entity_type and route.internal_id=project.id
order by project.updated_at desc,project.entity_type desc,route.public_id desc`

func (s *Server) userShowcase(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.visibleProfileIdentity(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	limit, ok := parsePageLimit(q.Get("limit"), 20, 100)
	if !ok {
		writeAPIError(w, 400, "SHOWCASE_PAGE_INVALID", "invalid showcase page", 0, nil)
		return
	}
	response := map[string]any{}
	pages := map[string]any{}
	for _, section := range []string{"claimedAuthors", "developerProjects", "editorProjects", "uploads", "posts"} {
		scope := fmt.Sprintf("showcase/%d/%s", identity.InternalID, section)
		cursor, err := parseUserCursor(q.Get(section+"Cursor"), scope)
		if err != nil || !cursor.At.IsZero() && (!validCatalogPublicID(cursor.PublicID) || cursor.Kind == "") {
			writeAPIError(w, 400, "SHOWCASE_PAGE_INVALID", "invalid showcase cursor", 0, nil)
			return
		}
		items, err := s.showcasePage(r.Context(), identity.InternalID, section, cursor, limit)
		if err != nil {
			writeError(w, 500, "failed to load showcase")
			return
		}
		next := ""
		if len(items) > limit {
			items = items[:limit]
			last := items[limit-1]
			next = userPageCursor{At: last.UpdatedAt, Kind: last.EntityType, PublicID: last.PublicID}.encode(scope)
		}
		response[section] = items
		pages[section] = map[string]any{"hasMore": next != "", "nextCursor": next}
	}
	contributions, err := s.loadUserContributions(r.Context(), identity.InternalID, time.Now().UTC().Year())
	if err != nil {
		writeError(w, 500, "failed to load contributions")
		return
	}
	response["contributions"] = contributions
	response["pages"] = pages
	writeJSON(w, 200, response)
}
func (s *Server) visibleProfileIdentity(w http.ResponseWriter, r *http.Request) (publicIdentity, bool) {
	id, ok := s.pathUserIdentity(w, r)
	if !ok {
		return id, false
	}
	var uid int64
	err := s.db.QueryRow(r.Context(), `select id from users where id=$1 and status<>'deleted'`, id.InternalID).Scan(&uid)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 404, "用户不存在")
		return id, false
	}
	if err != nil {
		writeError(w, 503, "读取用户资料失败")
		return id, false
	}
	return id, true
}

func (s *Server) userContributions(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.visibleProfileIdentity(w, r)
	if !ok {
		return
	}
	year, ok := requestedContributionYear(r, time.Now().UTC().Year())
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid contribution year")
		return
	}
	contributions, err := s.loadUserContributions(r.Context(), identity.InternalID, year)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load user contributions")
		return
	}
	writeJSON(w, http.StatusOK, contributions)
}

func (s *Server) showcasePage(ctx context.Context, uid int64, section string, cursor userPageCursor, limit int) ([]userShowcaseItem, error) {
	var query, role string
	switch section {
	case "claimedAuthors":
		role = "claimed_author"
		query = `select 'author'::text,a.public_id,a.name,left(a.description_markdown,4096),a.avatar_url,r.canonical_path,a.updated_at
 from creator_claims c join creators a on a.id=c.creator_id and a.kind='author' and a.review_status='approved'
 join public_routes r on r.entity_type='author' and r.internal_id=a.id where c.user_id=$1 and c.status='approved'`
	case "developerProjects", "editorProjects":
		role = "developer"
		where := "developer"
		if section == "editorProjects" {
			role = "editor"
			where = "editor and not developer"
		}
		query = `select kind,pid,name,summary,icon,href,at from (` + userShowcaseProjectsQuery + `) project(kind,pid,name,summary,icon,href,developer,editor,at) where ` + where
	case "uploads":
		role = "uploader"
		query = `select upload.entity_type,route.public_id,upload.name,left(upload.summary,4096),upload.icon_url,route.canonical_path,upload.updated_at
 from (
			select blueprint.id,'blueprint'::text entity_type,blueprint.title name,
				blueprint.description_markdown summary,coalesce((select public_id from oss_files where id=blueprint.cover_file_id),'') icon_url,blueprint.updated_at
			from blueprints blueprint
			where blueprint.owner_id=$1 and blueprint.status in ('ready','partial')
			  and blueprint.review_status in ('not_required','approved')
			union all
			select asset.id,'skin',asset.display_name,asset.description,blob.hash,asset.updated_at
			from skin_assets asset join skin_texture_blobs blob on blob.hash=asset.blob_hash
			where asset.owner_id=$1 and asset.status='active' and asset.review_status='approved'
			  and asset.visibility='public'
		) upload
		join public_routes route on route.entity_type=upload.entity_type and route.internal_id=upload.id
		`
	case "posts":
		role = "author"
		query = `select p.kind,r.public_id,p.title,left(p.body_markdown,4096),'',r.canonical_path,p.updated_at
 from community_posts p join public_routes r on r.entity_type='community_post' and r.internal_id=p.id
 where p.author_id=$1 and p.status='active' and p.review_status='approved'`
	default:
		return nil, errors.New("unknown showcase section")
	}
	rows, err := s.db.Query(ctx, `select * from (`+query+`) page(kind,pid,name,summary,icon,href,at)
 where $2::timestamptz is null or (at,kind,pid)<($2,$3,$4) order by at desc,kind desc,pid desc limit $5`, uid, nullableCursorTime(cursor.At), cursor.Kind, cursor.PublicID, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []userShowcaseItem{}
	for rows.Next() {
		var item userShowcaseItem
		if err = rows.Scan(&item.EntityType, &item.PublicID, &item.Name, &item.Summary, &item.IconURL, &item.Href, &item.UpdatedAt); err != nil {
			return nil, err
		}
		item.Summary = markdownSummary(item.Summary)
		item.Roles = []string{role}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	return s.resolveShowcaseImages(ctx, items)
}

var (
	summaryEmphasis = regexp.MustCompile(`(^|[[:space:]])_([^_\n]+)_([[:space:]]|$)`)
	summaryLink     = regexp.MustCompile(`!?\[([^\]]*)\](?:\((?:[^()\n]|\([^()]*\))*\)|\[[^\]]*\])`)
	summaryMarkup   = regexp.MustCompile("(?m)^[ \\t]*([#>+-]+|[0-9]+\\.)[ \\t]+|<[^>\\n]*>|[*~``]+|__|https?://[^\\s]+")
)

func markdownSummary(raw string) string {
	text := summaryLink.ReplaceAllString(truncateUTF8(raw, 4096), "$1")
	text = summaryEmphasis.ReplaceAllString(text, "$1$2$3")
	text = html.UnescapeString(summaryMarkup.ReplaceAllString(text, ""))
	return truncateUTF8(strings.Join(strings.Fields(text), " "), 180)
}

// Blueprints and skins serve their media through routes that check the current
// parent. Project and creator images use the stored raster binding policy.
func (s *Server) resolveShowcaseImages(ctx context.Context, items []userShowcaseItem) ([]userShowcaseItem, error) {
	if len(items) == 0 {
		return items, nil
	}
	urls := make([]string, len(items))
	for i, item := range items {
		switch {
		case item.IconURL == "":
		case item.EntityType == "blueprint":
			urls[i] = blueprintCoverPath(item.PublicID, item.IconURL)
		case item.EntityType == "skin":
			urls[i] = skinTexturePath(item.IconURL)
		default:
			urls[i] = item.IconURL
		}
	}
	resolved, err := s.resolveStoredOSSImageURLsWithConfig(ctx, s.ossConfigFromSettings(ctx), urls)
	if err != nil {
		return nil, err
	}
	for i := range items {
		items[i].IconURL = resolved[i]
	}
	return items, nil
}

func (s *Server) loadUserContributions(ctx context.Context, userID int64, year int) (userContributionsPayload, error) {
	now := time.Now().UTC()
	from, to := contributionDateRange(year, now)
	result := userContributionsPayload{
		Year: year, From: from.Format("2006-01-02"), To: to.Format("2006-01-02"),
		Days: make([]userContributionDay, 0), Years: make([]int, 0), RecentActivity: make([]userContributionActivity, 0),
	}
	rows, err := s.db.Query(ctx, `select contribution_date::text,contribution_count
		from user_daily_contributions
		where user_id=$1 and contribution_date between $2::date and $3::date
		order by contribution_date`, userID, from.Format("2006-01-02"), to.Format("2006-01-02"))
	if err != nil {
		return userContributionsPayload{}, err
	}
	for rows.Next() {
		var item userContributionDay
		if err = rows.Scan(&item.Date, &item.Count); err != nil {
			rows.Close()
			return userContributionsPayload{}, err
		}
		result.Total += item.Count
		result.Days = append(result.Days, item)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return userContributionsPayload{}, err
	}
	rows.Close()

	yearRows, err := s.db.Query(ctx, `select distinct extract(year from contribution_date)::integer
		from user_daily_contributions where user_id=$1 order by 1 desc`, userID)
	if err != nil {
		return userContributionsPayload{}, err
	}
	for yearRows.Next() {
		var availableYear int
		if err = yearRows.Scan(&availableYear); err != nil {
			yearRows.Close()
			return userContributionsPayload{}, err
		}
		result.Years = appendContributionYear(result.Years, availableYear)
	}
	if err = yearRows.Err(); err != nil {
		yearRows.Close()
		return userContributionsPayload{}, err
	}
	yearRows.Close()
	result.Years = appendContributionYear(result.Years, now.Year())
	result.Years = appendContributionYear(result.Years, year)
	sort.Sort(sort.Reverse(sort.IntSlice(result.Years)))

	activityRows, err := s.db.Query(ctx, userContributionRecentActivityQuery(), userID, now.AddDate(0, -1, 0))
	if err != nil {
		return userContributionsPayload{}, err
	}
	for activityRows.Next() {
		var item userContributionActivity
		if err = activityRows.Scan(&item.ID, &item.EntityType, &item.Action, &item.Name, &item.Href, &item.OccurredAt); err != nil {
			activityRows.Close()
			return userContributionsPayload{}, err
		}
		if len(result.RecentActivity) < 100 {
			result.RecentActivity = append(result.RecentActivity, item)
		} else {
			result.RecentActivityTruncated = true
		}
	}
	if err = activityRows.Err(); err != nil {
		activityRows.Close()
		return userContributionsPayload{}, err
	}
	activityRows.Close()
	return result, nil
}

func requestedContributionYear(r *http.Request, currentYear int) (int, bool) {
	raw := strings.TrimSpace(r.URL.Query().Get("year"))
	if raw == "" {
		return currentYear, true
	}
	year, err := strconv.Atoi(raw)
	return year, err == nil && year >= 1970 && year <= currentYear
}

func contributionDateRange(year int, now time.Time) (time.Time, time.Time) {
	now = now.UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	if year == today.Year() {
		return today.AddDate(-1, 0, 1), today
	}
	return time.Date(year, time.January, 1, 0, 0, 0, 0, time.UTC), time.Date(year, time.December, 31, 0, 0, 0, 0, time.UTC)
}

func appendContributionYear(years []int, year int) []int {
	for _, existing := range years {
		if existing == year {
			return years
		}
	}
	return append(years, year)
}

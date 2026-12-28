package httpapi

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"mcmods-cn-backend/internal/searchindex"
)

type serverCatalogDatabaseRow struct {
	Item          minecraftServerListItem
	InternalID    int64
	CreatedAt     time.Time
	UpdatedAt     time.Time
	SortName      string
	HeatSortAsc   int64
	HeatSortDesc  int64
	DownloadCount int64
	FavoriteCount int64
	RatingScore   int64
	RatingCount   int64
	ViewCount     int64
	CommentCount  int64
}

func (s *Server) databaseServerCatalogPage(ctx context.Context, request serverCatalogPageRequest) ([]serverCatalogDatabaseRow, bool, error) {
	return s.loadServerPage(ctx, request, nil)
}

func serverCatalogConditions(request serverCatalogPageRequest) ([]string, []any) {
	where := []string{"server.review_status='approved'"}
	arguments := make([]any, 0, 16)
	add := func(format string, value any) {
		arguments = append(arguments, value)
		where = append(where, fmt.Sprintf(format, len(arguments)))
	}
	if request.Query != "" {
		add(`server.id in (
 select id from minecraft_servers where public_id=lower($%[1]d)
 union all select id from minecraft_servers where to_tsvector('simple',name||' '||short_description||' '||body_markdown||' '||last_motd) @@ plainto_tsquery('simple',$%[1]d)
 union all select id from minecraft_servers where catalog_search_grams(name) @> catalog_search_grams($%[1]d) and strpos(lower(name),lower($%[1]d))>0
 union all select sm.server_id from minecraft_server_mods sm where catalog_search_grams(sm.raw_mod_id) @> catalog_search_grams($%[1]d)
 and strpos(lower(sm.raw_mod_id),lower($%[1]d))>0
 union all select sm.server_id from minecraft_server_mods sm join mods m on m.id=sm.mod_id and m.review_status='approved'
 where catalog_search_grams(m.project_code||' '||m.slug||' '||m.primary_name||' '||m.secondary_name) @> catalog_search_grams($%[1]d)
 and strpos(lower(concat_ws(' ',m.project_code,m.slug,m.primary_name,m.secondary_name)),lower($%[1]d))>0
 union all select sm.server_id from mod_identifiers mi join mods m on m.id=mi.mod_id and m.review_status='approved'
 join minecraft_server_mods sm on sm.mod_id=m.id where catalog_search_grams(mi.identifier) @> catalog_search_grams($%[1]d) and strpos(lower(mi.identifier),lower($%[1]d))>0)`, request.Query)
	}
	if request.Tag != "" {
		add("server.primary_tag=$%d", request.Tag)
	}
	if request.Language != "" {
		add("server.languages @> array[$%d]::text[]", request.Language)
	}
	if len(request.Versions) > 0 {
		if request.VersionMode == "all" {
			add("server.minecraft_versions @> $%d::text[]", request.Versions)
		} else {
			add("server.minecraft_versions && $%d::text[]", request.Versions)
		}
	}
	for _, modFilter := range request.ModFilters {
		arguments = append(arguments, modFilter)
		position := len(arguments)
		where = append(where, fmt.Sprintf(`exists(
			select 1 from minecraft_server_mods filter_mod
			left join mods collected_mod on collected_mod.id=filter_mod.mod_id and collected_mod.review_status='approved'
			where filter_mod.server_id=server.id and (
				lower(filter_mod.raw_mod_id)=lower($%d)
				or lower(coalesce(collected_mod.project_code,''))=lower($%d)
				or lower(coalesce(collected_mod.slug,''))=lower($%d)
				or lower(collected_mod.primary_name)=lower($%[1]d) or lower(collected_mod.secondary_name)=lower($%[1]d)
 or collected_mod.id in (select identifier.mod_id from mod_identifiers identifier where lower(identifier.identifier)=lower($%[4]d))
			)
		)`, position, position, position, position))
	}
	for _, filter := range []struct {
		format string
		value  string
	}{
		{"server.modded=$%d", request.Modded}, {"server.last_online=$%d", request.Online},
		{"server.has_whitelist=$%d", request.Whitelist}, {"server.online_mode=$%d", request.OnlineMode},
	} {
		if filter.value == "true" || filter.value == "false" {
			add(filter.format, filter.value == "true")
		}
	}
	if request.ExcludeSiteID != "" {
		add("server.public_id<>$%d", request.ExcludeSiteID)
	}
	return where, arguments
}

func (s *Server) loadServerPage(ctx context.Context, request serverCatalogPageRequest, ranked []int64) ([]serverCatalogDatabaseRow, bool, error) {
	where, arguments := serverCatalogConditions(request)
	var joins, extra, order string
	var row serverCatalogDatabaseRow
	var destinations []any
	if ranked != nil {
		arguments = append(arguments, ranked)
		where = append(where, fmt.Sprintf("server.id=any($%d::bigint[])", len(arguments)))
		order = fmt.Sprintf("array_position($%d::bigint[],server.id)", len(arguments))
	} else {
		if predicate, values := serverCatalogDatabaseCursorPredicate(request, len(arguments)+1); predicate != "" {
			where = append(where, predicate)
			arguments = append(arguments, values...)
		}
		order = serverCatalogDatabaseOrder(request)
		for _, k := range serverOrderKeys(request, &row, nil) {
			extra += "," + k.sql
			destinations = append(destinations, k.dest)
			if strings.Contains(k.sql, "popularity.") {
				joins = `left join public_routes popularity_route on popularity_route.entity_type='minecraft_server' and popularity_route.internal_id=server.id
 left join content_popularity_stats popularity on popularity.object_route_id=popularity_route.id`
			}
		}
	}
	arguments = append(arguments, request.Limit+1)
	rows, err := s.db.Query(ctx, fmt.Sprintf(`select server.public_id,server.name,server.short_description,
		coalesce('/api/v1/server-icons/'||server.icon_digest,''),server.modded,server.loader,server.languages,server.primary_tag,
		server.minecraft_versions,server.last_online,coalesce(server.last_latency_ms,-1),
		server.last_players_online,server.last_players_max,server.last_checked_at,
 server.id%s from minecraft_servers server %s where %s order by %s limit $%d`, extra, joins, strings.Join(where, " and "), order, len(arguments)), arguments...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	pageRows := make([]serverCatalogDatabaseRow, 0, request.Limit+1)
	for rows.Next() {
		row = serverCatalogDatabaseRow{}
		var latency int
		if err = rows.Scan(append([]any{
			&row.Item.ID, &row.Item.Name, &row.Item.ShortDescription, &row.Item.IconURL,
			&row.Item.Modded, &row.Item.Loader, &row.Item.Languages, &row.Item.PrimaryTag,
			&row.Item.MinecraftVersions, &row.Item.Online, &latency, &row.Item.PlayersOnline,
			&row.Item.PlayersMax, &row.Item.LastCheckedAt, &row.InternalID}, destinations...)...); err != nil {
			return nil, false, err
		}
		if latency >= 0 {
			row.Item.LatencyMS = &latency
		}
		pageRows = append(pageRows, row)
	}
	if err = rows.Err(); err != nil {
		return nil, false, err
	}
	hasMore := len(pageRows) > request.Limit
	if hasMore && ranked == nil {
		pageRows = pageRows[:request.Limit]
	}
	return pageRows, hasMore, nil
}

func serverCatalogDatabaseHeatExpression(direction catalogSortDirection) string {
	onlineValue := "case when server.last_online then 1 else 0 end"
	if direction == catalogSortAscending {
		onlineValue = "case when server.last_online then 0 else 1 end"
	}
	return "server.catalog_heat*2+" + onlineValue
}

// One ordered descriptor drives both keyset adapters. SQL timestamps retain
// PostgreSQL precision. The external index stores its timestamps as integers.
type serverOrderKey struct {
	sql, index string
	dest       any
	value      any
	hit        int64
}

func serverOrderKeys(r serverCatalogPageRequest, row *serverCatalogDatabaseRow, h *searchindex.SearchHit) []serverOrderKey {
	if row == nil {
		row = &serverCatalogDatabaseRow{}
	}
	if h == nil {
		h = &searchindex.SearchHit{}
	}
	c := r.Cursor
	if c == nil {
		c = &serverCatalogPageCursor{}
	}
	updated := serverOrderKey{"server.updated_at", "updated_at", &row.UpdatedAt, c.UpdatedAt, h.UpdatedAt}
	var main serverOrderKey
	switch r.Sort {
	case catalogSortName:
		return []serverOrderKey{{"lower(server.name)", "name", &row.SortName, c.Name, 0}}
	case catalogSortPublished:
		main = serverOrderKey{"coalesce(server.published_at,server.created_at)", "created_at", &row.CreatedAt, c.CreatedAt, h.CreatedAt}
	case catalogSortUpdated, catalogSortCollected:
		return []serverOrderKey{updated}
	case catalogSortRating:
		return []serverOrderKey{{"coalesce((popularity.bayesian_rating*10000)::bigint,0)", "rating_score", &row.RatingScore, c.Primary, h.RatingScore}, {"coalesce(popularity.rating_count,0)", "rating_count", &row.RatingCount, c.Secondary, h.RatingCount}}
	case catalogSortDownloads:
		main = serverOrderKey{"coalesce(popularity.download_count,0)", "download_count", &row.DownloadCount, c.Primary, h.DownloadCount}
	case catalogSortFavorites:
		main = serverOrderKey{"coalesce(popularity.favorite_count,0)", "favorite_count", &row.FavoriteCount, c.Primary, h.FavoriteCount}
	case catalogSortViews:
		main = serverOrderKey{"coalesce(popularity.view_count,0)", "view_count", &row.ViewCount, c.Primary, h.ViewCount}
	case catalogSortComments:
		main = serverOrderKey{"coalesce(popularity.comment_count,0)", "comment_count", &row.CommentCount, c.Primary, h.CommentCount}
	default:
		main = serverOrderKey{serverCatalogDatabaseHeatExpression(r.Direction), "heat_sort_desc", &row.HeatSortDesc, c.Primary, h.HeatSortDesc}
		if r.Direction == catalogSortAscending {
			main.index = "heat_sort_asc"
			main.dest = &row.HeatSortAsc
			main.hit = h.HeatSortAsc
		}
	}
	return []serverOrderKey{main, updated}
}

func serverCatalogDatabaseOrder(request serverCatalogPageRequest) string {
	direction := " " + string(request.Direction)
	var fields []string
	for _, k := range serverOrderKeys(request, nil, nil) {
		fields = append(fields, k.sql+direction)
	}
	return strings.Join(append(fields, "server.id"+direction), ",")
}

func serverCatalogDatabaseCursorPredicate(request serverCatalogPageRequest, start int) (string, []any) {
	if request.Cursor == nil || request.Cursor.Mode != serverCatalogCursorSQL {
		return "", nil
	}
	op := ">"
	if request.Direction == catalogSortDescending {
		op = "<"
	}
	var fields, params []string
	var args []any
	for _, k := range serverOrderKeys(request, nil, nil) {
		fields = append(fields, k.sql)
		args = append(args, k.value)
	}
	fields = append(fields, "server.id")
	args = append(args, request.Cursor.ID)
	for i := range fields {
		params = append(params, "$"+strconv.Itoa(start+i))
	}
	return "(" + strings.Join(fields, ",") + ") " + op + " (" + strings.Join(params, ",") + ")", args
}

func serverCatalogDatabaseNextCursor(request serverCatalogPageRequest, row serverCatalogDatabaseRow) string {
	cursor := serverCatalogPageCursor{Version: serverCatalogCursorVersion, Scope: request.Scope, Sort: request.Sort, Direction: request.Direction, Mode: serverCatalogCursorSQL,
		ID: row.InternalID, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, Name: row.SortName}
	for i, k := range serverOrderKeys(request, &row, nil) {
		if value, ok := k.dest.(*int64); ok {
			if i == 0 {
				cursor.Primary = *value
			} else {
				cursor.Secondary = *value
			}
		}
	}
	return encodeServerCatalogPageCursor(cursor)
}

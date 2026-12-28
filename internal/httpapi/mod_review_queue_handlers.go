package httpapi

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type modContentReviewItem struct {
	ID            string    `json:"id"`
	Source        string    `json:"source"`
	Category      string    `json:"category"`
	Operation     string    `json:"operation"`
	AggregateType string    `json:"aggregateType"`
	ProjectType   string    `json:"projectType,omitempty"`
	ProjectID     string    `json:"projectId,omitempty"`
	ModSiteID     string    `json:"modSiteId"`
	ModName       string    `json:"modName"`
	UserID        *string   `json:"userId,omitempty"`
	Username      string    `json:"username"`
	Title         string    `json:"title"`
	Summary       string    `json:"summary"`
	CreatedAt     time.Time `json:"createdAt"`
	ReviewURL     string    `json:"reviewUrl"`
	ReviewerScope string    `json:"reviewerScope"`
}

const contentReviewQueueCTE = `
	with queue as not materialized (
		select revision.public_id id,'revision'::text source,'mod'::text category,
		       case when request.base_revision_id is null then 'create' else 'edit' end operation,
		       revision.aggregate_type,'mod'::text project_type,mod.project_code project_id,
		       mod.slug,mod.primary_name project_name,request.submitted_by user_id,
		       'Mod revision #' || revision.revision_no title,request.reason summary,revision.created_at,false requires_global,revision.id revision_id
		from content_revisions revision
		join change_requests request on request.proposed_revision_id=revision.id
		join mods mod on mod.id=revision.entity_id
		where revision.aggregate_type='mod' and request.status='pending'
		union all
		select revision.public_id,'modpack','modpack',case when request.base_revision_id is null then 'create' else 'edit' end,
		       revision.aggregate_type,'modpack',pack.public_id,pack.slug,pack.primary_name,request.submitted_by,
		       'Modpack revision #' || revision.revision_no,request.reason,revision.created_at,false,revision.id
		from content_revisions revision
		join change_requests request on request.proposed_revision_id=revision.id
		join modpacks pack on pack.id=revision.entity_id
		where revision.aggregate_type='modpack' and request.status='pending'
		union all
		select revision.public_id,project.project_type,project.project_type,
		       case when request.base_revision_id is null then 'create' else 'edit' end,
		       revision.aggregate_type,project.project_type,project.public_id,project.slug,project.primary_name,request.submitted_by,
		       initcap(replace(project.project_type,'_',' ')) || ' revision #' || revision.revision_no,
		       request.reason,revision.created_at,false,revision.id
		from content_revisions revision
		join change_requests request on request.proposed_revision_id=revision.id
		join simple_projects project on project.id=revision.entity_id and project.project_type=revision.entity_type
		where revision.aggregate_type='simple_project' and request.status='pending'
		union all
		select revision.public_id,'mod_content',
		       case coalesce(request.metadata->>'kind','resource')
		         when 'version' then 'mod_content_version'
		         when 'template' then 'mod_content_template'
		         when 'section' then 'mod_content_section'
		         when 'layout' then 'mod_content_layout'
		         else 'mod_content_resource' end,
		       coalesce(nullif(request.metadata->>'operation',''),case when request.base_revision_id is null then 'create' else 'edit' end),
		       revision.aggregate_type,'mod',mod.project_code,mod.slug,mod.primary_name,request.submitted_by,
		       case coalesce(request.metadata->>'kind','resource')
		         when 'version' then 'Mod data version'
		         when 'template' then 'Mod data template'
		         when 'section' then 'Mod data section'
		         when 'layout' then 'Arrange mod data'
		         else 'Mod data entry' end || ': ' || coalesce(request.metadata->>'publicId',revision.aggregate_key),
		       request.reason,revision.created_at,false,revision.id
		from content_revisions revision
		join change_requests request on request.proposed_revision_id=revision.id
		join mods mod on mod.project_code=request.metadata->>'modId'
		where revision.aggregate_type in ('mod_content_version','mod_content_template','mod_content_section','mod_content_resource')
		  and request.status='pending'
		union all
		select revision.public_id,'entry','mod_content_entry','edit',revision.aggregate_type,'mod',mod.project_code,
		       mod.slug,mod.primary_name,request.submitted_by,
		       'Entry introduction: ' || coalesce(request.metadata->>'objectId',revision.aggregate_key),request.reason,revision.created_at,false,revision.id
		from content_revisions revision
		join change_requests request on request.proposed_revision_id=revision.id
		join mods mod on mod.slug=request.metadata->>'siteId'
		where revision.aggregate_type='catalog_resource' and request.status='pending'
		union all
		select revision.public_id,'catalog','global_catalog',coalesce(nullif(request.metadata->>'operation',''),'edit'),
		       revision.aggregate_type,''::text,''::text,''::text,'Global catalog'::text,request.submitted_by,
		       case revision.aggregate_type
		         when 'catalog_editor_resource' then 'Resource: '
		         when 'catalog_editor_tag' then 'Tag: '
		         when 'catalog_editor_recipe_type' then 'Recipe type: '
		         when 'catalog_editor_recipe_template' then 'Recipe template: '
		         else 'Recipe: ' end || revision.aggregate_key,
		       request.reason,revision.created_at,true,revision.id
		from content_revisions revision
		join change_requests request on request.proposed_revision_id=revision.id
		where revision.aggregate_type in ('catalog_editor_resource','catalog_editor_tag','catalog_editor_recipe_type','catalog_editor_recipe_template','catalog_editor_recipe')
		  and request.status='pending'
		union all
		select revision.public_id,'localization','content_localization',coalesce(nullif(request.metadata->>'operation',''),'edit'),
		       revision.aggregate_type,''::text,''::text,''::text,'Content localization'::text,request.submitted_by,
		       'Localization: ' || revision.aggregate_key,request.reason,revision.created_at,true,revision.id
		from content_revisions revision
		join change_requests request on request.proposed_revision_id=revision.id
		where revision.aggregate_type='catalog_localization' and request.status='pending'
		union all
		select revision.public_id,'blueprint','blueprint',coalesce(nullif(request.metadata->>'operation',''),case when request.base_revision_id is null then 'create' else 'edit' end),
		       revision.aggregate_type,''::text,''::text,blueprint.public_id,blueprint.title,request.submitted_by,
		       'Blueprint: ' || blueprint.title,
		       request.reason,revision.created_at,true,revision.id
		from content_revisions revision
		join change_requests request on request.proposed_revision_id=revision.id
		join blueprints blueprint on blueprint.public_id=revision.aggregate_key
		where revision.aggregate_type='blueprint' and request.status='pending'
		union all
		select revision.public_id,'skin','skin',coalesce(nullif(request.metadata->>'operation',''),case when request.base_revision_id is null then 'create' else 'edit' end),
		       revision.aggregate_type,''::text,''::text,skin.public_id,skin.display_name,request.submitted_by,
		       'Skin: ' || skin.display_name,request.reason,revision.created_at,true,revision.id
		from content_revisions revision
		join change_requests request on request.proposed_revision_id=revision.id
		join skin_assets skin on skin.public_id=revision.aggregate_key
		where revision.aggregate_type='skin' and request.status='pending'
		union all
		select revision.public_id,'creator','creator',case when request.base_revision_id is null then 'create' else 'edit' end,
		       revision.aggregate_type,''::text,''::text,creator.public_id,creator.name,request.submitted_by,
		       case creator.kind when 'team' then 'Team: ' else 'Author: ' end || creator.name,
		       request.reason,revision.created_at,true,revision.id
		from content_revisions revision
		join change_requests request on request.proposed_revision_id=revision.id
		join creators creator on creator.public_id=revision.aggregate_key
		where revision.aggregate_type='creator' and request.status='pending'
		union all
		select revision.public_id,post.kind,'community_' || post.kind,
		       case when request.base_revision_id is null then 'create' else 'edit' end,
		       revision.aggregate_type,''::text,''::text,post.public_id,post.title,request.submitted_by,
		       case post.kind when 'tutorial' then 'Tutorial: ' when 'issue' then 'BUG / feature: '
		            when 'news' then 'News: ' else 'Question: ' end || post.title,
		       request.reason,revision.created_at,true,revision.id
		from content_revisions revision
		join change_requests request on request.proposed_revision_id=revision.id
		join community_posts post on post.public_id=revision.aggregate_key
		where revision.aggregate_type='community_post' and request.status='pending'
		union all
		select revision.public_id,'changelog','project_changelog',
		       case when request.base_revision_id is null then 'create' else 'edit' end,
		       revision.aggregate_type,target.entity_type,target.public_id,coalesce(nullif(target.canonical_path,''),entry.public_id),
		       coalesce(mod.primary_name,pack.primary_name,project.primary_name,server.name,target.public_id),request.submitted_by,
		       'Changelog: ' || entry.project_version,request.reason,revision.created_at,false,revision.id
		from content_revisions revision
		join change_requests request on request.proposed_revision_id=revision.id
		join project_changelogs entry on entry.public_id=revision.aggregate_key
		join public_routes target on target.id=entry.object_route_id
		left join mods mod on target.entity_type='mod' and mod.id=target.internal_id
		left join modpacks pack on target.entity_type='modpack' and pack.id=target.internal_id
		left join simple_projects project on target.entity_type=project.project_type and project.id=target.internal_id
		left join minecraft_servers server on target.entity_type='minecraft_server' and server.id=target.internal_id
		where revision.aggregate_type='project_changelog' and request.status='pending'
		union all
		select export_revision.id,'export','catalog_import','import','catalog_import','mod',mod.project_code,
		       mod.slug,mod.primary_name,export_revision.submitted_by,
		       'mcmods_exporter ' || export_revision.minecraft_version || ' / ' || export_revision.loader,
		       export_revision.source_namespace || ' revision ' || export_revision.revision_no,
		       export_revision.created_at,false,null::bigint
		from catalog_import_revisions export_revision
		join mods mod on mod.id=export_revision.mod_id
		where export_revision.status in ('ready','partial') and not export_revision.is_active
	), visible as materialized (
		select revision_id,id,source,category,operation,project_type,created_at,
      ($8::text='' or strpos(lower(project_name || ' ' || title || ' ' ||
        coalesce((select username from users where users.id=queue.user_id),'') || ' ' || project_id),$8)>0) matches
      from queue
      where ($2::boolean and requires_global)
        or (not requires_global and ($3::boolean or (
         (project_id=any($1::text[]) or ($11::boolean and not project_id=any($12::text[])))
         and user_id>0 and user_id<>$4::bigint
        )))
 ), filtered as materialized (
    select revision_id,id,source,created_at from visible
    where ($5::text='' or category=$5)
      and ($6::text='' or operation=$6)
      and ($7::text='' or project_type=$7)
      and matches
 )`

const reviewPage = `,
 page_keys as materialized (
   select * from filtered order by created_at,id,source limit $9 offset $10
 )` + reviewHydration

const reviewHydration = `, page as (
    select q.id,q.source,q.category,q.operation,q.aggregate_type,q.project_type,q.project_id,
      q.slug,q.project_name,u.public_id user_public_id,coalesce(u.username,'') username,q.title,q.created_at,
      case when q.requires_global or $3 then 'global' else 'project' end reviewer_scope,
      case q.source when 'revision' then '/api/v1/mods/'||q.slug||'/revisions/'||q.id
        when 'export' then '/api/v1/admin/export-revisions/'||q.id||'/activate'
        else '/api/v1/content-revisions/'||q.id end review_url,
      case when q.source in ('creator','blueprint') then coalesce((
        select left(string_agg(part.line,E'\n' order by part.id),8192) from (
          select c.id,left(c.path,512)||': '||left(coalesce(c.before_value::text,'empty'),4096)
            ||' -> '||left(coalesce(c.after_value::text,'empty'),4096) line
          from content_change_items c where c.revision_id=k.revision_id
          order by c.id limit 64
        ) part),q.summary) else q.summary end summary
    from page_keys k
    cross join lateral (select * from queue where revision_id=k.revision_id and source=k.source
      union all select * from queue where k.source='export' and source='export' and id=k.id limit 1) q
    left join users u on u.id=q.user_id
	)`

const reviewFacets = `, facet_counts as (
 select grouping(category,operation,project_type) level,coalesce(category,operation,project_type) value,count(*) n
 from visible group by grouping sets ((category),(operation),(project_type))
 ), facets as (
 select level,jsonb_agg(jsonb_build_object('value',value,'count',n) order by value) items
 from facet_counts where value<>'' group by level
 )`

const reviewItems = `
 select coalesce((select jsonb_agg(jsonb_strip_nulls(jsonb_build_object(
		'id',id,'source',source,'category',category,'operation',operation,'aggregateType',aggregate_type,
		'projectType',nullif(project_type,''),'projectId',nullif(project_id,''),'modSiteId',slug,'modName',project_name,
		'userId',user_public_id,'username',username,'title',title,'summary',summary,'createdAt',created_at,
		'reviewUrl',review_url,'reviewerScope',reviewer_scope
	)) order by created_at,id,source) from page),'[]'::jsonb)`

const contentReviewQueueQuery = contentReviewQueueCTE + reviewPage + reviewFacets + reviewItems + `,
	(select count(*)::bigint from filtered),
	jsonb_build_object(
		'categories',coalesce((select items from facets where level=3),'[]'::jsonb),
		'operations',coalesce((select items from facets where level=5),'[]'::jsonb),
		'projectTypes',coalesce((select items from facets where level=6),'[]'::jsonb)
	)`

// Without exact totals the visibility and filter predicates can be pushed
// through to each ordered source, without building aggregate worktables.
var reviewInline = strings.ReplaceAll(contentReviewQueueCTE, " as materialized (", " as not materialized (")

// Probe the first ordered keys on each side of the union. If historical
// revisions or scope filters leave too few matches, use the complete
// filtered plan in the same snapshot. Deep offsets skip the probes.
func reviewItemsOnlyQuery(offset int64) string {
	if offset >= 500 {
		return reviewInline + reviewPage + reviewItems
	}
	return reviewInline + `,
 probes as materialized (
  (select r.id revision_id,r.public_id id,r.created_at from content_revisions r
   order by r.created_at,r.public_id limit (($9::bigint+$10::bigint)*2))
  union all
  (select null::bigint,id,created_at from catalog_import_revisions
   where status in ('ready','partial') and not is_active order by created_at,id limit (($9+$10)*2))
 order by created_at,id fetch first (($9+$10)*2) rows with ties
 ),
 hits as materialized (
  select f.* from probes p cross join lateral (
   select * from filtered where p.revision_id=revision_id
   union all select * from filtered where p.revision_id is null and source='export' and id=p.id limit 1
  ) f
 ),
 enough as (select count(*)>=$9+$10 ok from hits),
 page_keys as materialized (
   select * from hits where (select ok from enough)
   union all select * from filtered where not (select ok from enough)
   order by created_at,id,source limit $9 offset $10
 )` + reviewHydration + reviewItems
}

func (s *Server) adminModContentReviews(w http.ResponseWriter, r *http.Request) {
	claims := currentClaims(r)
	if !canAccessAnyReviewQueue(claims) {
		writeError(w, http.StatusForbidden, "permission denied")
		return
	}
	category := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("category")))
	operation := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("operation")))
	projectType := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("projectType")))
	query := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	queryRunes := []rune(query)
	if len(queryRunes) > 100 {
		query = string(queryRunes[:100])
	}
	limit := boundedReviewQueueInt(r.URL.Query().Get("limit"), 50, 1, 100)
	offset := reviewQueueOffset(r.URL.Query().Get("offset"))
	var items, facets []byte
	var total int64
	statement := contentReviewQueueQuery
	outputs := []any{&items, &total, &facets}
	itemsOnly := r.URL.Query().Get("includeStats") == "false"
	if itemsOnly {
		statement = reviewItemsOnlyQuery(offset)
		outputs = outputs[:1]
	}
	err := s.db.QueryRow(
		r.Context(), statement,
		projectReviewIDs(claims), canReviewAllContent(claims), canReviewAllProjects(claims), claims.Subject,
		category, operation, projectType, query, limit, offset,
		claimsAllow(claims, "project.review.*"), projectReviewDeniedIDs(claims),
	).Scan(outputs...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load pending reviews")
		return
	}
	if itemsOnly {
		writeJSON(w, http.StatusOK, map[string]any{"items": json.RawMessage(items)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items": json.RawMessage(items), "total": total, "facets": json.RawMessage(facets),
	})
}

func boundedReviewQueueInt(raw string, fallback, minimum, maximum int) int {
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return fallback
	}
	return min(maximum, max(minimum, value))
}

func reviewQueueOffset(raw string) int64 {
	value, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || value < 0 {
		return 0
	}
	return value
}

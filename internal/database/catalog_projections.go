package database

func catalogProjectionsStatements() []string {
	return []string{
		`create or replace function sync_content_view_popularity_fact() returns trigger as $$
		begin
            if tg_op='DELETE' and not exists(select 1 from public_routes where id=old.object_route_id) then return old;end if;
			if tg_op='INSERT' then
				perform adjust_content_popularity_view_total(new.object_route_id,new.counter_shard,new.views);
			elsif tg_op='DELETE' then
				perform adjust_content_popularity_view_total(old.object_route_id,old.counter_shard,-old.views);
			elsif old.object_route_id=new.object_route_id and old.counter_shard=new.counter_shard then
				perform adjust_content_popularity_view_total(new.object_route_id,new.counter_shard,new.views-old.views);
			else
				perform adjust_content_popularity_view_total(old.object_route_id,old.counter_shard,-old.views);
				perform adjust_content_popularity_view_total(new.object_route_id,new.counter_shard,new.views);
			end if;
			if tg_op='DELETE' then return old; end if; return new;
		end;
		$$ language plpgsql`,
		`create or replace function sync_content_download_popularity_fact() returns trigger as $$
		begin
            if tg_op='DELETE' and not exists(select 1 from public_routes where id=old.object_route_id) then return old;end if;
			if tg_op='INSERT' then
				perform adjust_content_popularity_lifetime_facts(new.object_route_id,0,0,new.downloads,0,0,0,0,0);
			elsif tg_op='DELETE' then
				perform adjust_content_popularity_lifetime_facts(old.object_route_id,0,0,-old.downloads,0,0,0,0,0);
			elsif old.object_route_id=new.object_route_id then
				perform adjust_content_popularity_lifetime_facts(new.object_route_id,0,0,new.downloads-old.downloads,0,0,0,0,0);
			else
				perform adjust_content_popularity_lifetime_facts(old.object_route_id,0,0,-old.downloads,0,0,0,0,0);
				perform adjust_content_popularity_lifetime_facts(new.object_route_id,0,0,new.downloads,0,0,0,0,0);
			end if;
			if tg_op='DELETE' then return old; end if; return new;
		end;
		$$ language plpgsql`,
		`create or replace function sync_content_project_page_popularity_fact() returns trigger as $$
		begin
            if tg_op='DELETE' and not exists(select 1 from public_routes where id=old.object_route_id) then return old;end if;
			perform adjust_content_popularity_lifetime_facts(
				case when tg_op='DELETE' then old.object_route_id else new.object_route_id end,
				0,case when tg_op='DELETE' then -1 else 1 end,0,0,0,0,0,0);
			if tg_op='DELETE' then return old; end if; return new;
		end;
		$$ language plpgsql`,
		// Use the same 90 UTC calendar days for comments and other content.
		// These counters include archived actions. Never count a future day.
		`create function recent_author_actions(actor bigint) returns bigint language sql stable strict as $$
 select coalesce(sum(action_count),0)::bigint from user_statistics_daily where user_id=actor
 and stat_date between (now() at time zone 'UTC')::date-89 and (now() at time zone 'UTC')::date
 $$`,
		`create or replace function content_user_trust(target_user_id bigint) returns numeric as $$
			select case
				when account.status<>'active' or account.security_score<40 then 0.2
				when account.created_at>now()-interval '30 days' then 0.5
				when coalesce(experience.level,0)>=5 or recent_author_actions(account.id)>=20 then 1.2
				else 1 end
			from users account left join user_experience experience on experience.user_id=account.id
			where account.id=target_user_id
		$$ language sql stable strict`,
		`insert into content_popularity_thresholds values ('community_post',1,100,1,1,2000,50),('skin',1,100,5000,1,2000,50)`,
		`drop index idx_community_post_catalog_downloads,idx_community_post_catalog_favorites,idx_community_post_catalog_rating,idx_skin_public_catalog_favorites,idx_skin_public_catalog_rating`,
		`create function queue_social_catalog_counts() returns trigger language plpgsql as $$
 declare rid bigint;
 begin
 select id into rid from public_routes where entity_type=coalesce(new.target_type,old.target_type)
 and internal_id=coalesce(new.target_id,old.target_id) and entity_type in ('skin','community_post');
 if found then perform enqueue_content_stats_refresh(rid,false,true);end if; return null;
 end $$`,
		`create trigger social_catalog_counts after insert or update or delete on comment_target_counts
 for each row execute function queue_social_catalog_counts()`,
		`create function queue_catalog_views() returns trigger language plpgsql as $$
 declare rid bigint:=coalesce(new.object_route_id,old.object_route_id);
 begin
 if exists(select from public_routes where id=rid and entity_type in ('skin','community_post')) then
 perform enqueue_content_stats_refresh(rid,true,true);end if;
 return null;
 end $$`,
		`create trigger social_catalog_views after insert or update or delete on content_view_daily for each row execute function queue_catalog_views()`,
		`create function queue_skin_downloads() returns trigger language plpgsql as $$
 begin
 perform enqueue_content_stats_refresh(id,false,true) from public_routes where entity_type='skin' and internal_id=new.id;
 return null;end $$`,
		`create trigger social_skin_downloads after update of downloads on skin_assets for each row when(old.downloads<>new.downloads) execute function queue_skin_downloads()`,
		`create or replace function refresh_content_popularity(target_route_id bigint) returns void as $$
		declare
			route_type text; route_internal_id bigint; route_created_at timestamptz;
			total_views bigint; total_unique_views bigint; total_pages integer; total_downloads bigint;
			total_favorites bigint; total_comments bigint; total_commenters bigint; total_ratings bigint; total_rating_score bigint;
			route_average_rating numeric; global_average numeric; bayesian numeric; averages jsonb;
			favorite_limit numeric; commenter_limit numeric; download_limit numeric;
			rating_limit numeric; view_limit numeric; trend_limit numeric;
			favorite_score numeric; commenter_score numeric; download_score numeric; rating_score numeric;
			long_term numeric; trend_raw numeric; trend numeric; effective_views numeric;
			promotion numeric; quality numeric; new_boost numeric; calculated_heat numeric;
			latest_event_date date; promotion_expires timestamptz; calculated_decay_until timestamptz; calculated_next_decay timestamptz;
		begin
			select route.entity_type,route.internal_id into route_type,route_internal_id
			from public_routes route where route.id=target_route_id;
			if not found or route_type not in ('mod','modpack','plugin','map','resource_pack','shader_pack','datapack','addon','minecraft_server','community_post','skin') then return; end if;
			route_created_at:=coalesce(content_target_created_at(target_route_id),now());
			select threshold.favorite_threshold,threshold.commenter_threshold,threshold.download_threshold,
				threshold.rating_threshold,threshold.view_threshold,threshold.trend_threshold
			into favorite_limit,commenter_limit,download_limit,rating_limit,view_limit,trend_limit
			from content_popularity_thresholds threshold where threshold.entity_type=route_type;

			select coalesce(sum(view_total.views),0) into total_views
			from content_popularity_view_totals view_total where view_total.object_route_id=target_route_id;
			select coalesce(facts.unique_view_count,0),greatest(1,coalesce(facts.page_count,0)),
				coalesce(facts.download_count,0),coalesce(facts.favorite_count,0),coalesce(facts.comment_count,0),
				coalesce(facts.effective_commenter_count,0),coalesce(facts.rating_count,0),coalesce(facts.rating_sum,0)
			into total_unique_views,total_pages,total_downloads,total_favorites,total_comments,total_commenters,total_ratings,total_rating_score
			from content_popularity_lifetime_facts facts where facts.object_route_id=target_route_id;
			if not found then
				total_unique_views:=0; total_pages:=1; total_downloads:=0; total_favorites:=0;
				total_comments:=0; total_commenters:=0; total_ratings:=0; total_rating_score:=0;
			end if;
			if route_type in ('community_post','skin') then
                select coalesce(sum(visible_count),0) into total_comments from comment_target_counts
                where target_type=route_type and target_id=route_internal_id;
                select created_at into route_created_at from public_routes where id=target_route_id;
                if route_type='skin' then
                    select downloads into total_downloads from skin_assets where id=route_internal_id;
                    total_downloads:=coalesce(total_downloads,0);
                end if;
            end if;
            route_average_rating:=case when total_ratings=0 then 0 else total_rating_score::numeric/total_ratings end;
			select coalesce((select global_stats.average_rating from content_rating_global_stats global_stats where global_stats.entity_type=route_type),3.5)
			into global_average;
			bayesian:=case when total_ratings=0 then global_average else
				(route_average_rating*total_ratings+global_average*10)/(total_ratings+10) end;
			select coalesce(jsonb_object_agg(dimension_code,round(score_sum::numeric/rating_count,2)),'{}'::jsonb)
			into averages from content_popularity_rating_dimension_facts
			where object_route_id=target_route_id and rating_count>0;

			favorite_score:=normalized_popularity(total_favorites,favorite_limit);
			commenter_score:=normalized_popularity(total_commenters,commenter_limit);
			download_score:=normalized_popularity(total_downloads,download_limit);
			rating_score:=normalized_popularity(total_ratings,rating_limit);
			long_term:=case when route_type='minecraft_server'
				then 0.50*favorite_score+0.30*commenter_score+0.20*rating_score
				else 0.40*favorite_score+0.25*commenter_score+0.20*download_score+0.15*rating_score end;
			select coalesce(sum((favorite_value+comment_value+rating_value+release_value)*
				power(2::numeric,-(current_date-event_date)::numeric/7)),0),max(event_date) into trend_raw,latest_event_date
			from content_popularity_events_daily where object_route_id=target_route_id and event_date>=current_date-90;
			trend:=least(1,greatest(0,trend_raw)/trend_limit);
			effective_views:=normalized_popularity(total_unique_views,view_limit)/power(greatest(total_pages,1)::numeric,0.3);
			select least(1.5,coalesce(sum(effective_power*power(2::numeric,
				-extract(epoch from (now()-started_at))/(3600.0*half_life_hours))),0)),max(expires_at) into promotion,promotion_expires
			from content_heat_promotions where object_route_id=target_route_id and expires_at>now();
			quality:=0.85+0.15*least(1,greatest(0,(bayesian-1)/4));
			new_boost:=1+0.15*power(2::numeric,-greatest(0,extract(epoch from (now()-route_created_at))/86400.0)/14);
			calculated_heat:=100*(0.45*long_term+0.35*trend+0.10*effective_views+0.10*promotion)*quality*new_boost;
			if route_type in ('community_post','skin') then
                effective_views:=normalized_popularity(total_views,view_limit);
                long_term:=normalized_popularity(total_comments,commenter_limit);
                calculated_heat:=100*(case when route_type='skin' then 0.4*effective_views+0.3*long_term+0.3*download_score
                    else 0.55*effective_views+0.45*long_term end)*new_boost;
            end if;
            calculated_decay_until:=greatest(route_created_at+interval '60 days',(latest_event_date+91)::timestamptz,promotion_expires);
			calculated_next_decay:=case when calculated_decay_until>now() then now()+interval '15 minutes' else null end;

			insert into content_popularity_stats(
				object_route_id,view_count,unique_view_count,page_count,download_count,favorite_count,comment_count,effective_commenter_count,
				rating_count,rating_sum,rating_average,bayesian_rating,dimension_averages,long_term_score,
				trend_score,effective_view_score,promotion_score,quality_modifier,new_project_boost,heat_score,decay_until,next_decay_at,updated_at
			) values(target_route_id,total_views,total_unique_views,total_pages,total_downloads,total_favorites,total_comments,total_commenters,
				total_ratings,total_rating_score,route_average_rating,bayesian,averages,long_term,trend,effective_views,promotion,
				quality,new_boost,greatest(0,calculated_heat),calculated_decay_until,calculated_next_decay,now())
			on conflict(object_route_id) do update set
				view_count=excluded.view_count,unique_view_count=excluded.unique_view_count,page_count=excluded.page_count,
				download_count=excluded.download_count,favorite_count=excluded.favorite_count,comment_count=excluded.comment_count,
				effective_commenter_count=excluded.effective_commenter_count,
				rating_count=excluded.rating_count,rating_sum=excluded.rating_sum,rating_average=excluded.rating_average,
				bayesian_rating=excluded.bayesian_rating,dimension_averages=excluded.dimension_averages,
				long_term_score=excluded.long_term_score,trend_score=excluded.trend_score,
				effective_view_score=excluded.effective_view_score,promotion_score=excluded.promotion_score,
				quality_modifier=excluded.quality_modifier,new_project_boost=excluded.new_project_boost,
				heat_score=excluded.heat_score,decay_until=excluded.decay_until,next_decay_at=excluded.next_decay_at,updated_at=now();
			insert into content_popularity_daily_snapshots(
				object_route_id,metric_date,heat_score,view_count,download_count,favorite_count,comment_count,rating_count,updated_at
			) values(target_route_id,current_date,greatest(0,calculated_heat),total_views,total_downloads,
				total_favorites,total_comments,total_ratings,now())
			on conflict(object_route_id,metric_date) do update set heat_score=excluded.heat_score,
				view_count=excluded.view_count,download_count=excluded.download_count,
				favorite_count=excluded.favorite_count,comment_count=excluded.comment_count,
				rating_count=excluded.rating_count,updated_at=now();
		end;
		$$ language plpgsql`,
		`select enqueue_content_stats_refresh(id,true,true) from public_routes where entity_type in ('skin','community_post') order by id`,
		`create or replace function refresh_comment_heat(changed_comment_id bigint) returns void as $$
		declare
			root_comment_id bigint;
			root_author_id bigint;
			root_created_at timestamptz;
			root_body text;
			root_status text;
			likes integer;
			reply_users integer;
			weighted_replies numeric;
			watches integer;
			activity_count bigint;
			author_created_at timestamptz;
			author_status text;
			author_security_score integer;
			author_level integer;
			user_score numeric;
			quality numeric;
			trust numeric;
			decay numeric;
			calculated_hot numeric;
			latest_reply timestamptz;
		begin
			select coalesce(root_id,id) into root_comment_id from comments where id=changed_comment_id;
			if root_comment_id is null then return; end if;
			select author_id,created_at,body,status into root_author_id,root_created_at,root_body,root_status
			from comments where id=root_comment_id and parent_id is null;
			if not found then return; end if;

			select count(distinct user_id) into likes from comment_reactions
			where comment_id=root_comment_id and reaction='thumbs_up' and user_id<>root_author_id;
			select count(*),coalesce(sum(reply_weight),0),max(last_reply)
			into reply_users,weighted_replies,latest_reply
			from (
				select author_id,max(1.0/greatest(depth,1)) reply_weight,max(created_at) last_reply
				from comments where root_id=root_comment_id and status='published' and author_id<>root_author_id
				group by author_id
			) distinct_repliers;
			select count(distinct user_id) into watches from comment_watches
			where comment_id=root_comment_id and status='active' and user_id<>root_author_id;
			activity_count:=coalesce(recent_author_actions(root_author_id),0);
			select created_at,status,security_score into author_created_at,author_status,author_security_score
			from users where id=root_author_id;
			select coalesce(level,0) into author_level from user_experience where user_id=root_author_id;
			if not found then author_level:=0; end if;

			user_score:=least(1,ln(1+activity_count::numeric)/ln(51::numeric));
			quality:=least(1,ln(1+char_length(root_body)::numeric)/ln(501::numeric));
			trust:=case
				when author_status<>'active' or author_security_score<40 then 0.2
				when author_created_at>now()-interval '30 days' then 0.5
				when activity_count>=20 or author_level>=5 then 1.2
				else 1 end;
			decay:=power(2::numeric,-extract(epoch from (now()-coalesce(latest_reply,root_created_at)))/1209600.0);
			calculated_hot:=case when root_status='published' then round((
				0.30*ln(1+likes::numeric)+
				0.30*ln(1+weighted_replies)+
				0.15*user_score+0.10*quality+
				0.15*ln(1+watches::numeric)
			)*decay*trust,6) else 0 end;

			update comments set like_count=likes,unique_reply_users=reply_users,watch_count=watches,
				quality_score=quality,hot_score=greatest(0,calculated_hot),last_reply_at=latest_reply
			where id=root_comment_id and (like_count,unique_reply_users,watch_count,quality_score,hot_score,last_reply_at)
            is distinct from (likes,reply_users,watches,round(quality,6),greatest(0,calculated_hot),latest_reply);
        end;
		$$ language plpgsql`,
		`create or replace function enqueue_comment_heat_refresh(changed_comment_id bigint) returns void as $$
		declare root_comment_id bigint;
		begin
			select coalesce(root_id,id) into root_comment_id from comments where id=changed_comment_id;
			if root_comment_id is null then return; end if;
			insert into comment_heat_refresh_queue(comment_id,available_at,locked_at,last_error,updated_at)
			values(root_comment_id,now(),null,'',now())
			on conflict(comment_id) do update set available_at=least(comment_heat_refresh_queue.available_at,excluded.available_at),
				status='pending',attempts=case when comment_heat_refresh_queue.status='failed' then 0 else comment_heat_refresh_queue.attempts end,
				locked_at=null,last_error='',updated_at=now() where comment_heat_refresh_queue.status<>'pending' or comment_heat_refresh_queue.available_at>excluded.available_at;
		end;
		$$ language plpgsql`,
		`create view skin_catalog_source(asset_id,public_id,kind,model,display_name,created_at,updated_at,downloads,heat_score,favorite_count,bayesian_rating,rating_count,view_count,comment_count,search_document) as select asset.id,asset.public_id,asset.kind,asset.model,asset.display_name,asset.created_at,asset.updated_at,
				asset.downloads,coalesce(popularity.heat_score,0),coalesce(popularity.favorite_count,0),
				coalesce(popularity.bayesian_rating,0),coalesce(popularity.rating_count,0),
				coalesce(popularity.view_count,0),coalesce(popularity.comment_count,0),
				setweight(to_tsvector('simple',asset.public_id),'A') ||
				setweight(to_tsvector('simple',asset.display_name),'A') ||
				setweight(to_tsvector('simple',asset.description),'B') ||
				setweight(to_tsvector('simple',array_to_string(asset.tags,' ')),'A')
			from skin_assets asset
			left join public_routes route on route.entity_type='skin' and route.internal_id=asset.id
			left join content_popularity_stats popularity on popularity.object_route_id=route.id
			where asset.status='active' and asset.review_status='approved' and asset.visibility='public'`,
		`create or replace function refresh_skin_public_catalog(target_asset_id bigint) returns void as $$
		begin
			insert into skin_public_catalog(
				asset_id,public_id,kind,model,display_name,created_at,updated_at,downloads,
				heat_score,favorite_count,bayesian_rating,rating_count,view_count,comment_count,search_document)
			select * from skin_catalog_source where asset_id=target_asset_id
 on conflict(asset_id) do update set
				public_id=excluded.public_id,kind=excluded.kind,model=excluded.model,
				display_name=excluded.display_name,created_at=excluded.created_at,updated_at=excluded.updated_at,
				downloads=excluded.downloads,heat_score=excluded.heat_score,
				favorite_count=excluded.favorite_count,bayesian_rating=excluded.bayesian_rating,
				rating_count=excluded.rating_count,view_count=excluded.view_count,
				comment_count=excluded.comment_count,search_document=excluded.search_document;
			if not found then
				delete from skin_public_catalog where asset_id=target_asset_id;
			end if;
		end;
		$$ language plpgsql`,
		`create or replace function rebuild_skin_public_catalog() returns void as $$
		begin
			truncate skin_public_catalog;
			insert into skin_public_catalog(
				asset_id,public_id,kind,model,display_name,created_at,updated_at,downloads,
				heat_score,favorite_count,bayesian_rating,rating_count,view_count,comment_count,search_document)
			select * from skin_catalog_source;
		end;
		$$ language plpgsql`,
		`create or replace function refresh_community_post_catalog_from_post() returns trigger language plpgsql as $$
 begin
 if tg_op='INSERT' then return null;end if;
 if tg_op='DELETE' or new.status<>'active' then delete from community_post_catalog where id=old.id;return null;end if;
 if old.status<>'active' or (old.title,old.body_markdown) is distinct from (new.title,new.body_markdown) then
    perform refresh_community_post_catalog(new.id);
 else
    update community_post_catalog set public_id=new.public_id,kind=new.kind,category=new.category,author_id=new.author_id,
    source_locale=new.source_locale,minecraft_versions=new.minecraft_versions,mod_version_min=new.mod_version_min,
    mod_version_max=new.mod_version_max,severity=new.severity,has_fix=new.has_fix,issue_url=new.issue_url,
    cover_file_id=new.cover_file_id,resolution_status=new.resolution_status,accepted_comment_id=new.accepted_comment_id,
    resolved_at=new.resolved_at,review_status=new.review_status,created_at=new.created_at,updated_at=new.updated_at,
    published_at=coalesce(new.published_at,new.created_at) where id=new.id;
 end if; return null;
 end $$`,
		`create or replace function refresh_community_post_catalog_from_popularity() returns trigger language plpgsql as $$
 begin
 update community_post_catalog p set heat_score=coalesce(new.heat_score,0),view_count=coalesce(new.view_count,0),comment_count=coalesce(new.comment_count,0)
 from public_routes r where r.id=coalesce(new.object_route_id,old.object_route_id) and r.entity_type='community_post' and r.internal_id=p.id
 and (p.heat_score,p.view_count,p.comment_count) is distinct from (coalesce(new.heat_score,0),coalesce(new.view_count,0),coalesce(new.comment_count,0));
 return null;end $$`,
		`create or replace function refresh_admin_project_catalog(target_route_id bigint) returns void as $$
		begin
			insert into admin_project_catalog(
				object_route_id,public_id,entity_type,name,canonical_path,review_status,
				view_count,edit_count,heat_score,rating_average,favorite_count,comment_count,
				download_count,created_at,updated_at,last_edited_at
			)
			select project.object_route_id,project.public_id,project.entity_type,project.name,
				project.canonical_path,project.review_status,coalesce(metrics.total_view_count,0),
				coalesce(metrics.edit_count,0),coalesce(popularity.heat_score,0),
				coalesce(popularity.rating_average,0),coalesce(popularity.favorite_count,0),
				coalesce(popularity.comment_count,0),coalesce(popularity.download_count,0),
				project.created_at,project.updated_at,metrics.last_edited_at
			from top_level_project_catalog project
			left join content_route_metrics metrics on metrics.object_route_id=project.object_route_id
			left join content_popularity_stats popularity on popularity.object_route_id=project.object_route_id
			where project.object_route_id=target_route_id
			on conflict(object_route_id) do update set
				public_id=excluded.public_id,entity_type=excluded.entity_type,name=excluded.name,
				canonical_path=excluded.canonical_path,review_status=excluded.review_status,
				view_count=excluded.view_count,edit_count=excluded.edit_count,
				heat_score=excluded.heat_score,rating_average=excluded.rating_average,
				favorite_count=excluded.favorite_count,comment_count=excluded.comment_count,
				download_count=excluded.download_count,created_at=excluded.created_at,
				updated_at=excluded.updated_at,last_edited_at=excluded.last_edited_at
 where (admin_project_catalog.public_id,admin_project_catalog.entity_type,admin_project_catalog.name,admin_project_catalog.canonical_path,admin_project_catalog.review_status,admin_project_catalog.view_count,admin_project_catalog.edit_count,admin_project_catalog.heat_score,admin_project_catalog.rating_average,admin_project_catalog.favorite_count,admin_project_catalog.comment_count,admin_project_catalog.download_count,admin_project_catalog.created_at,admin_project_catalog.updated_at,admin_project_catalog.last_edited_at) is distinct from (excluded.public_id,excluded.entity_type,excluded.name,excluded.canonical_path,excluded.review_status,excluded.view_count,excluded.edit_count,excluded.heat_score,excluded.rating_average,excluded.favorite_count,excluded.comment_count,excluded.download_count,excluded.created_at,excluded.updated_at,excluded.last_edited_at);
			if not found and not exists(select from top_level_project_catalog where object_route_id=target_route_id) then
				delete from admin_project_catalog where object_route_id=target_route_id;
			end if;
		end;
		$$ language plpgsql`,
		`create or replace function refresh_admin_project_catalog_from_route() returns trigger as $$
		begin
			if new.entity_type in ('mod','modpack','plugin','map','datapack','shader_pack','resource_pack','addon','minecraft_server') then perform refresh_admin_project_catalog(new.id);
 elsif tg_op='UPDATE' and old.entity_type in ('mod','modpack','plugin','map','datapack','shader_pack','resource_pack','addon','minecraft_server') then delete from admin_project_catalog where object_route_id=old.id;end if;
			return new;
		end;
		$$ language plpgsql`,
		`create or replace function refresh_admin_project_catalog_from_stats() returns trigger as $$
		begin
			perform refresh_admin_project_catalog(id) from public_routes where id=new.object_route_id and entity_type in ('mod','modpack','plugin','map','datapack','shader_pack','resource_pack','addon','minecraft_server');
			return new;
		end;
		$$ language plpgsql`,
	}
}

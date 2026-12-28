-- Keep one canonical option per audience and key. Zero denotes public.
-- Pending/rejected projects contribute exclusively to their submitter.
create view parent_facet_source as
with candidates as (
 select ref.id ref_id,project.project_type,
 case when project.review_status='approved' then 0 else project.submitted_by end audience,
 ref.target_id is not null resolved,
 ref.target_type||':'||coalesce(nullif(m.slug,''),nullif(p.slug,''),nullif(s.slug,''),ref.raw_identifier) identity,
 left(coalesce(nullif(btrim(m.primary_name),''),nullif(btrim(p.primary_name),''),nullif(btrim(s.primary_name),''),
 nullif(btrim(ref.raw_identifier),''),ref.target_type),160) facet_label
 from simple_project_parent_refs ref join simple_projects project on project.id=ref.project_id
 left join mods m on ref.target_type='mod' and m.id=ref.target_id and m.review_status='approved'
 left join modpacks p on ref.target_type='modpack' and p.id=ref.target_id and p.review_status='approved'
 left join simple_projects s on s.project_type=ref.target_type and s.id=ref.target_id and s.review_status='approved'
 where (project.review_status='approved' or project.submitted_by is not null)
 and (ref.target_id is null or coalesce(m.id,p.id,s.id) is not null))
select ref_id,project_type,audience,resolved,case when octet_length(identity)<=80 and strpos(identity,',')=0
 then identity else 'ref:'||encode(sha256(convert_to(identity,'UTF8')),'hex') end facet_key,facet_label from candidates;
create table parent_facet_entries(ref_id bigint primary key,project_type text not null,audience bigint not null,
 resolved boolean not null,facet_key text not null,facet_label text not null);
create index parent_members on parent_facet_entries(project_type,audience,facet_key,resolved desc,facet_label);
create table parent_facet_options(project_type text not null,audience bigint not null,facet_key text not null,
 resolved boolean not null,facet_label text not null,ref_count bigint not null,primary key(project_type,audience,facet_key));
create index parent_option_page on parent_facet_options(project_type,audience,lower(facet_label),facet_key);
insert into parent_facet_entries select * from parent_facet_source;
insert into parent_facet_options select project_type,audience,facet_key,bool_or(resolved),
 coalesce(min(facet_label) filter(where resolved),min(facet_label)),count(*) from parent_facet_entries group by 1,2,3;

create function sync_parent_entries() returns trigger language plpgsql as $$
declare keys bigint[]; k record; parent_kind text;
begin
 if tg_table_name='simple_project_parent_refs' then
 keys:=array[coalesce(new.id,old.id)];
 else
 parent_kind:=tg_argv[0];
 if parent_kind='simple' then parent_kind:=new.project_type;end if;
 select array_agg(id order by id) into keys from simple_project_parent_refs where
 (target_type=parent_kind and target_id=new.id) or (tg_argv[0]='simple' and project_id=new.id);
 end if;
 if keys is null then return null;end if;
 perform pg_advisory_xact_lock(hashtextextended('facet-ref/'||v,0)) from unnest(keys) v order by v;
 for k in
 with removed as (delete from parent_facet_entries where ref_id=any(keys) returning project_type,audience,facet_key),
 added as (insert into parent_facet_entries select * from parent_facet_source where ref_id=any(keys) and (select count(*) from removed)>=0
 returning project_type,audience,facet_key)
 select * from removed union select * from added order by 1,2,3 loop
 perform pg_advisory_xact_lock(hashtextextended('facet/'||k.project_type||'/'||k.audience||'/'||k.facet_key,0));
 insert into parent_facet_options select project_type,audience,facet_key,bool_or(resolved),
 coalesce(min(facet_label) filter(where resolved),min(facet_label)),count(*) from parent_facet_entries
 where (project_type,audience,facet_key)=(k.project_type,k.audience,k.facet_key) group by 1,2,3
 on conflict(project_type,audience,facet_key) do update set facet_label=excluded.facet_label,resolved=excluded.resolved,ref_count=excluded.ref_count;
 if not found then delete from parent_facet_options where (project_type,audience,facet_key)=(k.project_type,k.audience,k.facet_key);end if;
 end loop;
 return null;
end $$;
create trigger parent_facet_reference after insert or update of project_id,target_type,target_id,raw_identifier or delete on simple_project_parent_refs
 for each row execute function sync_parent_entries();
create trigger parent_facet_mod after update of slug,primary_name,review_status on mods for each row execute function sync_parent_entries('mod');
create trigger parent_facet_modpack after update of slug,primary_name,review_status on modpacks for each row execute function sync_parent_entries('modpack');
create trigger parent_facet_simple after update of slug,primary_name,review_status,submitted_by on simple_projects for each row execute function sync_parent_entries('simple');

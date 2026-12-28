package httpapi

import (
	"context"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5/pgconn"
	"net/http"

	"github.com/jackc/pgx/v5"
)

var errProjectBindingChanged = errors.New("project reference or image is no longer available")

type memberConflict int64

func (m memberConflict) Error() string {
	return fmt.Sprintf("mods[%d]: %s", m, errProjectBindingChanged)
}
func (m memberConflict) Unwrap() error { return errProjectBindingChanged }

func writeProjectBindingConflict(w http.ResponseWriter, err error) bool {
	if writeCreatorChoice(w, err) {
		return true
	}
	var duplicates duplicateMembers
	if errors.As(err, &duplicates) {
		writeAPIError(w, 409, "DUPLICATE_MODPACK_MEMBERS", duplicates.Error(), 0, map[string]any{"positions": []int64(duplicates)})
		return true
	}
	var member memberConflict
	if errors.As(err, &member) {
		writeAPIError(w, http.StatusConflict, "PROJECT_BINDING_CHANGED", member.Error(), 0, map[string]string{"field": fmt.Sprintf("mods[%d]", member)})
		return true
	}
	if errors.Is(err, errProjectBindingChanged) || errors.Is(err, errModpackSiteIDTaken) || errors.Is(err, errModSiteIDTaken) || isUniqueViolation(err) {
		writeAPIError(w, 409, "PROJECT_BINDING_CHANGED", "project address, image or reference changed, refresh and confirm", 0, nil)
		return true
	}
	return false
}

// An explicit selection must exist. Provider and namespace evidence may fill
// in a missing selection, but every positive match must agree, even on replay.
const memberResolution = `, hits as (
 select r.pos,m.id,1 priority from refs r join mods m on m.project_code=r.code
 where r.code<>'' and m.review_status='approved'
 union all
 select r.pos,m.id,2 from refs r join mods m on m.modrinth_project_id=r.project
 where r.provider='modrinth' and m.modrinth_project_id<>'' and m.review_status='approved'
 union all
 select r.pos,m.id,2 from refs r join mods m on m.curseforge_project_id=r.project
 where r.provider='curseforge' and m.curseforge_project_id<>'' and m.review_status='approved'
 union all
 select r.pos,m.id,3 from refs r join mod_identifiers i on lower(i.identifier)=lower(r.identifier)
 join mods m on m.id=i.mod_id where r.identifier<>'' and m.review_status='approved'
), matches as (
 select pos,min(id) first_id,max(id) last_id,min(priority) best from hits group by pos
), resolved_members as (
 select r.*,case when h.first_id=h.last_id then h.first_id end target,
 (r.code<>'' and h.best is distinct from 1 or h.first_id is distinct from h.last_id) conflict
 from refs r left join matches h using(pos)
) `

const proposedMembers = `with refs as materialized (
 select ord-1 pos,coalesce(v->>'modPublicId','') code,v->>'provider' provider,
 coalesce(v->>'providerProjectId','') project,coalesce(v->>'providerVersionId','') version_id,
 coalesce(v->>'identifier','') identifier,coalesce(v->>'fileName','') filename,
 coalesce(v->>'modName','') mod_name,(v->>'clientRequired')::boolean client,(v->>'serverRequired')::boolean server
 from jsonb_array_elements(coalesce(nullif($1::jsonb,'null'),'[]')) with ordinality a(v,ord)
)` + memberResolution + `, checked_members as materialized (
 select *, count(*) over(partition by provider,project,version_id,filename,identifier,coalesce(target,0))>1 duplicate from resolved_members
 )`

const storedMemberRefs = `select e.id pos,'' code,e.provider,e.provider_project_id project,e.identifier from modpack_mods e where e.mod_id is null `

const modpackMemberDetails = `with refs as materialized (` + storedMemberRefs + `and e.modpack_id=any($1))` + memberResolution + `
select entry.modpack_id,coalesce(resolved.project_code,''),coalesce(resolved.slug,''),
 coalesce(resolved.primary_name,nullif(entry.mod_name,''),nullif(entry.identifier,''),
 case when entry.provider_project_id<>'' then entry.provider||':'||entry.provider_project_id end,entry.file_name),coalesce(resolved.icon_url,''),
 entry.provider,entry.provider_project_id,entry.provider_version_id,entry.identifier,entry.file_name,
 entry.client_required,entry.server_required,resolved.id is not null
 from modpack_mods entry left join resolved_members pending on pending.pos=entry.id
 left join mods resolved on resolved.id=coalesce(entry.mod_id,pending.target) and resolved.review_status='approved'
 where entry.modpack_id=any($1) order by entry.modpack_id,entry.display_order,entry.id`

func syncModpackMembers(ctx context.Context, tx pgx.Tx, packID int64, members []modpackModPayload) error {
	if err := validateMemberTargets(ctx, tx, members); err != nil {
		return err
	}
	// MERGE is scoped to one locked parent. Preserve member IDs and the associated
	// unresolved history for unchanged entries. Recheck evidence in this snapshot.
	var invalid bool
	err := tx.QueryRow(ctx, proposedMembers+`, removed as (
 delete from modpack_mods m where m.modpack_id=$2 and not exists(
 select from resolved_members r where m.provider=r.provider and m.provider_project_id=r.project
 and m.provider_version_id=r.version_id and m.file_name=r.filename and m.identifier=r.identifier
 and coalesce(m.mod_id,0)=coalesce(r.target,0))
 ), changed as (
 merge into modpack_mods m using (select * from checked_members where not duplicate) r
 on m.modpack_id=$2 and m.provider=r.provider and m.provider_project_id=r.project
 and m.provider_version_id=r.version_id and m.file_name=r.filename and m.identifier=r.identifier
 and coalesce(m.mod_id,0)=coalesce(r.target,0)
 when matched and (m.mod_name,m.display_order,m.client_required,m.server_required) is distinct from
 (r.mod_name,r.pos,r.client,r.server) then update set mod_name=r.mod_name,display_order=r.pos,client_required=r.client,server_required=r.server
 when not matched by target and not r.conflict then insert(modpack_id,mod_id,provider,provider_project_id,provider_version_id,identifier,
 mod_name,file_name,client_required,server_required,display_order)
 values($2,r.target,r.provider,r.project,r.version_id,r.identifier,r.mod_name,r.filename,r.client,r.server,r.pos)
 returning m.id
 ) select exists(select from checked_members where conflict or duplicate)`, members, packID).Scan(&invalid)
	if err != nil {
		return err
	}
	if invalid {
		return errProjectBindingChanged
	}
	_, err = tx.Exec(ctx, `insert into unresolved_references(source_type,source_id,field_path,reference_type,raw_identifier,normalized_identifier,metadata)
 select 'modpack_mod',id,'mods','mod',raw,lower(raw),jsonb_build_object('provider',provider,'projectId',provider_project_id,
 'versionId',provider_version_id,'fileName',file_name,'modpackId',modpack_id) from (
 select *,coalesce(nullif(identifier,''),provider||':'||provider_project_id) raw from modpack_mods
 where modpack_id=$1 and mod_id is null) e
 where not exists(select from unresolved_references u where u.source_type='modpack_mod' and u.source_id=e.id and u.field_path='mods' and u.reference_type='mod' and u.normalized_identifier=lower(e.raw))
 on conflict do nothing`, packID)
	return err
}

func attachPendingMembers(ctx context.Context, tx pgx.Tx, modID int64) error {
	_, err := tx.Exec(ctx, `with refs as materialized (`+storedMemberRefs+`
 and exists(select from unresolved_references u where u.source_type='modpack_mod' and u.source_id=e.id and u.status='pending' and u.reference_type='mod')
 and exists(select from mods m where m.id=$1 and (
 e.provider='modrinth' and e.provider_project_id<>'' and m.modrinth_project_id=e.provider_project_id or
 e.provider='curseforge' and e.provider_project_id<>'' and m.curseforge_project_id=e.provider_project_id or
 exists(select from mod_identifiers i where i.mod_id=m.id and lower(i.identifier)=lower(e.identifier))))
 order by e.id for update of e)`+memberResolution+`, attached as (
 update modpack_mods m set mod_id=$1 from resolved_members r
 where r.pos=m.id and r.target=$1 and not r.conflict and m.mod_id is null returning m.id)
 update unresolved_references u set status='resolved',resolved_type='mod',resolved_id=$1,resolved_at=now(),updated_at=now()
 from attached where u.source_type='modpack_mod' and u.source_id=attached.id and u.status='pending' and u.reference_type='mod'`, modID)
	return err
}

func validateMemberTargets(ctx context.Context, tx pgx.Tx, members []modpackModPayload) error {
	// Return conflicts before touching any rows. Lock matched targets in stable order.
	if members == nil {
		members = []modpackModPayload{}
	}
	var conflicts, duplicates []int64
	err := tx.QueryRow(ctx, proposedMembers+`, targets as materialized (
   select id from mods where id in (select target from resolved_members) and review_status='approved' order by id for share
 ) select array(select pos from resolved_members r where conflict or (target is not null and not exists(select from targets t where t.id=r.target)) order by pos),array(select pos from checked_members where duplicate order by pos)`, members).Scan(&conflicts, &duplicates)
	if err != nil {
		return err
	}
	if len(duplicates) > 0 {
		return duplicateMembers(duplicates)
	}
	if len(conflicts) > 0 {
		return memberConflict(conflicts[0])
	}
	return nil
}

type duplicateMembers []int64

func (d duplicateMembers) Error() string {
	return "multiple modpack entries resolve to the same member"
}
func (d duplicateMembers) Unwrap() error { return errProjectBindingChanged }
func uniqueConstraint(err error, name string) bool {
	var e *pgconn.PgError
	return errors.As(err, &e) && e.Code == "23505" && e.ConstraintName == name
}
func writeModpackStorageFailure(w http.ResponseWriter, err error, base bool) {
	if base && errors.Is(err, pgx.ErrNoRows) || !base && uniqueConstraint(err, "modpacks_slug_key") {
		writeAPIError(w, 409, "MODPACK_CONFLICT", "modpack address or revision changed", 0, nil)
		return
	}
	logCatalogEditorReadFailure("modpack storage", err)
	writeAPIError(w, 503, "MODPACK_STORAGE_UNAVAILABLE", "modpack storage temporarily unavailable", 0, nil)
}

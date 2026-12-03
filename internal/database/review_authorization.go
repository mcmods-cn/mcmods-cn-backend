package database

import (
	"fmt"
	"strings"
)

// ReviewAuthorizationStatements is shared by fresh installations and the
// upgrade from generation 172. Every new constraint/index has a stable name.
func ReviewAuthorizationStatements() []string {
	statements := []string{
		`create table if not exists economy_operation_receipts(
			id bigserial primary key,
			user_id bigint not null references users(id) on delete cascade,
			operation_key text not null check(octet_length(operation_key) between 1 and 128),
			intent jsonb not null,response jsonb,
			unique(user_id,operation_key)
		)`,
		`alter table anti_abuse_restrictions add column if not exists decision_source text`,
		`create unique index if not exists idx_anti_abuse_restrictions_decision on anti_abuse_restrictions(decision_source)`,
		`insert into oss_rehome_jobs(mod_id)
			select distinct m.id from mods m join oss_files f on f.category='project/mods/'||m.project_code||'/files/text/'||m.project_code||'/gallery'
			join oss_upload_byte_bindings b on b.file_id=f.id and b.status='committed' and b.stored_object_key<>f.object_key
			where f.status='active'
			on conflict(mod_id) do update set generation=oss_rehome_jobs.generation+1,status='queued',attempts=0,
				next_attempt_at=now(),locked_by='',lease_expires_at=null,claimed_generation=null,completed_at=null,dead_at=null,
				last_error='',failure_class='',updated_at=now()
			where oss_rehome_jobs.status in ('completed','dead')`,
		`create or replace function bump_project_acl_once() returns void as $$
		begin
			if current_setting('mcmods.project_acl_runtime_bumped',true)='1' then return; end if;
			perform set_config('mcmods.project_acl_runtime_bumped','1',true);
			perform bump_runtime_version('project_acl');
		end;
		$$ language plpgsql`,
		`create or replace function bump_project_acl_runtime_version() returns trigger as $$
		begin perform bump_project_acl_once(); return null; end;
		$$ language plpgsql`,
		`create or replace function lock_project_access_dependency() returns trigger as $$
		begin
			if tg_table_name='project_editor_assignments' then
				perform id from public_routes where id=new.target_route_id for key share;
			elsif tg_table_name='creator_claims' then
				perform id from creators where id=new.creator_id for share;
			elsif tg_table_name='creator_team_members' then
				perform id from creators where id in (new.team_id,new.member_creator_id) order by id for share;
			else
				perform id from creators where id=new.creator_id for share;
				perform id from public_routes where entity_type=new.subject_type and internal_id=new.subject_id for key share;
			end if;
			return new;
		end;
		$$ language plpgsql`,
		`create or replace trigger trg_project_editor_visibility_lock before insert or update of target_route_id,status on project_editor_assignments
			for each row when(new.status='active') execute function lock_project_access_dependency()`,
		`create or replace trigger trg_creator_claim_visibility_lock before insert or update of creator_id,user_id,status on creator_claims
			for each row when(new.status='approved') execute function lock_project_access_dependency()`,
		`create or replace trigger trg_creator_member_visibility_lock before insert or update of team_id,member_creator_id,status on creator_team_members
			for each row when(new.status='approved') execute function lock_project_access_dependency()`,
		`create or replace trigger trg_creator_binding_visibility_lock before insert or update of subject_type,subject_id,creator_id,status,permission_granting on content_creator_bindings
			for each row when(new.status='approved' and new.permission_granting) execute function lock_project_access_dependency()`,
		`create or replace function invalidate_visibility_project_acl() returns trigger as $$
		declare route_id bigint; kind text:=tg_argv[0]; target_id bigint:=old.id;
		begin
			if tg_table_name='creators' then
				if exists(select 1 from creator_claims where creator_id=old.id and status='approved')
					or exists(select 1 from content_creator_bindings where creator_id=old.id and status='approved' and permission_granting)
					or exists(select 1 from creator_team_members where (team_id=old.id or member_creator_id=old.id) and status='approved') then
					perform bump_project_acl_once();
				end if;
				return null;
			elsif tg_table_name='public_routes' then
				route_id:=old.id; kind:=old.entity_type; target_id:=old.internal_id;
			else
				if tg_table_name='simple_projects' then kind:=old.project_type; end if;
				select id into route_id from public_routes where entity_type=kind and internal_id=target_id for update;
			end if;
			if exists(select 1 from project_editor_assignments where target_route_id=route_id and status='active')
				or exists(select 1 from content_creator_bindings where subject_type=kind and subject_id=target_id and status='approved' and permission_granting) then
				perform bump_project_acl_once();
			end if;
			return null;
		end;
		$$ language plpgsql`,
		`create or replace trigger trg_creator_visibility_project_acl after update of kind,review_status on creators
		for each row when ((old.review_status='approved') is distinct from (new.review_status='approved') or old.kind<>new.kind)
		execute function invalidate_visibility_project_acl('')`,
		`create or replace trigger trg_route_identity_project_acl after update of public_id,entity_type,internal_id on public_routes
		for each row when (old.public_id is distinct from new.public_id or old.entity_type is distinct from new.entity_type or old.internal_id is distinct from new.internal_id)
		execute function invalidate_visibility_project_acl('')`,
	}
	for _, target := range []struct{ table, kind, columns, visible string }{
		{"mods", "mod", "review_status", "r.review_status='approved'"},
		{"modpacks", "modpack", "review_status", "r.review_status='approved'"},
		{"simple_projects", "", "review_status", "r.review_status='approved'"},
		{"minecraft_servers", "minecraft_server", "review_status", "r.review_status='approved'"},
		{"blueprints", "blueprint", "status,review_status", "r.status in ('ready','partial') and r.review_status in ('not_required','approved')"},
		{"skin_assets", "skin", "visibility,review_status,status", "r.status='active' and r.visibility='public' and r.review_status='approved'"},
		{"community_posts", "community_post", "status,review_status", "r.status='active' and r.review_status='approved'"},
	} {
		oldVisible := strings.ReplaceAll(target.visible, "r.", "old.")
		newVisible := strings.ReplaceAll(target.visible, "r.", "new.")
		statements = append(statements, fmt.Sprintf(`create or replace trigger trg_visibility_project_acl after update of %s on %s
		for each row when ((%s) is distinct from (%s)) execute function invalidate_visibility_project_acl('%s')`, target.columns, target.table, oldVisible, newVisible, target.kind))
	}

	return append(statements, deletedBountyRefundStatements()...)
}

// The wallet ceiling can leave part of a deleted post's escrow outstanding.
// A wallet lock serializes registration, partial payments and ordinary debits.
func deletedBountyRefundStatements() []string {
	return []string{
		`create table if not exists community_bounty_refund_claims (
			post_id bigint primary key references community_post_bounties(post_id) on delete restrict,
			user_id bigint not null references users(id) on delete cascade,
			currency_id bigint not null references currencies(id) on delete restrict,
			remaining bigint not null check(remaining between 1 and 1000000000000)
		)`,
		`create index if not exists idx_community_bounty_refund_wallet on community_bounty_refund_claims(user_id,currency_id,post_id)`,
		`create or replace function settle_deleted_bounty_refunds(p_user bigint,p_currency bigint) returns bigint as $$
		declare wallet_balance bigint; claim record; payment bigint;
		begin
			select balance into strict wallet_balance from user_currency_balances where user_id=p_user and currency_id=p_currency for update;
			if wallet_balance>=100000000000000 then return wallet_balance; end if;
			for claim in select c.post_id,c.remaining,p.public_id from community_bounty_refund_claims c join community_posts p on p.id=c.post_id
				where c.user_id=p_user and c.currency_id=p_currency order by c.post_id for update of c
			loop
				payment:=least(claim.remaining,100000000000000-wallet_balance);
				wallet_balance:=wallet_balance+payment;
				update user_currency_balances set balance=wallet_balance,updated_at=now() where user_id=p_user and currency_id=p_currency;
				insert into currency_transactions(user_id,currency_id,amount_delta,balance_after,transaction_type,reference_type,reference_key,metadata)
				values(p_user,p_currency,payment,wallet_balance,'question_bounty_refund','community_post_bounty',claim.public_id,
					jsonb_build_object('amount',payment,'reason','moderation_hide'));
				if payment=claim.remaining then
					update community_post_bounties set status='refunded',settled_at=now() where post_id=claim.post_id and status='held';
					delete from community_bounty_refund_claims where post_id=claim.post_id;
				else
					update community_bounty_refund_claims set remaining=remaining-payment where post_id=claim.post_id;
				end if;
				exit when wallet_balance=100000000000000;
			end loop;
			return wallet_balance;
		end;
		$$ language plpgsql`,
		`create or replace function register_deleted_bounty_refund(p_post bigint) returns void as $$
		declare owner_id bigint; coin bigint; held bigint;
		begin
			select p.author_id,b.currency_id,b.amount into owner_id,coin,held from community_posts p join community_post_bounties b on b.post_id=p.id
				where p.id=p_post and p.status='deleted' and b.status='held' for update of p;
			if not found then return; end if;
			insert into user_currency_balances(user_id,currency_id,balance) values(owner_id,coin,0) on conflict do nothing;
			perform 1 from user_currency_balances where user_id=owner_id and currency_id=coin for update;
			select amount into held from community_post_bounties where post_id=p_post and currency_id=coin and status='held' for update;
			if not found then return; end if;
			insert into community_bounty_refund_claims(post_id,user_id,currency_id,remaining) values(p_post,owner_id,coin,held)
				on conflict(post_id) do nothing;
			perform settle_deleted_bounty_refunds(owner_id,coin);
		end;
		$$ language plpgsql`,
		`do $$
		declare item record;
		begin
			for item in select p.id from community_posts p join community_post_bounties b on b.post_id=p.id
				where p.status='deleted' and b.status='held' order by p.author_id,b.currency_id,p.id
			loop
				perform register_deleted_bounty_refund(item.id);
			end loop;
		end;
		$$`,
	}
}

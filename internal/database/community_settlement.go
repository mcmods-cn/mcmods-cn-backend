package database

// Earlier generations have frozen DDL fingerprints. Install the current
// settlement protocol with the rest of the current catalog.
func communitySettlementStatements() []string {
	return []string{
		`alter table shop_items drop constraint shop_items_status_check,add check(status in ('active','delisted','disabled'))`,
		`alter table community_post_bounties add column frozen_tax_bps integer not null default 0 check(frozen_tax_bps between 0 and 10000),
 add column frozen_tax bigint not null default 0 check(frozen_tax>=0 and frozen_tax<amount),
 add column frozen_net bigint generated always as (amount-frozen_tax) stored,
 add column hold_number bigint not null default 1 check(hold_number>0),
 add check (frozen_tax=(amount*frozen_tax_bps+9999)/10000)`,
		`create index bounty_held_coin on community_post_bounties(currency_id) where status='held'`,
		`alter table community_bounty_refund_claims add column hold_number bigint not null default 1, add column reason text not null default 'moderation_hide'`,
		`create table currency_reward_claims (
 id bigserial primary key,user_id bigint not null references users(id) on delete cascade,
 currency_id bigint not null references currencies(id) on delete restrict,
 operation_key text not null,transaction_type text not null,reference_type text not null,reference_key text not null,
 counterparty_user_id bigint references users(id) on delete set null,metadata jsonb not null,
 amount bigint not null check(amount between 1 and 100000000000000),
 remaining bigint not null check(remaining between 0 and amount),created_at timestamptz not null default now(),paid_at timestamptz,
 unique(user_id,currency_id,transaction_type,operation_key),check((paid_at is null)=(remaining>0)))`,
		`create index currency_claims_pending on currency_reward_claims(user_id,currency_id,id) where remaining>0`,
		`create index currency_claims_outstanding on currency_reward_claims(currency_id) where remaining>0`,
		`create or replace function settle_deleted_bounty_refunds(p_user bigint,p_currency bigint) returns bigint as $$
		declare wallet_balance bigint; claim record; payment bigint;
		begin
			select balance into strict wallet_balance from user_currency_balances where user_id=p_user and currency_id=p_currency for update;
			if wallet_balance>=100000000000000 then return wallet_balance; end if;
			for claim in select c.post_id,c.remaining,c.reason,c.hold_number,p.public_id from community_bounty_refund_claims c join community_posts p on p.id=c.post_id
				where c.user_id=p_user and c.currency_id=p_currency order by c.post_id for update of c
			loop
				payment:=least(claim.remaining,100000000000000-wallet_balance);
				wallet_balance:=wallet_balance+payment;
				update user_currency_balances set balance=wallet_balance,updated_at=now() where user_id=p_user and currency_id=p_currency;
				insert into currency_transactions(user_id,currency_id,amount_delta,balance_after,transaction_type,reference_type,reference_key,metadata)
				values(p_user,p_currency,payment,wallet_balance,'question_bounty_refund','community_post_bounty',claim.public_id,
					jsonb_build_object('amount',payment,'reason',claim.reason,'holdNumber',claim.hold_number));
				if payment=claim.remaining then
					update community_post_bounties set status='refunded',settled_at=now() where post_id=claim.post_id and status='held';
					delete from community_bounty_refund_claims where post_id=claim.post_id;
				else
					update community_bounty_refund_claims set remaining=remaining-payment where post_id=claim.post_id;
				end if;
				exit when wallet_balance=100000000000000;
			end loop;
 if wallet_balance<100000000000000 then
 for claim in select * from currency_reward_claims where user_id=p_user and currency_id=p_currency and remaining>0 order by id for update
 loop
 payment:=least(claim.remaining,100000000000000-wallet_balance);
 wallet_balance:=wallet_balance+payment;
 insert into currency_transactions(user_id,currency_id,amount_delta,balance_after,transaction_type,counterparty_user_id,reference_type,reference_key,metadata)
 values(p_user,p_currency,payment,wallet_balance,claim.transaction_type,claim.counterparty_user_id,claim.reference_type,claim.reference_key,
 claim.metadata||jsonb_build_object('claimId',claim.id,'remaining',claim.remaining-payment));
 update currency_reward_claims set remaining=remaining-payment,paid_at=case when remaining=payment then now() end where id=claim.id;
 exit when wallet_balance=100000000000000;
 end loop;
 update user_currency_balances set balance=wallet_balance,updated_at=now() where user_id=p_user and currency_id=p_currency and balance<>wallet_balance;
 end if;
 return wallet_balance;
		end;
		$$ language plpgsql`,
		`create function credit_currency_reward(p_user bigint,p_coin bigint,p_amount bigint,p_kind text,p_ref text,p_key text,p_operation text,p_other bigint,p_metadata jsonb)
 returns void as $$
 begin
 insert into user_currency_balances(user_id,currency_id,balance) values(p_user,p_coin,0) on conflict do nothing;
 perform 1 from user_currency_balances where user_id=p_user and currency_id=p_coin for update;
 insert into currency_reward_claims(user_id,currency_id,amount,remaining,transaction_type,reference_type,reference_key,operation_key,counterparty_user_id,metadata)
 values(p_user,p_coin,p_amount,p_amount,p_kind,p_ref,p_key,p_operation,p_other,p_metadata)
 on conflict(user_id,currency_id,transaction_type,operation_key) do nothing;
 perform settle_deleted_bounty_refunds(p_user,p_coin);
 end;
 $$ language plpgsql`,
		`alter table economy_operation_receipts add column completed_at timestamptz,add column operation_type text,
 add column intent_digest bytea,add column archived_at timestamptz,
 alter column intent drop not null,add constraint receipt_archive_complete check(archived_at is null or
 (completed_at is not null and intent_digest is not null and response is null and intent is null))`,
		`create index economy_receipt_completion on economy_operation_receipts(completed_at) where archived_at is null`,
		`create index currency_wallet_page on currency_transactions(user_id,id desc)`,
		`create index experience_wallet_page on experience_transactions(user_id,id desc)`,
		`alter table content_download_counters add column reward_baselines jsonb not null default '{}'`,
		`create sequence download_rule_version`,
		`alter table community_post_translations drop constraint community_post_translations_pkey,
 add column glossary_hash text not null default '',add primary key(post_id,locale,source_revision_id,glossary_hash),
 add unique(ai_task_id)`,
		`create table translation_subscriptions(task_id bigint not null references ai_tasks(id) on delete cascade,
 user_id bigint not null references users(id) on delete cascade,created_at timestamptz not null default now(),primary key(task_id,user_id))`,
		`alter table direct_messages add column client_key text check(octet_length(client_key) between 1 and 128),
 add unique(conversation_id,sender_id,client_key)`,
		`create table request_receipts (
 actor_id bigint not null,action text not null,operation_key text not null check(octet_length(operation_key) between 1 and 128),
 intent_digest bytea not null,result jsonb,completed_at timestamptz,
 primary key(actor_id,action,operation_key))`,
		`create index activity_events_page on user_activity_events(occurred_at desc,id desc)`,
		`alter table task_definitions add column archived_at timestamptz,add column previous_id bigint references task_definitions(id) on delete restrict,
 add check(archived_at is null or status='disabled'),drop constraint task_definitions_code_key`,
		`create unique index task_current_code on task_definitions(code) where archived_at is null`,
		`create table pending_experience_rewards(user_id bigint not null references users(id) on delete cascade,
 reference_key text not null,amount bigint not null check(amount>0),created_at timestamptz not null default now(),primary key(user_id,reference_key))`,
	}
}

package httpapi

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/database"
)

func TestBoundedRetentionAndDueProbesIntegration(t *testing.T) {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		t.Skip("requires provisioned test schema")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cfg := config.Load()
	f, err := database.NewIsolatedTestSchema(ctx, cfg.DB.ConnString(), 4)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := f.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	db := f.Pool
	s := &Server{db: db, cfg: cfg}
	exec := func(q string) {
		t.Helper()
		if _, e := db.Exec(ctx, q); e != nil {
			t.Fatal(e)
		}
	}
	check := func(q string) {
		t.Helper()
		var ok bool
		if e := db.QueryRow(ctx, q).Scan(&ok); e != nil || !ok {
			t.Fatal(q, e)
		}
	}
	exec(`insert into users(id,username,email,password_hash)values(901,'retention','r@example.test','test');
 insert into email_verification_codes(email,purpose,expires_at,code_hash,consumed_at)
 values('a','x',now()-interval '1 year','x',now()),('b','x',now()+interval '1 hour','x',null),('c','x',now()-interval '1 year','x',null);
 insert into auth_sessions(session_hash,user_id,auth_version,expires_at)
 values(sha256('old'),901,1,now()-interval '60 days'),(sha256('recent'),901,1,now()-interval '1 day');
 insert into anti_abuse_content_fingerprints(action,exact_hash,simhash,created_at)
 select 'test','test',i,now()-interval '2 years' from generate_series(1,2050)i;
 insert into nats_outbox(event_id,aggregate_type,aggregate_id,subject,status,payload,trace_id,published_at,consumed_at)
 select item,'user','901','notifications','published','{"id":901}','trace',now()-interval '32 days',case when item<>'pending' then now()-interval '31 days' end
 from unnest(array['settled','smtp','dead','pending']) item;
 insert into nats_outbox(event_id,event_type,aggregate_type,aggregate_id,subject,status,payload,published_at,consumed_at)
 values ('missing-smtp','notification.direct_message_email.requested','direct_message','901','notifications','published','{}',now()-interval '32 days',now()-interval '31 days');
 insert into processed_events(consumer,event_id,event_type)values('notification.email','smtp','reconcile_required');
 insert into dead_letter_events(event_id,operation_id,event_type,subject,payload,failure_stage)values('dead','dead','error','notifications','{}','worker');
 insert into oss_user_quota_usage(user_id,reserved_source_bytes,reserved_stored_bytes) values(901,8,7);
 insert into oss_user_daily_quota_usage(user_id,usage_date,reserved_source_bytes,reserved_stored_bytes) values(901,current_date-1,8,7);
 insert into oss_user_upload_quota_reservations(user_id,object_key,usage_date,source_bytes,stored_bytes,created_at,expires_at)
 values(901,'expired',current_date-1,8,7,now()-interval '2 days',now()-interval '1 hour');
 insert into oss_multipart_sessions(bucket,endpoint,region,object_key,upload_id,original_name,content_type,size_bytes,sha256,category,source,status,expires_at,updated_at)
 select 'bucket','endpoint','region',k,k,'private','type',7,repeat('a',64),'file','client',k,now()-interval '40 days',now()-interval '40 days' from unnest(array['completed','active','dead']) k;
 insert into content_popularity_events_daily(object_route_id,event_date) select id,current_date-130 from public_routes where entity_type='user' and internal_id=901`)
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `select id from anti_abuse_content_fingerprints order by id limit 1 for update`); err != nil {
		t.Fatal(err)
	}
	if err = s.retentionPass(ctx); err != nil {
		t.Fatal(err)
	}
	check(`select removed=2049 and oldest_expired is not null from retention_runs where category='anti_abuse_content_fingerprints'`)
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err = s.retentionPass(ctx); err != nil {
		t.Fatal(err)
	}
	check(`select not exists(table anti_abuse_content_fingerprints) and (select count(*) from auth_sessions)=1 and (select count(*) from email_verification_codes)=2`)
	check(`select count(*)=1 and bool_and(a.event_id='settled' and a.trace_id='trace' and a.payload='{"id":901}' and o.payload='null') from outbox_archive a join nats_outbox o using(event_id)`)
	check(`select count(*)=4 from nats_outbox where payload<>'null'`)
	exec(`insert into processed_events(consumer,event_id,event_type) values('notification.email','missing-smtp','accepted')`)
	if err = s.retentionPass(ctx); err != nil {
		t.Fatal(err)
	}
	check(`select count(*)=2 and bool_and(event_id in ('settled','missing-smtp')) from outbox_archive`)
	check(`select count(*)=3 and bool_and(event_id in ('smtp','dead','pending')) from nats_outbox where payload<>'null'`)
	check(`select not exists(table oss_user_upload_quota_reservations) and (select reserved_source_bytes from oss_user_quota_usage where user_id=901)=0 and (select reserved_stored_bytes from oss_user_daily_quota_usage where user_id=901 and usage_date=current_date-1)=0`)
	check(`select count(*)=1 from popularity_archive where kind='events_daily'`)
	check(`select bool_and((status='completed')=(original_name='')) from oss_multipart_sessions`)
	worker := NewOSSMultipartCleanupWorker(cfg, db)
	if job, e := worker.claim(ctx); e != nil || job.ObjectKey != "active" {
		t.Fatal(job, e)
	}
	if _, e := worker.claim(ctx); !errors.Is(e, pgx.ErrNoRows) {
		t.Fatal("lease was not fenced", e)
	}
	exec(`insert into oss_multipart_sessions(bucket,endpoint,region,object_key,upload_id,original_name,content_type,size_bytes,sha256,category,source,status,expires_at,next_attempt_at,lease_expires_at)
 select 'b','e','r',k,k,'x','type',10,repeat('c',64),'cat','source',k,now()-interval '1 minute',now()-interval '1 minute',now()-interval '1 minute'
 from unnest(array['active','cleanup_pending','aborting','completing']) k`)
	worker = NewOSSMultipartCleanupWorker(cfg, db)
	for _, want := range []string{"active", "cleanup_pending", "aborting", "completing"} {
		job, e := worker.claim(ctx)
		if e != nil || job.ObjectKey != want {
			t.Fatalf("claim %s got %s: %v", want, job.ObjectKey, e)
		}
	}
	if ok, e := s.recoverOSSByteBindingAttempt(ctx); e != nil || ok {
		t.Fatal(ok, e)
	}
	if ok, e := s.reconcileOSSByteBindingCleanup(ctx); e != nil || ok {
		t.Fatal(ok, e)
	}
	probe, e := db.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer probe.Rollback(ctx)
	if _, e = probe.Exec(ctx, "set local enable_seqscan=off"); e != nil {
		t.Fatal(e)
	}
	for name, sql := range map[string]string{
		"binding_preparing_due":    `select id from oss_upload_byte_bindings where status='preparing' and lease_expires_at<=statement_timestamp() order by lease_expires_at,id for update skip locked limit 1`,
		"binding_discard_due":      `select id from oss_upload_byte_bindings where status in ('cleanup_pending','discarded') and file_id is null and lease_expires_at<=statement_timestamp() order by lease_expires_at,id for update skip locked limit 1`,
		"multipart_completing_due": `select id from oss_multipart_sessions where status='completing' and attempts<max_attempts and greatest(expires_at,lease_expires_at)<statement_timestamp() and lease_expires_at is not null order by greatest(expires_at,lease_expires_at),id for update skip locked limit 1`,
	} {
		var plan string
		if e := probe.QueryRow(ctx, "explain(format json) "+sql).Scan(&plan); e != nil || !strings.Contains(plan, name) || !strings.Contains(plan, "Index Cond") {
			t.Fatal(name, plan, e)
		}
	}
}

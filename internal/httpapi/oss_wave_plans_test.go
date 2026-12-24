package httpapi

import (
	"encoding/json"
	"fmt"
	"mcmods-cn-backend/internal/database"
	"os"
	"testing"
)

// Use the actual production statements with the planner's normal choices.
// Existing forced-index probes independently guard access path availability.
func TestWaveDefaultWorkerPlansIntegration(t *testing.T) {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		t.Skip("PostgreSQL CI plan suite")
	}
	f := newAuditFixGRFixture(t)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.db.Exec(f.ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`insert into mods(slug,project_code,primary_name)
 select 'plan-'||n,new_public_id(),'plan' from generate_series(1,12000) n;
 insert into oss_rehome_jobs(mod_id,status,completed_at) select id,'completed',now() from mods where slug like 'plan-%';
 insert into oss_multipart_sessions(bucket,endpoint,region,object_key,upload_id,original_name,content_type,size_bytes,sha256,category,source,status,expires_at,completed_at)
 select 'b','e','r','done-'||n,'upload-'||n,'a','x',1,repeat('f',64),'c','s','completed',now(),now() from generate_series(1,20000) n;
 analyze oss_multipart_sessions;analyze oss_rehome_jobs`)
	var enabled bool
	if e := f.db.QueryRow(f.ctx, `select current_setting('enable_seqscan')='on'`).Scan(&enabled); e != nil || !enabled {
		t.Fatal(e)
	}
	explain := func(name, sql string, want int, args ...any) {
		t.Helper()
		tx, e := f.db.Begin(f.ctx)
		if e != nil {
			t.Fatal(e)
		}
		defer tx.Rollback(f.ctx)
		var data []byte
		if e = tx.QueryRow(f.ctx, "explain (analyze,buffers,format json) "+sql, args...).Scan(&data); e != nil {
			t.Fatal(name, e)
		}
		var out []struct{ Plan map[string]any }
		if json.Unmarshal(data, &out) != nil || len(out) != 1 {
			t.Fatal("invalid plan")
		}
		root := out[0].Plan
		number := func(v any) float64 { x, _ := v.(float64); return x }
		var work float64
		var walk func(map[string]any)
		walk = func(n map[string]any) {
			work += (number(n["Actual Rows"]) + number(n["Rows Removed by Filter"]) + number(n["Rows Removed by Index Recheck"])) * number(n["Actual Loops"])
			children, _ := n["Plans"].([]any)
			for _, c := range children {
				walk(c.(map[string]any))
			}
		}
		walk(root)
		blocks := number(root["Shared Hit Blocks"]) + number(root["Shared Read Blocks"])
		t.Logf("generation=%v %s rows=%.0f work=%.0f buffers=%.0f temp=%.0f", database.SchemaGeneration(), name, number(root["Actual Rows"]), work, blocks, number(root["Temp Written Blocks"]))
		if number(root["Actual Rows"]) != float64(want) || work > 160 || blocks > 1000 || number(root["Temp Written Blocks"]) > 0 {
			t.Fatalf("%s unbounded or incorrect claim: %s", name, data)
		}
	}
	for _, backlog := range []bool{false, true} {
		want := 0
		if backlog {
			want = 1
			exec(`update oss_rehome_jobs set status=case when id%2=0 then 'queued' else 'processing' end,claimed_generation=case when id%2=1 then generation end,next_attempt_at=now()-interval '5 minutes',lease_expires_at=now()-interval '1 minute',completed_at=null where id in (select id from oss_rehome_jobs order by id limit 4000);
        update oss_multipart_sessions set status=(array['active','cleanup_pending','aborting','completing'])[1+id%4],expires_at=now()-interval '1 hour',lease_expires_at=now()-interval '2 minutes',next_attempt_at=now()-interval '1 minute',completed_at=null where id in (select id from oss_multipart_sessions order by id limit 4000);
        analyze oss_multipart_sessions;analyze oss_rehome_jobs`)
		}
		for i, h := range multipartClaimHeads {
			explain(fmt.Sprintf("multipart-%d-%t", i, backlog), multipartClaimSQL(h), want, 120, "worker")
		}
		for i, h := range rehomeClaimHeads {
			explain(fmt.Sprintf("move-%d-%t", i, backlog), rehomeClaimSQL(h), want, 120, "worker")
		}
	}
	exec(`insert into oss_files(bucket,object_key,size_bytes,source_size_bytes,sha256,source_hash_verified,status)
 select 'b','plan-'||n,12,case when n%2=0 then 12 else 0 end,case when n<3001 then repeat('a',64) else encode(sha256(n::text::bytea),'hex') end,true,'active' from generate_series(1,12000) n;
 analyze oss_files`)
	for _, v := range []string{"repeat('a',64)", "encode(sha256('4500'::bytea),'hex')"} {
		explain("hash-"+v, `select id from oss_files where sha256=`+v+` and coalesce(nullif(source_size_bytes,0),size_bytes)=12 and bucket='b' and source_hash_verified and status='active' order by created_at,id limit 1`, 1)
	}
	exec(`insert into oss_upload_byte_bindings(id,owner_id,bucket,endpoint,region,upload_object_key,logical_category,original_name,declared_sha256,declared_size_bytes,sealed_source_key,stored_object_key,run_token,lease_expires_at)
 select gen_random_uuid(),$1,'b','e','r','raw-'||n,'c','a',repeat('a',64),1,'_mcmods_sealed_v1/'||n,'_mcmods_sealed_v1/'||n||'.stored','token',now() from generate_series(1,12000) n`, f.userIDs[f.editor])
	exec("analyze oss_upload_byte_bindings")
	explain("candidate", `select id from oss_upload_byte_bindings where bucket='b' and endpoint='e' and status in ('committed','preparing') and (sealed_source_key=any($1) or stored_object_key=any($1))`, 1, []string{"_mcmods_sealed_v1/42"})
}

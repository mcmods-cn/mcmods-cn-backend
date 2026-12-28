package httpapi

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/config"
)

func TestGeneratedOSSObjectRegistrationFailureQueuesDurableCompensationIntegration(t *testing.T) {
	databaseURL := strings.TrimSpace(os.Getenv("MCMODS_TEST_DATABASE_URL"))
	if databaseURL == "" {
		if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
			t.Skip("set MCMODS_TEST_DATABASE_URL or MCMODS_RUN_DB_INTEGRATION=1 to verify generated OSS compensation")
		}
		databaseURL = "postgres://postgres:postgres@127.0.0.1:5432/postgres?sslmode=disable"
	}
	poolConfig, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	poolConfig.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(context.Background(), poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var requestMu sync.Mutex
	putRequests, deleteRequests := 0, 0
	objects := map[string][]byte{}
	provider := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		requestMu.Lock()
		switch request.Method {
		case http.MethodPut:
			data, err := io.ReadAll(request.Body)
			if err != nil {
				t.Error(err)
			}
			objects[request.URL.Path] = data
			putRequests++
		case http.MethodGet:
			data := objects[request.URL.Path]
			if strings.HasSuffix(request.URL.Path, "corrupt.bin") {
				data = []byte("wrong")
			}
			requestMu.Unlock()
			_, _ = response.Write(data)
			return
		case http.MethodDelete:
			deleteRequests++
		}
		requestMu.Unlock()
		if request.Method == http.MethodDelete {
			response.Header().Set("Content-Type", "application/xml")
			response.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(response, `<Error><Code>ServiceUnavailable</Code><Message>retry</Message></Error>`)
			return
		}
		response.Header().Set("ETag", `"arch021"`)
		response.WriteHeader(http.StatusOK)
	}))
	defer provider.Close()

	if _, err = pool.Exec(ctx, `
		create temp table system_settings(key text primary key,value jsonb not null);
		create temp table oss_files(
			id bigserial primary key,public_id text default gen_random_uuid()::text,api_endpoint text,use_cname boolean,bucket text not null,endpoint text not null,region text not null,object_key text not null unique,
			category text not null,source text not null,original_name text not null,source_original_name text not null,
			raster_digest text,content_type text not null,size_bytes bigint not null,source_size_bytes bigint not null,sha256 text not null,stored_sha256 text not null,
			uploader_id bigint,status text not null,scan_status text not null,updated_at timestamptz not null default now()
		);
		create temp sequence arch021_registration_fault;
		create function pg_temp.reject_arch021_generated_registration() returns trigger language plpgsql as $$
		begin
			if new.object_key like 'generated/fails-%' then
				perform nextval('pg_temp.arch021_registration_fault');
				raise exception 'ARCH-021 registration failure' using errcode='XX001';
			end if;
			return new;
		end $$;
		create trigger reject_arch021_generated_registration before insert or update on oss_files
			for each row execute function pg_temp.reject_arch021_generated_registration();
	`); err != nil {
		t.Fatal(err)
	}
	installAccessCurrentOSSDeletionFixture(t, ctx, pool)
	server := &Server{db: pool, cfg: config.Load()}
	ossConfig := ossConfigPayload{
		Enabled: true, Region: "cn-test", Endpoint: provider.URL, PublicEndpoint: "https://public.example.test",
		Bucket: "generated-bucket", AccessKeyID: "arch021-key", AccessKeySecret: "arch021-secret", UseCName: true, Prefix: "mcmods",
	}
	sealed, err := server.sealSystemSetting(ossConfig)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `insert into system_settings(key,value) values('oss.aliyun',$1::jsonb)`, sealed); err != nil {
		t.Fatal(err)
	}

	healthyID, err := server.writeGeneratedOSSObject(ctx, "generated/healthy.bin", "healthy.bin", "application/octet-stream", []byte("healthy"), 7, "arch021_test")
	if err != nil || healthyID <= 0 {
		t.Fatalf("healthy generated object = %d/%v", healthyID, err)
	}
	var verified bool
	if err = pool.QueryRow(ctx, "select stored_sha256=sha256 and length(sha256)=64 from oss_files where id=$1", healthyID).Scan(&verified); err != nil || !verified {
		t.Fatalf("missing stored hash: %v", err)
	}
	beforeFailure := accessFixtureBusinessRows(t, ctx, pool, "oss_files")
	_, err = server.writeGeneratedOSSObject(ctx, "generated/fails-registration.bin", "failed.bin", "application/octet-stream", []byte("failed"), 7, "arch021_test")
	if err == nil || !strings.Contains(err.Error(), "ARCH-021 registration failure") {
		t.Fatalf("registration failure = %v", err)
	}
	requireAccessFixturePGError(t, err, "XX001", "", "ARCH-021 registration failure")
	var injected int64
	var called bool
	if err = pool.QueryRow(ctx, `select last_value,is_called from pg_temp.arch021_registration_fault`).Scan(&injected, &called); err != nil || !called || injected != 1 {
		t.Fatalf("specific first generated registration fault count=%d called=%t err=%v", injected, called, err)
	}
	if after := accessFixtureBusinessRows(t, ctx, pool, "oss_files"); after != beforeFailure {
		t.Fatal("failed generated registration changed the existing healthy file")
	}
	var queued, withFile int
	var reason string
	if err = pool.QueryRow(ctx, `select count(*),count(oss_file_id),coalesce(max(reason),'')
		from oss_object_deletion_outbox where object_key='generated/fails-registration.bin'`).Scan(&queued, &withFile, &reason); err != nil {
		t.Fatal(err)
	}
	if queued != 1 || withFile != 0 || reason != "generated-object-registration-failed" {
		t.Fatalf("durable compensation = %d rows/%d file refs/reason %q", queued, withFile, reason)
	}

	// Fail only the immediate compensation. Breaking the initial reservation
	// would prevent the upload itself and never exercise the second failure.
	if _, err = pool.Exec(ctx, `create function pg_temp.reject_immediate_compensation() returns trigger language plpgsql as $$
	begin
		if new.object_key='generated/fails-compensation.bin' and new.reason='generated-object-registration-failed' then
			execute 'select reason from (select 1 as other) as broken';
		end if;
		return new;
	end $$;
	create trigger reject_immediate before insert or update on oss_object_deletion_outbox
	for each row execute function pg_temp.reject_immediate_compensation()`); err != nil {
		t.Fatal(err)
	}
	beforeCompensationFailure := accessFixtureBusinessRows(t, ctx, pool, "oss_files")
	_, err = server.writeGeneratedOSSObject(ctx, "generated/fails-compensation.bin", "failed-again.bin", "application/octet-stream", []byte("failed again"), 7, "arch021_test")
	if err == nil || !strings.Contains(err.Error(), "ARCH-021 registration failure") || !strings.Contains(err.Error(), "queue generated OSS cleanup") {
		t.Fatalf("registration plus compensation failure = %v", err)
	}
	requireAccessFixturePGError(t, err, "XX001", "", "ARCH-021 registration failure")
	requireAccessFixturePGError(t, err, "42703", "", `column "reason"`)
	if err = pool.QueryRow(ctx, `select last_value,is_called from pg_temp.arch021_registration_fault`).Scan(&injected, &called); err != nil || !called || injected != 2 {
		t.Fatalf("specific second generated registration fault count=%d called=%t err=%v", injected, called, err)
	}
	if after := accessFixtureBusinessRows(t, ctx, pool, "oss_files"); after != beforeCompensationFailure {
		t.Fatal("specific compensation fault changed existing file rows")
	}
	var durable bool
	if err = pool.QueryRow(ctx, `select count(*)=2 and count(*) filter(where object_key='generated/fails-compensation.bin' and reason='generated-candidate' and status='pending')=1
	 and count(*) filter(where object_key='generated/fails-registration.bin' and reason='generated-object-registration-failed' and status='pending')=1 from oss_object_deletion_outbox`).Scan(&durable); err != nil || !durable {
		t.Fatalf("existing compensation or fallback reservation lost: %v", err)
	}
	metrics := server.ossWrites.snapshot()
	if metrics.DeletionEnqueueFailures != 1 {
		t.Fatalf("compensation enqueue metric = %+v", metrics)
	}
	requestMu.Lock()
	puts, deletes := putRequests, deleteRequests
	requestMu.Unlock()
	if puts != 3 || deletes != 0 {
		t.Fatalf("provider requests = %d PUT/%d DELETE; cleanup must be persisted before execution", puts, deletes)
	}
	if _, err = server.writeGeneratedOSSObject(ctx, "generated/corrupt.bin", "corrupt.bin", "application/octet-stream", []byte("right"), 7, "arch021_test"); err == nil || !strings.Contains(err.Error(), "hash mismatch") {
		t.Fatalf("stored bytes not verified: %v", err)
	}
	if err = pool.QueryRow(ctx, `select not exists(select 1 from oss_files where object_key='generated/corrupt.bin') and exists(select 1 from oss_object_deletion_outbox where object_key='generated/corrupt.bin' and status='pending')`).Scan(&durable); err != nil || !durable {
		t.Fatalf("corrupt registration or absent cleanup: %v", err)
	}
	if _, err = pool.Exec(ctx, `alter table oss_object_deletion_outbox rename column reason to arch021_broken_reason`); err != nil {
		t.Fatal(err)
	}
	_, err = server.writeGeneratedOSSObject(ctx, "generated/unreserved.bin", "unreserved.bin", "application/octet-stream", []byte("blocked"), 7, "arch021_test")
	requireAccessFixturePGError(t, err, "42703", "", "")
	requestMu.Lock()
	defer requestMu.Unlock()
	if putRequests != 4 || deleteRequests != 0 {
		t.Fatalf("provider contacted before reservation: %d/%d", putRequests, deleteRequests)
	}
}

package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/database"
	"mcmods-cn-backend/internal/mailer"
	"mcmods-cn-backend/internal/queue"
)

func TestPermissionAuditRetentionInstalledGuardAndWorkerIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	db := newOCT02IsolatedDatabase(t, ctx)
	cfg := defaultLogConfig()
	if !cfg.Enabled || cfg.DefaultDays != 180 {
		t.Fatalf("incorrect default: %+v", cfg)
	}
	for category, want := range map[string]int{"api_access": 90, "download": 90, "permission_change": 1095, "file_upload": 365, "file_scan": 365, "admin_operation": 365, "login_security": 365} {
		if cfg.CategoryDays[category] != want {
			t.Fatalf("%s retention = %d", category, cfg.CategoryDays[category])
		}
	}
	if _, err := db.Exec(ctx, `insert into permission_audit_logs(action,created_at) values ('expired',now()-interval '1096 days'),('protected',now()-interval '1094 days')`); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{"update permission_audit_logs set action='changed' where action='expired'", "delete from permission_audit_logs where action='protected'"} {
		if _, err := db.Exec(ctx, statement); err == nil {
			t.Fatalf("immutability lost: %s", statement)
		}
	}
	worker := NewLogRetentionWorker(db)
	lock, err := db.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	if _, err = lock.Exec(ctx, `select pg_advisory_lock(hashtext('mcmods-log-retention'))`); err != nil {
		t.Fatal(err)
	}
	deleted, err := worker.pruneWithError(ctx)
	if _, unlockErr := lock.Exec(ctx, `select pg_advisory_unlock(hashtext('mcmods-log-retention'))`); unlockErr != nil {
		t.Fatal(unlockErr)
	}
	if err != nil || len(deleted) > 0 {
		t.Fatalf("lock bypassed: %v %v", deleted, err)
	}
	deleted, err = worker.pruneWithError(ctx)
	if err != nil || deleted["permission_change"] != 1 {
		t.Fatalf("retention: %v %v", deleted, err)
	}
	var survivor string
	if err = db.QueryRow(ctx, "select action from permission_audit_logs").Scan(&survivor); err != nil || survivor != "protected" {
		t.Fatalf("survivor %q %v", survivor, err)
	}
}

func TestEmailReconciliationBindsReservationAndSettlesOriginalOperationIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	db := newOCT02IsolatedDatabase(t, ctx)
	actor := newCurrentWriteTestActor(t, ctx, db, "mailcheck", "admin.config.write", "admin.config.read")
	srv := &Server{db: db}
	const op = "owned-mail-operation"
	ctx = queue.WithOperationID(queue.WithEventID(ctx, "delivery-event"), op)
	if _, err := db.Exec(ctx, `insert into nats_outbox(operation_id,event_id,delivery_id,event_type,subject,aggregate_type,aggregate_id,payload,status,published_at,check_after)
 values($1,'delivery-event','attempt-one','notification','notifications','test','1','{}','published',now(),now())`, op); err != nil {
		t.Fatal(err)
	}
	calls := 0
	send := func() error { calls++; return mailer.ErrAcceptanceUnknown }
	if err := deliverNotificationEmail(ctx, db, send); !errors.Is(err, mailer.ErrAcceptanceUnknown) {
		t.Fatal(err)
	}
	ctx = context.WithValue(ctx, claimsContextKey, actor)
	const route = "/api/v1/admin/infrastructure/email-reconciliation"
	read := func() []mailReview {
		rr := httptest.NewRecorder()
		srv.emailReconciliation(rr, httptest.NewRequestWithContext(ctx, http.MethodGet, route, nil))
		if rr.Code != 200 {
			t.Fatalf("GET %d", rr.Code)
		}
		return decodeTEST022Data[struct {
			Items []mailReview `json:"items"`
		}](t, rr.Body.Bytes()).Items
	}
	items := read()
	if len(items) != 1 || items[0].State != "reconcile_required" || items[0].OperationID != op || items[0].DeliveryID != mailer.DeliveryID(op) {
		t.Fatalf("reservation %+v", items)
	}
	confirm := func(item mailReview, want int) {
		raw, err := json.Marshal(map[string]any{"operationId": item.OperationID, "deliveryId": item.DeliveryID, "reservedAt": item.ReservedAt, "evidence": "provider acceptance receipt 123"})
		if err != nil {
			t.Fatal(err)
		}
		rr := httptest.NewRecorder()
		srv.confirmEmailAccepted(rr, httptest.NewRequestWithContext(ctx, http.MethodPost, route+"/confirm-accepted", bytes.NewReader(raw)))
		if rr.Code != want {
			t.Fatalf("confirmation HTTP %d want %d: %s", rr.Code, want, rr.Body.String())
		}
	}
	confirm(items[0], 409)
	if _, err := db.Exec(ctx, `update processed_events set processed_at=now()-interval '3 minutes' where consumer='notification.email' and event_id=$1`, op); err != nil {
		t.Fatal(err)
	}
	confirm(items[0], 409)
	current := read()[0]
	wrong := current
	wrong.DeliveryID = "unrelated"
	confirm(wrong, 400)
	confirm(current, 200)
	confirm(current, 409)
	if err := deliverNotificationEmail(ctx, db, send); err != nil || calls != 1 || len(read()) != 0 {
		t.Fatalf("automatic resend or unsettled reservation: calls=%d err=%v", calls, err)
	}
	var settled bool
	if err := db.QueryRow(ctx, `select consumed_at is not null and check_after is null and exists(select 1 from app_logs where action='smtp_acceptance_confirmed' and target=$1) from nats_outbox where operation_id=$1`, op).Scan(&settled); err != nil || !settled {
		t.Fatalf("receipt/audit: %v %v", settled, err)
	}
}

func TestNATSSurvivingReplicaReloadAndFleetExpiryIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	db := newOCT02IsolatedDatabase(t, ctx)
	broker := newTEST027Broker(t, true, false)
	cfg := config.Load()
	cfg.ReplicaCount = 4
	cfg.Role = "worker"
	cfg.SettingsEncryptionKey = "owned-fleet-key-for-testing-only-123"
	cfg.NATS = queue.NormalizeConfig(config.NATSConfig{Enabled: true, URL: broker.ClientURL(), Username: "test027", Password: "test027-password", SubjectPrefix: "fleet", OutboxEnabled: true, JetStream: config.JetStreamConfig{Enabled: true, Stream: "TEST_FLEET", MaxBytes: 4 << 20, DeadLetterMaxBytes: 4 << 20}})
	q := queue.New(ctx, cfg.NATS)
	defer q.Close()
	for _, task := range cfg.NATS.Tasks {
		if task.Enabled {
			if err := q.SubscribeTask(task.Code, func(context.Context, []byte) error { return nil }); err != nil {
				t.Fatal(err)
			}
		}
	}
	s := &Server{cfg: cfg, queue: q, db: db}
	initial, err := database.ReadNATSConfig(ctx, db, cfg.NATS, cfg.SettingsEncryptionKey)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.InitNATSInstance("owned-replica", initial); err != nil {
		t.Fatal(err)
	}
	if err = s.ReloadNATS(ctx); err != nil {
		t.Fatal(err)
	}
	before := q.Status()
	if !before.Connected || before.DispatchPaused {
		t.Fatalf("initial status %+v", before)
	}
	save := func(next config.NATSConfig) {
		raw, err := s.sealSystemSetting(next)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(ctx, `insert into system_settings(key,value) values('nats.config',$1::jsonb) on conflict(key) do update set value=excluded.value`, raw); err != nil {
			t.Fatal(err)
		}
	}
	bad := cfg.NATS
	bad.Password = "rejected"
	save(bad)
	if s.ReloadNATS(ctx) == nil {
		t.Fatal("unusable credential applied")
	}
	after := q.Status()
	if !after.DispatchPaused || !after.Connected || after.Generation != before.Generation {
		t.Fatalf("candidate replaced working generation %+v", after)
	}
	fleet, err := s.natsFleet(ctx, s.natsApplied)
	if err != nil {
		t.Fatal(err)
	}
	if fleet == nil || fleet.Failed != 1 || fleet.Missing != 3 || fleet.Instances[0].Desired == fleet.Instances[0].Applied || fleet.Instances[0].Failure != "candidate_failed" {
		t.Fatalf("failed fleet %+v", fleet)
	}
	save(cfg.NATS)
	if err = s.ReloadNATS(ctx); (err != nil && !errors.Is(err, queue.ErrUnavailable)) || q.Status().DispatchPaused {
		t.Fatalf("poll convergence: %v", err)
	}
	if _, err = db.Exec(ctx, `insert into nats_instances(instance_id,role,desired_revision,applied_revision,state,failure_code,generation,connected,heartbeat_at)
 values('stale','api','','','failed','old',1,false,now()-interval '31 seconds'),('starting','worker','','','pending','',1,false,now())`); err != nil {
		t.Fatal(err)
	}
	// Thaw reactivates the paused JetStream subscriptions asynchronously.
	deadline := time.Now().Add(5 * time.Second)
	for !q.Status().DeliveryReady {
		if time.Now().After(deadline) {
			t.Fatal("JetStream deliveries did not resume after reload")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err = s.ReloadNATS(ctx); err != nil {
		t.Fatal(err)
	}
	fleet, err = s.natsFleet(ctx, s.natsApplied)
	if err != nil {
		t.Fatal(err)
	}
	if fleet == nil || fleet.Applied != 1 || fleet.Failed != 0 || fleet.Pending != 1 || fleet.Missing != 2 || fleet.Instances[0].LastSuccess == nil {
		t.Fatalf("converged fleet %+v", fleet)
	}
}

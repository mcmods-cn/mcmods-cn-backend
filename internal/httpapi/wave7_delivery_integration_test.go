package httpapi

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"mcmods-cn-backend/internal/queue"
)

func TestWave7RealtimeBurstAndOverflow(t *testing.T) {
	before := broadcastDisabled.Load()
	publishUserBroadcast(nil, 42, realtimeEvent{Type: "notification.changed"})
	if broadcastDisabled.Load() <= before {
		t.Fatal("disabled broadcast was not counted")
	}
	h := newRealtimeHub()
	ch, overflow, stop := h.subscribeStream(42)
	defer stop()
	for i := range 37 {
		kind := "notification.changed"
		if i < 2 {
			kind = "message.created"
		}
		h.publish(42, realtimeEvent{ID: fmt.Sprint(i), Type: kind, Data: "refresh"})
	}
	frames := h.collectFrames(<-ch, ch, overflow)
	if strings.Count(frames, "event: notification.changed") != 1 || strings.Count(frames, "event: message.created") != 2 || strings.Count(frames, "event: sync.required") != 1 || overflow.Load() || len(ch) != 0 {
		t.Fatal(frames)
	}
	h.publish(42, realtimeEvent{Type: "unread.changed"})
	if next := h.collectFrames(<-ch, ch, overflow); strings.Contains(next, "sync.required") {
		t.Fatal(next)
	}
}

func TestWave7RealtimeAdmissionAcrossReplicasIntegration(t *testing.T) {
	f := newTEST022Fixture(t, false)
	replicas := []*postgresRealtimeLeaseCoordinator{{db: f.db}, {db: f.db}}
	uid := f.userIDs[f.editor]
	var group sync.WaitGroup
	admitted := make(chan string, 12)
	start := make(chan struct{})
	began := time.Now()
	for i := range 12 {
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			name := fmt.Sprintf("wave7-%d", i)
			ok, err := replicas[i%2].Acquire(f.ctx, name, uid, fmt.Sprint(i%3))
			if err != nil {
				t.Error(err)
			}
			if ok {
				admitted <- name
			}
		}()
	}
	close(start)
	group.Wait()
	close(admitted)
	t.Logf("12 admissions elapsed=%v acquire_wait=%v", time.Since(began), f.db.Stat().EmptyAcquireWaitTime())
	var peak int
	if err := f.db.QueryRow(f.ctx, "select max(n) from (select count(*) n from realtime_connection_leases group by session_hash) grouped").Scan(&peak); err != nil || peak > 2 || len(admitted) != 4 {
		t.Fatal(peak, len(admitted), err)
	}
	expired := <-admitted
	if _, err := f.db.Exec(f.ctx, "update realtime_connection_leases set expires_at=now()-interval '1 minute' where lease_id=$1", expired); err != nil {
		t.Fatal(err)
	}
	check := func(id string, want bool) {
		defer group.Done()
		if live := replicas[0].Refresh(f.ctx, id); live != want {
			t.Errorf("renewal %s=%t", id, live)
		}
	}
	group.Add(4)
	go check(expired, false)
	for id := range admitted {
		go check(id, true)
	}
	group.Wait()
	if _, err := f.db.Exec(f.ctx, `insert into realtime_connection_leases(slot,lease_id,user_id,session_hash,expires_at)
        select i,'slot-'||i,$1,'slot-'||i,now()+interval '1 minute' from generate_series(0,2047) i
        on conflict(slot) do nothing`, f.userIDs[f.otherEditor]); err != nil {
		t.Fatal(err)
	}
	if ok, err := replicas[0].Acquire(f.ctx, "reclaimed", uid, "again"); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, err := replicas[1].Acquire(f.ctx, "too-many", f.userIDs[f.reviewer], "new"); err != nil || ok {
		t.Fatal(ok, err)
	}
	replicas[0].Release("reclaimed")
	if ok, err := replicas[1].Acquire(f.ctx, "after-release", f.userIDs[f.reviewer], "new"); err != nil || !ok {
		t.Fatal(ok, err)
	}
}

func TestWave7DeliveryReceiptsAndCancellationIntegration(t *testing.T) {
	f := newTEST022Fixture(t, true)
	path := "/api/v1/messages/conversations/" + f.start(t, 0, f.editor, f.otherEditor)
	req := sendDirectMessageRequest{Body: "same intent", IdempotencyKey: newExportID()}
	type response struct{ Message directMessageItem }
	first := decodeTEST022Data[response](t, f.requireAt(t, 0, f.editor, "POST", path, req, 201))
	second := decodeTEST022Data[response](t, f.requireAt(t, 1, f.editor, "POST", path, req, 201))
	if first.Message.ID == "" || second.Message.ID != first.Message.ID {
		t.Fatal(first, second)
	}
	req.Body = "different"
	f.requireAt(t, 0, f.editor, "POST", path, req, 409)
	f.emailCount(t, 1)
	f.unread(t, 0, f.otherEditor, 1)
	uid := f.publicIDs[f.otherEditor]
	body := unreadReconcileRequest{[]string{" " + strings.ToUpper(uid) + " ", "x99999999", uid}}
	type batch struct {
		Items []struct {
			Index          int
			UserID, Status string
			Found          bool
		}
	}
	rows := decodeTEST022Data[batch](t, f.requireAt(t, 0, f.reviewer, "POST", "/api/v1/admin/infrastructure/unread/reconcile", body, 200)).Items
	if len(rows) != 3 || rows[0].UserID != uid || !rows[0].Found || rows[1].Status != "missing" || rows[2].Index != 2 || !rows[2].Found {
		t.Fatal(rows)
	}
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.reviewer], "notification.system.publish", "admin.config.read")
	const notices = "/api/v1/admin/notifications"
	notice := map[string]any{"title": "Cancellation", "body": "Only once", "sendEmail": true, "idempotencyKey": newExportID()}
	type receipt struct{ TaskID string }
	task := decodeTEST022Data[receipt](t, f.requireAt(t, 0, f.reviewer, "POST", notices, notice, 202))
	replay := decodeTEST022Data[receipt](t, f.requireAt(t, 1, f.reviewer, "POST", notices, notice, 202))
	if task.TaskID == "" || task != replay {
		t.Fatal(task, replay)
	}
	notice["body"] = "changed"
	f.requireAt(t, 0, f.reviewer, "POST", notices, notice, 409)
	var payload []byte
	var deliveries int
	if err := f.db.QueryRow(f.ctx, `select payload,count(*) over() from nats_outbox where event_type='notification.system'`).Scan(&payload, &deliveries); err != nil || deliveries != 1 {
		t.Fatal(deliveries, err)
	}
	worker := &NotificationWorker{db: f.db}
	ctx := queue.WithEventID(f.ctx, task.TaskID)
	if err := worker.handleEvent(ctx, payload); err != nil {
		t.Fatal(err)
	}
	var id int64
	var public string
	if err := f.db.QueryRow(f.ctx, `select id,public_id from notifications where source_event_id=$1`, task.TaskID).Scan(&id, &public); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(f.ctx, `update users set email_verified=true where id=$1`, f.userIDs[f.editor]); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(f.ctx, `insert into user_notification_settings(user_id,email_enabled) values($1,true) on conflict(user_id) do update set email_enabled=true`, f.userIDs[f.editor]); err != nil {
		t.Fatal(err)
	}
	if err := worker.sendBroadcastEmailBatch(ctx, id, 0); err != nil {
		t.Fatal(err)
	}
	var operation string
	if err := f.db.QueryRow(f.ctx, `select operation_id from broadcast_mail_operations where notification_id=$1 limit 1`, id).Scan(&operation); err != nil {
		t.Fatal(err)
	}
	deleted := decodeTEST022Data[struct {
		Enqueued       int
		EmailCancelled bool
	}](t, f.requireAt(t, 0, f.reviewer, "DELETE", notices+"/"+public, nil, 200))
	if !deleted.EmailCancelled || deleted.Enqueued < 1 {
		t.Fatal(deleted)
	}
	if err := deliverReservedEmail(queue.WithEventID(f.ctx, operation), f.db, id, func() error { t.Fatal("sent after cancellation"); return nil }); err != nil {
		t.Fatal(err)
	}
	if err := worker.sendBroadcastEmailBatch(ctx, id, 0); err != nil {
		t.Fatal(err)
	}
	if err := worker.handleEvent(ctx, payload); err != nil {
		t.Fatal(err)
	}
	if err := f.db.QueryRow(f.ctx, `select count(*) from notifications where id=$1`, id).Scan(&deliveries); err != nil || deliveries != 0 {
		t.Fatal(deliveries, err)
	}
	if _, err := f.db.Exec(f.ctx, `insert into processed_events(consumer,event_id,event_type,processed_at) select 'notification.email','rec-'||i,'reconcile_required',
    case when i=102 then now() else now()-interval '3 minutes' end from generate_series(1,102) i`); err != nil {
		t.Fatal(err)
	}
	const ledger = "/api/v1/admin/infrastructure/email-reconciliation"
	type page struct {
		Items      []mailReview
		NextCursor string
		HasMore    bool
	}
	get := func(suffix string) page {
		return decodeTEST022Data[page](t, f.requireAt(t, 0, f.reviewer, "GET", ledger+suffix, nil, 200))
	}
	p := get("?phase=pending")
	if len(p.Items) != 100 || p.NextCursor == "" || !p.HasMore {
		t.Fatal(len(p.Items), p.NextCursor)
	}
	last := get("?phase=pending&cursor=" + p.NextCursor)
	if len(last.Items) != 1 || last.HasMore || !last.Items[0].Actionable || last.Items[0].OperationID == p.Items[99].OperationID {
		t.Fatal(last)
	}
	current := get("?operationId=rec-102")
	if len(current.Items) != 1 || current.Items[0].Actionable || current.Items[0].Phase != "in_flight" {
		t.Fatal(current)
	}
	f.requireAt(t, 0, f.reviewer, "GET", ledger+"?phase=in_flight&cursor="+p.NextCursor, nil, 400)
}

func TestWave7LargePagesResumeFromDeliveredBoundaryIntegration(t *testing.T) {
	f := newTEST022Fixture(t, false)
	conversation := f.start(t, 0, f.editor, f.otherEditor)
	version := func() string {
		var xmin string
		if err := f.db.QueryRow(f.ctx, `select xmin::text from direct_conversations where public_id=$1`, conversation).Scan(&xmin); err != nil {
			t.Fatal(err)
		}
		return xmin
	}
	original := version()
	if f.start(t, 1, f.otherEditor, f.editor) != conversation || version() != original {
		t.Fatal("opening an existing conversation wrote another version")
	}
	uid := f.userIDs[f.otherEditor]
	if _, err := f.db.Exec(f.ctx, `insert into direct_messages(conversation_id,sender_id,recipient_id,body)
    select c.id,$2,$3,repeat('<',4000) from direct_conversations c cross join generate_series(1,101)
    where c.public_id=$1`, conversation, f.userIDs[f.editor], uid); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(f.ctx, `insert into notifications(recipient_id,kind,title,body) select $1,'system','Long notice',repeat('&',10000) from generate_series(1,80)`, uid); err != nil {
		t.Fatal(err)
	}
	type page struct {
		Items      []struct{ ID string }
		NextCursor string
		HasMore    bool
	}
	read := func(path string) page {
		t.Helper()
		raw := f.requireAt(t, 0, f.otherEditor, "GET", path, nil, 200)
		if len(raw) > maxCatalogResponseBytes {
			t.Fatal(len(raw))
		}
		p := decodeTEST022Data[page](t, raw)
		if len(p.Items) == 0 {
			t.Fatal(path)
		}
		return p
	}
	history := "/api/v1/messages/conversations/" + conversation + "?limit=100"
	for _, test := range []struct {
		path string
		n    int
	}{{history, 101}, {"/api/v1/notifications?limit=100", 80}} {
		seen := map[string]bool{}
		cursor := ""
		for {
			p := read(test.path + cursor)
			if cursor == "" && (!p.HasMore || len(p.Items) >= 100) {
				t.Fatal("oversized page not shortened")
			}
			for _, item := range p.Items {
				if seen[item.ID] {
					t.Fatal("duplicate", item.ID)
				}
				seen[item.ID] = true
			}
			if !p.HasMore {
				break
			}
			if p.NextCursor == "" {
				t.Fatal("no continuation")
			}
			cursor = "&cursor=" + p.NextCursor
		}
		if len(seen) != test.n {
			t.Fatal("page gap", len(seen))
		}
	}
	var first string
	if err := f.db.QueryRow(f.ctx, `select public_id from direct_messages order by id limit 1`).Scan(&first); err != nil {
		t.Fatal(err)
	}
	early := read(history + "&after=" + first)
	if !early.HasMore || len(early.Items) >= 100 {
		t.Fatal("incremental budget")
	}
	later := read(history + "&after=" + early.Items[len(early.Items)-1].ID)
	if later.HasMore || len(early.Items)+len(later.Items) != 100 {
		t.Fatal("incremental gap")
	}
	f.unread(t, 0, f.otherEditor, 101)
}

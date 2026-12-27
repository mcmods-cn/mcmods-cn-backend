package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"mcmods-cn-backend/internal/activity"
	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/progression"
	"mcmods-cn-backend/internal/security"
)

func TestF05RealtimeRecoveryAndGlobalNoticeIntegration(t *testing.T) {
	f := newTEST022Fixture(t, true)
	broker := newTEST027Broker(t, false, false)
	cfg := config.NATSConfig{Enabled: true, URL: broker.ClientURL(), Username: "test027", Password: "test027-password", SubjectPrefix: "f05_bus", Realtime: true}
	for _, s := range f.servers {
		if err := s.queue.Reconfigure(cfg); err != nil {
			t.Fatal(err)
		}
	}
	id := f.start(t, 0, f.editor, f.otherEditor)
	receiver := f.servers[1]
	stream := openTEST023Stream(t, f.ctx, f.origins[1], f.otherEditor)
	f.unread(t, 1, f.otherEditor, 0)
	if err := receiver.queue.Reconfigure(config.NATSConfig{}); err != nil {
		t.Fatal(err)
	}
	f.send(t, 0, f.editor, id, "committed while receiver disconnected")
	if err := receiver.queue.Reconfigure(cfg); err != nil {
		t.Fatal(err)
	}
	if got := stream.receive(t); got.kind != "sync.required" || got.data != "{}" {
		t.Fatalf("catch-up=%+v", got)
	}
	f.unread(t, 1, f.otherEditor, 1)
	second := openTEST023Stream(t, f.ctx, f.origins[0], f.editor)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.reviewer], "notification.system.publish")
	worker := NotificationWorker{db: f.db, queue: receiver.queue, cache: receiver.cache}
	if err := worker.createSystemNotification(f.ctx, notificationEvent{Title: "F05 notice", Body: "global invalidation"}); err != nil {
		t.Fatal(err)
	}
	var public string
	if err := f.db.QueryRow(f.ctx, "select public_id from notifications where title='F05 notice'").Scan(&public); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int64{1, 0} {
		if want == 0 {
			f.requireAt(t, 1, f.reviewer, "DELETE", "/api/v1/admin/notifications/"+public, nil, 200)
		}
		for i, s := range []*test023SSEStream{second, stream} {
			if got := s.receive(t); got.kind != "sync.required" || got.data != "{}" {
				t.Fatalf("global hint=%+v", got)
			}
			token := []string{f.editor, f.otherEditor}[i]
			summary := decodeTEST022Data[map[string]int64](t, f.requireAt(t, i, token, "GET", "/api/v1/me/unread-summary", nil, 200))
			list := f.requireAt(t, i, token, "GET", "/api/v1/notifications", nil, 200)
			if summary["notifications"] != want || strings.Contains(string(list), "F05 notice") != (want == 1) {
				t.Fatalf("badge/list mismatch %+v %s", summary, list)
			}
		}
	}
	claims, err := security.ParseToken(receiver.cfg.JWTSecret, f.otherEditor)
	if err != nil {
		t.Fatal(err)
	}
	claims.Subject = f.userIDs[f.otherEditor]
	for _, count := range []int{16, 128, 512, 2048} {
		before, pool, queries := sessionQueries.Load(), sessionPoolMicros.Load(), sessionQueryMicros.Load()
		durations := make([]time.Duration, count)
		var group sync.WaitGroup
		ready := make(chan struct{})
		for i := range count {
			group.Add(1)
			go func() {
				defer group.Done()
				c := claims
				if i%8 == 0 {
					c.AuthVersion++
				}
				<-ready
				start := time.Now()
				_, ok := receiver.checkStream(f.ctx, c)
				durations[i] = time.Since(start)
				if ok != (i%8 != 0) {
					t.Errorf("session validity %v for %d", ok, i)
				}
			}()
		}
		close(ready)
		group.Wait()
		slices.Sort(durations)
		n := sessionQueries.Load() - before
		if n >= uint64(count/2) {
			t.Fatalf("%d session checks required %d statements", count, n)
		}
		t.Logf("%d checks in %d statements, p95=%v, pool wait total=%d us, SQL total=%d us", count, n, durations[(count*95-1)/100], sessionPoolMicros.Load()-pool, sessionQueryMicros.Load()-queries)
	}
}

func TestF05EconomyActivityAndCASIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	user := f.userIDs[f.editor]
	other := f.userIDs[f.otherEditor]
	grantTEST044Permissions(t, f.ctx, f.db, user, "shop.purchase", "shop.project_heat_boost.purchase", "economy.checkin", "economy.transfer")
	grantTEST044Permissions(t, f.ctx, f.db, other, "economy.checkin", "economy.transfer")
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.reviewer], "level.write", "level.read")
	path := "/api/v1/admin/levels/config"
	current := decodeTEST022Data[levelConfigPayload](t, f.require(t, f.reviewer, "GET", path, nil, 200))
	current.Recalculation = nil
	f.require(t, f.reviewer, "PUT", path, map[string]any{}, 400)
	saved := decodeTEST022Data[levelConfigPayload](t, f.require(t, f.reviewer, "PUT", path, current, 200))
	conflict := f.require(t, f.reviewer, "PUT", path, current, 409)
	var live int
	if err := f.db.QueryRow(f.ctx, "select count(*) from level_recalculation_jobs where status in ('queued','processing')").Scan(&live); err != nil || live != 1 || saved.Version != current.Version+1 || !strings.Contains(string(conflict), "LEVEL_CONFIG_CHANGED") {
		t.Fatalf("CAS %d %+v %s %v", live, saved, conflict, err)
	}
	f.execProject(t, `insert into user_currency_balances(user_id,currency_id,balance) select $1,id,1000 from currencies where code in ('diamond','gold_nugget')`, user)
	f.execProject(t, `insert into user_currency_balances(user_id,currency_id,balance) select $1,id,$2 from currencies where code='gold_nugget'`, other, maxCurrencyBalance)
	var recipient string
	if err := f.db.QueryRow(f.ctx, "select public_id from users where id=$1", other).Scan(&recipient); err != nil {
		t.Fatal(err)
	}
	transfer := map[string]any{"recipientPublicId": recipient, "currency": "gold_nugget", "amount": 100, "idempotencyKey": newExportID()}
	for _, r := range [][]byte{f.require(t, f.otherEditor, "POST", "/api/v1/users/me/economy/checkin", map[string]any{}, 409), f.require(t, f.editor, "POST", "/api/v1/users/me/economy/transfer", transfer, 409)} {
		if !strings.Contains(string(r), "WALLET_CAPACITY") {
			t.Fatal(string(r))
		}
	}
	var effects int
	if err := f.db.QueryRow(f.ctx, `select (select count(*) from currency_transactions where user_id in ($1,$2))+(select count(*) from user_checkins where user_id=$2)`, user, other).Scan(&effects); err != nil || effects != 0 {
		t.Fatalf("capacity side effects=%d %v", effects, err)
	}
	f.execProject(t, "update user_currency_balances set balance=0 where user_id=$1", other)
	f.require(t, f.otherEditor, "POST", "/api/v1/users/me/economy/checkin", map[string]any{}, 200)
	f.require(t, f.editor, "POST", "/api/v1/users/me/economy/transfer", transfer, 200)
	task := func(action, kind string) int64 {
		return insertTaskConfigurationFixture(t, f.ctx, f.db, 1, action+kind, fmt.Sprintf(`{"action":"%s","objectType":"%s","metric":"count","target":5}`, action, kind), `{"experience":1,"currencies":{}}`)
	}
	purchase, creation, edit, catalog := task("purchase", "shop_item"), task("create", "shop_item"), task("edit", "user"), task("edit", "mod")
	f.execProject(t, `update task_definitions set condition=jsonb_set(condition,'{objectPublicId}',to_jsonb($1::text)) where id=$2`, f.modCode, catalog)
	body := map[string]any{"idempotencyKey": newExportID(), "itemCode": "project_heat_boost", "quantity": 1}
	for range 2 {
		f.require(t, f.editor, "POST", "/api/v1/users/me/shop/purchase", body, 200)
	}
	for range 2 {
		f.require(t, f.editor, "PUT", "/api/v1/users/me/content-languages", map[string]string{"primaryLocale": "fr-FR", "secondaryLocale": "en-US"}, 200)
	}
	tx, err := f.db.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	activityID, err := insertCatalogActivityTx(f.ctx, tx, user, catalogEditorSnapshot{Kind: "mod", Operation: "edit", PublicID: f.modCode})
	if err != nil || activityID == "" {
		t.Fatal(activityID, err)
	}
	if err = tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	options := activity.DefaultOptions()
	options.FlushInterval = 20 * time.Millisecond
	monitor := activity.NewMonitor(f.db, progression.NewService(f.db, nil), options)
	defer monitor.Close(context.Background())
	deadline := time.Now().Add(6 * time.Second)
	for {
		var count int
		if err = f.db.QueryRow(f.ctx, "select count(*) from activity_event_outbox").Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("outbox did not drain: %+v", monitor.LocalSnapshot())
		}
		time.Sleep(25 * time.Millisecond)
	}
	for _, id := range []int64{purchase, edit, catalog} {
		assertTaskRewardState(t, f.ctx, f.db, user, id, 1, 0, 0)
	}
	assertTaskRewardState(t, f.ctx, f.db, user, creation, 0, 0, 0)
	var consistent bool
	if err = f.db.QueryRow(f.ctx, `select (select sum(actions) from site_daily_metrics)=(select count(*) from user_activity_events where user_id is not null)`).Scan(&consistent); err != nil || !consistent {
		t.Fatalf("activity totals diverged: %v", err)
	}
	var events int
	if err = f.db.QueryRow(f.ctx, `select count(*) from user_activity_events where user_id=$1 and
 ((action_id=$2 and object_type_id=$3) or (action_id=$4 and object_type_id in ($5,$6)))`, user, activity.ActionPurchase, activity.ObjectShopItem, activity.ActionEdit, activity.ObjectUser, activity.ObjectMod).Scan(&events); err != nil || events != 3 {
		t.Fatalf("history=%d err=%v", events, err)
	}
	f.execProject(t, "update shop_items set created_at='2025-01-01'")
	for _, path := range []string{"/api/v1/shop/items", "/api/v1/economy/currencies"} {
		seen := map[string]bool{}
		for offset := 0; ; {
			raw := f.require(t, f.editor, "GET", fmt.Sprintf("%s?limit=1&offset=%d", path, offset), nil, 200)
			page := decodeTEST022Data[struct {
				Items      []struct{ PublicID string }
				HasMore    bool
				NextOffset int
			}](t, raw)
			if len(page.Items) != 1 || seen[page.Items[0].PublicID] || len(raw) > collectionResponseBytes {
				t.Fatalf("invalid page %s", raw)
			}
			seen[page.Items[0].PublicID] = true
			if !page.HasMore {
				break
			}
			offset = page.NextOffset
		}
		if len(seen) < 2 {
			t.Fatalf("missing rows for %s", path)
		}
	}
	wallet := f.require(t, f.editor, "GET", "/api/v1/users/me/economy?balanceLimit=1&inventoryLimit=1", nil, 200)
	if !strings.Contains(string(wallet), `"balancePage"`) || !strings.Contains(string(wallet), `"inventoryPage"`) {
		t.Fatal(string(wallet))
	}
}

func TestF05RepairAndLogBacklogIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	filter, _ := json.Marshal(normalizedActivityCleanupFilter{BatchSize: 10, SnapshotBefore: time.Now().Add(-time.Hour)})
	f.execProject(t, `insert into activity_cleanup_runs(source,status,filters,started_at,policy_version,deleted_count)
 select 'automatic','running',$1,now()-interval '10 minutes',-1,7 from generate_series(1,21)`, filter)
	repairActivityCleanupRuns(f.ctx, f.db)
	repairActivityCleanupRuns(f.ctx, f.db)
	var closed int
	if err := f.db.QueryRow(f.ctx, "select count(*) from activity_cleanup_runs where status='failed' and deleted_count=7 and finished_at is not null and error_message=$1", errRetentionSuperseded.Error()).Scan(&closed); err != nil || closed != 21 {
		t.Fatalf("closed=%d err=%v", closed, err)
	}
	work := logCleanupStatements(defaultLogConfig(), logCleanupBatchSize)[:2]
	a, b := work[0].Label, work[1].Label
	f.execProject(t, `insert into app_logs(category,level,action,created_at) select case when i=0 then $1 else $2 end,'info','f05',now()-interval '5 years' from generate_series(0,$3::int)i`, a, b, logCleanupBatchSize)
	tx, err := f.db.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	if _, err = tx.Exec(f.ctx, "select 1 from app_logs where category=$1 for update", a); err != nil {
		t.Fatal(err)
	}
	conn, err := f.db.Acquire(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	result := newLogCleanupResult()
	if err = runLogBatches(f.ctx, conn, work, &result); err != nil {
		t.Fatal(err)
	}
	if err = measureLogBacklog(f.ctx, conn, work, &result); err != nil || !result.HasMore || result.RemainingCounts[a] != 1 || result.Deleted[b] != logCleanupBatchSize {
		t.Fatalf("result=%+v %v", result, err)
	}
}

func TestF05ServerSamplesEvidenceAndOrderIntegration(t *testing.T) {
	f := newTEST015ServerFixture(t)
	id := f.seedServer(t, "early.invalid:25565", "approved")
	other := f.seedServer(t, "late.invalid:25565", "approved")
	f.execProject(t, "update minecraft_servers set published_at=now()-interval '1 day' where id=$1", other)
	f.execProject(t, "update minecraft_servers set published_at=now() where id=$1", id)
	claim := minecraftServerProbeClaim{id: id}
	var public string
	if err := f.db.QueryRow(f.ctx, "select public_id,next_probe_at from minecraft_servers where id=$1", id).Scan(&public, &claim.nextProbeAt); err != nil {
		t.Fatal(err)
	}
	tx, err := f.db.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	if err = replaceMinecraftServerDeclarations(f.ctx, tx, id, []createServerModRequest{{ID: "declared"}}); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		sample := test015ProbeResult("early.invalid:25565")
		sample.Mods[0].ID = fmt.Sprintf("seen_%d", i)
		sample.ModListComplete = i == 3
		var failure error
		if i == 1 {
			failure = errors.New("offline")
		}
		if i >= 2 {
			sample.PlayersKnown = i == 3
			sample.PlayersOnline = 0
			sample.PlayersMax = 0
		}
		if err = persistMinecraftServerProbe(f.ctx, f.db, claim, sample, failure); err != nil {
			t.Fatal(err)
		}
		page := decodeTEST022Data[struct{ Items []minecraftServerListItem }](t, f.require(t, "", "GET", "/api/v1/servers?sort=published&direction=desc&limit=1", nil, 200))
		detail := decodeTEST022Data[minecraftServerDetail](t, f.require(t, "", "GET", "/api/v1/servers/"+public+"?modLimit=1", nil, 200))
		if len(page.Items) != 1 || page.Items[0].ID != public {
			t.Fatalf("published order %+v", page)
		}
		var observed *int
		if err = f.db.QueryRow(f.ctx, "select players_online from minecraft_server_status_samples where server_id=$1 order by id desc limit 1", id).Scan(&observed); err != nil {
			t.Fatal(err)
		}
		for _, players := range []*int{observed, page.Items[0].PlayersOnline, detail.PlayersOnline} {
			if i == 0 && (players == nil || *players != 3) || i == 3 && (players == nil || *players != 0) || (i == 1 || i == 2) && players != nil {
				t.Fatalf("sample %d counts=%v", i, players)
			}
		}
		if !detail.ModPage.HasMore || len(detail.Mods) != 1 || len(detail.DeclaredMods) != 1 {
			t.Fatalf("missing association page %+v", detail)
		}
		if i == 2 {
			f.execProject(t, `update minecraft_server_mod_evidence set observed_at=now()-interval '2 days' where source<>'manual'`)
			if err = persistMinecraftServerProbe(f.ctx, f.db, claim, sample, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	follow := decodeTEST022Data[minecraftServerDetail](t, f.require(t, "", "GET", "/api/v1/servers/"+public+"?modLimit=1&modOffset=1", nil, 200))
	if follow.ModPage.HasMore || len(follow.Mods) != 1 || follow.Mods[0].ID != "seen_3" {
		t.Fatalf("complete evidence %+v", follow.Mods)
	}
}

func TestF05RelatedReportsIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	tx, err := f.db.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	if _, err = tx.Exec(f.ctx, `create temp table reports(id bigint,public_id text,reason_code text,status text,reporter_id bigint,target_type text,target_public_id text,created_at timestamptz) on commit drop`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(f.ctx, `insert into reports select i,lpad(i::text,9,'0'),'spam','pending',$1,'mod','same',now() from generate_series(1,22)i`, f.userIDs[f.editor]); err != nil {
		t.Fatal(err)
	}
	page := func(url string) reportHistory {
		h, e := readReportHistory(httptest.NewRequest("GET", "/"+url, nil), tx, "000000001")
		if e != nil {
			t.Fatal(e)
		}
		return h
	}
	first := page("")
	if len(first.related) != 20 || first.relatedNext == "" {
		t.Fatal(first)
	}
	last := page("?relatedCursor=" + first.relatedNext)
	if len(last.related) != 1 || last.relatedNext != "" || last.related[0]["public_id"] != "000000002" {
		t.Fatal(last)
	}
}

func TestF05CommentModerationParentIntegration(t *testing.T) {
	f := newTEST038Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.reviewer], "comment.moderate")
	parent := f.comment(t, f.editor, f.modCode, "parent", "parent", "")
	reply := f.comment(t, f.otherEditor, f.modCode, "child", "child", parent.ID)
	f.execProject(t, `update comments set status='pending' where public_id=$1`, reply.ID)
	f.execProject(t, `update comments set status='deleted',deleted_at=now() where public_id=$1`, parent.ID)
	queue := decodeTEST022Data[struct{ Items []pendingCommentResponse }](t, f.require(t, f.reviewer, "GET", "/api/v1/admin/comments/pending", nil, 200))
	if len(queue.Items) != 1 || queue.Items[0].CanApprove || !queue.Items[0].CanReject || queue.Items[0].ApprovalReason != "PARENT_UNAVAILABLE" {
		t.Fatalf("queue %+v", queue)
	}
	path := "/api/v1/comments/" + reply.ID + "/review"
	f.require(t, f.reviewer, "PATCH", path, map[string]string{"status": "approved"}, 409)
	f.require(t, f.reviewer, "PATCH", path, map[string]string{"status": "rejected", "note": "parent removed"}, 200)
}

func TestF05PostResourceConflictIconsAndCoverIntegration(t *testing.T) {
	f := newTEST042Fixture(t)
	base := f.test013Fixture
	f.execProject(t, `update system_settings set value=jsonb_set(value,'{modContentSectionCreate}','true') where key=$1`, reviewConfigSettingKey)
	version := base.version(t, f.editor, "test013-mod", "F05 references")
	section := base.section(t, version.PublicID, base.builtin(t, "advancement"))
	resource := base.resource(t, version.PublicID, section.PublicID, "test013:ref", "minecraft.advancement", "advancement", map[string]any{})
	base.review(t, resource, f.editor, "approved")
	image := func(key string) (int64, string) {
		var id int64
		var public string
		if err := f.db.QueryRow(f.ctx, `insert into oss_files(bucket,endpoint,api_endpoint,use_cname,region,object_key,category,source,original_name,content_type,size_bytes,stored_sha256,raster_digest,uploader_id,status,scan_status)
 values($1,$2,$2,true,$3,$4,'profile','upload','file.png','image/png',120,repeat('1',64),repeat('1',64),$5,'active','clean') returning id,public_id`, f.cfg.Bucket, f.cfg.Endpoint, f.cfg.Region, key, f.userIDs[f.editor]).Scan(&id, &public); err != nil {
			t.Fatal(err)
		}
		return id, public
	}
	full, cover := image("f05/full.png")
	small, _ := image("f05/small.png")
	snapshot := f.snapshot("tutorial", "F05 resource")
	snapshot.Resources = []communityPostReference{{PublicID: resource.PublicID}}
	snapshot.CoverFileID = cover
	post := f.create(t, f.editor, snapshot)
	f.review(t, post, "approved")
	for _, name := range []string{"small", "full"} {
		var preview any = small
		if name == "full" {
			preview = nil
		}
		f.execProject(t, `update mod_resource_version_details set icon_small_file_id=$2,icon_file_id=$3 where resource_id=(select id from catalog_entities where public_id=$1)`, resource.PublicID, preview, full)
		got := f.detail(t, "", post.ID)
		if len(got.Resources) != 1 {
			t.Fatal(got.Resources)
		}
		url := got.Resources[0].IconURL
		if url != catalogResourceAssetURL(resource.PublicID, "icon-small", version.PublicID) {
			t.Fatal(url)
		}
		w := httptest.NewRecorder()
		f.server.ServeHTTP(w, httptest.NewRequest("GET", url, nil))
		if w.Code != 307 || !strings.Contains(w.Header().Get("Location"), name+".png") {
			t.Fatalf("icon %s %d %s", name, w.Code, w.Body.String())
		}
	}
	snapshot.Title = "Reference to withdraw"
	pending := f.create(t, f.editor, snapshot)
	f.execProject(t, `update catalog_entities set archived_at=now() where public_id=$1`, resource.PublicID)
	raw := f.require(t, f.reviewer, "PATCH", "/api/v1/content-revisions/"+pending.RevisionID, map[string]string{"status": "approved"}, 409)
	if !strings.Contains(string(raw), "COMMUNITY_REFERENCE_CHANGED") {
		t.Fatal(string(raw))
	}
	f.review(t, pending, "rejected")
	f.execProject(t, "delete from system_settings where key='oss.aliyun'")
	before := f.server.coverFailures.Load()
	got := f.detail(t, "", post.ID)
	if got.Title != "F05 resource" || got.CoverURL != "" || got.PublishedRevisionID != post.RevisionID || len(got.Resources) != 1 || !got.Resources[0].Unavailable || f.server.coverFailures.Load() != before+1 {
		t.Fatalf("detail %+v", got)
	}
}

func TestF05LogCursorAndEffectiveHistoryIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	s := f.origin.Config.Handler.(*Server)
	uid := f.userIDs[f.editor]
	grantTEST044Permissions(t, f.ctx, f.db, uid, "favorite.modpack_export.view_own")
	entry := makeLogShareEntry("file.log", "text/plain", strings.Repeat("a", maxLogShareChunkRunes+10))
	share, err := s.persistReadyLogShare(f.ctx, uid, "paste", 0, "F05", "", time.Now().Add(time.Hour), map[string]int{}, []logShareEntryWrite{entry})
	if err != nil {
		t.Fatal(err)
	}
	code := share["publicCode"].(string)
	path := "/api/v1/log-shares/s/" + code + "/entries/0/content"
	first := decodeTEST022Data[logShareChunkPage](t, f.require(t, "", "GET", path, nil, 200))
	if first.NextCursor == "" {
		t.Fatal("missing cursor")
	}
	f.execProject(t, `update log_share_entries set checksum=repeat('b',64) where log_share_id=(select id from log_shares where public_code=$1)`, code)
	f.require(t, "", "GET", path+"?cursor="+first.NextCursor, nil, 409)
	f.execProject(t, `update log_shares set created_at=now()-interval '2 days',expires_at=now()-interval '1 day' where public_code=$1`, code)
	task := "f05export"
	insertTEST034ExportTask(t, f.ctx, f.db, uid, task)
	f.execProject(t, `with result as(insert into oss_files(object_key,category,source,original_name,content_type,size_bytes,uploader_id,status,scan_status)
 values('f05/result','profile','favorite_modpack_export','result.mrpack','application/zip',120,$1,'active','clean') returning id)
 update favorite_modpack_export_tasks set result_file_id=(select id from result),result_sha256=repeat('1',64),status='ready',expires_at=now()-interval '1 day' where public_id=$2`, uid, task)
	for _, endpoint := range []string{"/api/v1/log-shares/me?includeTotal=true&", "/api/v1/users/me/modpack-exports?"} {
		for _, status := range []string{"expired", "ready"} {
			page := decodeTEST022Data[struct {
				Items []struct{ Status string }
				Total *int
			}](t, f.require(t, f.editor, "GET", endpoint+"status="+status, nil, 200))
			if status == "ready" && len(page.Items) != 0 || status == "expired" && (len(page.Items) != 1 || page.Items[0].Status != "expired") || page.Total != nil && *page.Total != len(page.Items) {
				t.Fatalf("%s %s %+v", endpoint, status, page)
			}
		}
	}
	raw := f.require(t, f.editor, "GET", "/api/v1/users/me/modpack-exports/"+task+"?statusOnly=1", nil, 200)
	if !strings.Contains(string(raw), `"status":"expired"`) {
		t.Fatal(string(raw))
	}
}

func TestF05ActivityWindowAndTransientRetryIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	user := f.userIDs[f.editor]
	grantTEST044Permissions(t, f.ctx, f.db, user, "activity.read")
	start := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	f.execProject(t, `insert into user_activity_events(user_id,action_id,object_type_id,occurred_at) select $1,$2,$3,t from unnest($4::timestamptz[])t`, user, activity.ActionEdit, activity.ObjectUser, []time.Time{start, end.Add(-time.Microsecond), end, end, end.Add(time.Microsecond)})
	raw := f.require(t, f.editor, "GET", "/api/v1/admin/activity?from=2024-01-01T08:00:00%2B08:00&to=2024-01-01T01:00:00Z", nil, 200)
	events := decodeTEST022Data[struct{ Items []map[string]any }](t, raw)
	filter := normalizedActivityCleanupFilter{From: &start, To: &end, SnapshotBefore: end.Add(time.Hour), BatchSize: 10}
	where, args := activityCleanupWhere(filter, 1)
	var count int
	if err := f.db.QueryRow(f.ctx, "select count(*) from user_activity_events event where "+where, args...).Scan(&count); err != nil || count != 2 || len(events.Items) != count {
		t.Fatalf("cleanup=%d visible=%d err=%v", count, len(events.Items), err)
	}
	f.execProject(t, `insert into system_settings(key,value) values($1,'{}') on conflict(key) do update set value=excluded.value`, activityRetentionSettingKey)
	data, _ := json.Marshal(filter)
	f.execProject(t, `insert into activity_cleanup_runs(source,status,filters,started_at,policy_version,deleted_count)
 select 'automatic','running',$1,now()-interval '4 minutes',revision,1 from system_settings where key=$2`, data, activityRetentionSettingKey)
	f.execProject(t, `create function deny_f05_cleanup() returns trigger language plpgsql as $$begin raise exception 'retry deletion';end$$;create trigger fail_batch before delete on user_activity_events for each statement execute function deny_f05_cleanup()`)
	repairActivityCleanupRuns(f.ctx, f.db)
	var delayed bool
	if err := f.db.QueryRow(f.ctx, "select status='running' and retry_after>now() and deleted_count=1 from activity_cleanup_runs where source='automatic'").Scan(&delayed); err != nil || !delayed {
		t.Fatal("cleanup was not rescheduled", err)
	}
	f.execProject(t, `drop trigger fail_batch on user_activity_events;update activity_cleanup_runs set retry_after=now()-interval '1 minute'`)
	repairActivityCleanupRuns(f.ctx, f.db)
	if err := f.db.QueryRow(f.ctx, `select deleted_count from activity_cleanup_runs where source='automatic' and status='completed'`).Scan(&count); err != nil || count != 3 {
		t.Fatal(count, err)
	}
}

func TestF05TemplateCorrectionIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.reviewer], "notification.template.manage")
	path := "/api/v1/admin/config/notifications"
	current := decodeTEST022Data[notificationTemplateConfig](t, f.require(t, f.reviewer, "GET", path, nil, 200))
	change := current.Templates[0]
	version := change.Version
	change.Translations = map[string]localizedNotificationTemplate{"en_US": {Title: "F05 alias", Body: "Corrected text"}}
	save := func(want int) {
		f.require(t, f.reviewer, "PUT", path, notificationTemplateConfig{Templates: []notificationTemplateDefinition{change}}, want)
	}
	save(200)
	read := func(title string, version int) {
		stored := decodeTEST022Data[notificationTemplateConfig](t, f.require(t, f.reviewer, "GET", path, nil, 200))
		rendered, err := renderNotificationTemplateForLocale(stored, "en-US", change.Code, nil)
		if err != nil || rendered.Title != title || rendered.Version != version {
			t.Fatalf("%+v %v", rendered, err)
		}
	}
	read("F05 alias", version+1)
	change.Version++
	change.Translations["en-US"] = localizedNotificationTemplate{"Other text", "Other body"}
	save(409)
	raw, _ := json.Marshal(notificationTemplateConfig{Templates: []notificationTemplateDefinition{change}})
	f.execProject(t, "update system_settings set value=$1 where key=$2", raw, notificationTemplatesSettingKey)
	f.require(t, f.reviewer, "GET", path, nil, 409)
	delete(change.Translations, "en_US")
	save(200)
	read("Other text", version+2)
}

func TestF05CollectionScaleIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	uid := f.userIDs[f.editor]
	from := 1
	for _, size := range []int{64, 1024} {
		f.execProject(t, `with added as (
          insert into currencies(code,name) select 'f05_'||lpad(i::text,5,'0'),'Window' from generate_series($1::int,$2::int)i returning id,code)
          insert into currency_reward_claims(user_id,currency_id,operation_key,transaction_type,reference_type,reference_key,metadata,amount,remaining)
          select $3,id,code,'reward','test',code,'{}',1,1 from added`, from, size, uid)
		f.execProject(t, `with added as (
          insert into shop_items(code,item_type,name,price_currency_id,price_amount,created_at,translations)
          select 'f05_'||lpad(i::text,5,'0'),'profile_background','Window',(select id from currencies where code='diamond'),1,'2025-01-01','{"en-US":{"name":"Window"}}'
          from generate_series($1::int,$2::int)i returning id)
          insert into user_inventory(user_id,shop_item_id,quantity) select $3,id,1 from added`, from, size, uid)
		f.execProject(t, `with added as (
          insert into users(username,email,password_hash) select 'f05-scale-'||n,'f05-scale-'||n||'@example.invalid','fixture'
          from generate_series($1::int,$2::int)n returning id)
          insert into project_editor_assignments(target_route_id,user_id)
          select route.id,added.id from public_routes route,added where route.entity_type='mod' and route.internal_id=$3`, from, size, f.modID)
		f.execProject(t, `with added as (
          insert into creators(kind,name,normalized_name,review_status) select 'author','f05-scale-'||n,'f05-scale-'||n,'approved'
          from generate_series($1::int,$2::int)n returning id)
          insert into content_creator_bindings(subject_type,subject_id,creator_id,status) select 'mod',$3,id,'approved' from added`, from, size, f.modID)
		f.execProject(t, `with added as (
          insert into content_revisions(entity_type,entity_id,aggregate_type,aggregate_key,revision_no,snapshot,snapshot_hash,created_by)
          select 'mod',$3,'mod',$4,n,'{}','synthetic',u.id from generate_series($1::int,$2::int)n join users u on u.username='f05-scale-'||n
          returning id,created_by)
          insert into change_requests(entity_type,entity_id,aggregate_type,aggregate_key,proposed_revision_id,status,submitted_by,resolved_at)
          select 'mod',$3,'mod',$4,id,'approved',created_by,now() from added`, from, size, f.modID, f.modCode)
		var route int64
		if err := f.db.QueryRow(f.ctx, "select id from public_routes where entity_type='mod' and internal_id=$1", f.modID).Scan(&route); err != nil {
			t.Fatal(err)
		}
		for _, state := range []string{"cold", "warm"} {
			var plans []struct {
				Plan struct {
					Hits  int `json:"Shared Hit Blocks"`
					Reads int `json:"Shared Read Blocks"`
				}
				MS float64 `json:"Execution Time"`
			}
			if err := f.db.QueryRow(f.ctx, "explain (analyze,buffers,format json) select edit_count from metric_editor_summary($1)", route).Scan(&plans); err != nil || len(plans) != 1 {
				t.Fatal(err)
			}
			t.Logf("edits=%d %s summary %.3fms shared hits=%d reads=%d", size, state, plans[0].MS, plans[0].Plan.Hits, plans[0].Plan.Reads)
		}
		from = size + 1
		for _, test := range []struct {
			path  string
			pages map[string]string
		}{
			{"shop/items?limit=20", map[string]string{"items": ""}},
			{"economy/currencies?limit=20", map[string]string{"items": ""}},
			{"users/me/economy?balanceLimit=20&inventoryLimit=20&pendingLimit=20", map[string]string{"balances": "balancePage", "inventory": "inventoryPage", "pendingCurrency": "pendingPage"}},
			{"content-metrics/" + f.modCode + "?editorLimit=20&developerLimit=20", map[string]string{"editors": "editorPage", "developers": "developerPage"}},
		} {
			var raw []byte
			before := f.db.Stat()
			allocs := testing.AllocsPerRun(3, func() { raw = f.require(t, f.editor, "GET", "/api/v1/"+test.path, nil, 200) })
			if len(raw) > collectionResponseBytes {
				t.Fatalf("oversized %s: %d bytes", test.path, len(raw))
			}
			data := decodeTEST022Data[map[string]json.RawMessage](t, raw)
			for key, meta := range test.pages {
				var rows []json.RawMessage
				var pending map[string]string
				var page collectionWindow
				if meta == "" {
					page = decodeTEST022Data[collectionWindow](t, raw)
				} else if err := json.Unmarshal(data[meta], &page); err != nil {
					t.Fatal(err)
				}
				if key == "pendingCurrency" {
					if err := json.Unmarshal(data[key], &pending); err != nil {
						t.Fatal(err)
					}
				} else if err := json.Unmarshal(data[key], &rows); err != nil {
					t.Fatal(err)
				}
				if len(rows)+len(pending) != 20 || !page.HasMore || page.NextOffset != 20 || page.Limit != 20 {
					t.Fatalf("size=%d %s returned %d entries with page %+v", size, key, len(rows)+len(pending), page)
				}
			}
			if _, ok := test.pages["editors"]; ok {
				metrics := decodeTEST022Data[contentMetricsResponse](t, raw)
				if metrics.EditCount != int64(size) || len(metrics.RecentEditors) != 8 {
					t.Fatalf("%d edits and %d recent editors at %d", metrics.EditCount, len(metrics.RecentEditors), size)
				}
			}
			after := f.db.Stat()
			t.Logf("rows=%d %s bytes=%d allocations/run=%.0f pool acquires=%d elapsed acquiring=%s held after=%d", size, test.path, len(raw), allocs, after.AcquireCount()-before.AcquireCount(), after.AcquireDuration()-before.AcquireDuration(), after.AcquiredConns())
		}
	}
}

func TestF05ShopLookupRollbackIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	uid := f.userIDs[f.editor]
	grantTEST044Permissions(t, f.ctx, f.db, uid, "shop.use", "shop.profile_background.use", "shop.project_heat_boost.use")
	f.execProject(t, `insert into user_inventory(user_id,shop_item_id,quantity) select $1,id,1 from shop_items where code in ('profile_background','project_heat_boost')`, uid)
	const path = "/api/v1/users/me/shop/use"
	// Break only the effect lookup in this private fixture after the receipt is reserved.
	for _, test := range []struct {
		breakSQL, restoreSQL string
		request              shopUseRequest
		missingStatus        int
	}{
		{"alter table oss_files rename column raster_digest to unavailable_digest", "alter table oss_files rename column unavailable_digest to raster_digest",
			shopUseRequest{ItemCode: "profile_background", IdempotencyKey: newExportID(), FileID: randomCatalogPublicID()}, 400},
		{"alter table mods rename column review_status to unavailable_status", "alter table mods rename column unavailable_status to review_status",
			shopUseRequest{ItemCode: "project_heat_boost", IdempotencyKey: newExportID(), TargetType: "mod", TargetID: f.modCode}, 404},
	} {
		f.execProject(t, test.breakSQL)
		raw := f.require(t, f.editor, "POST", path, test.request, 503)
		if !strings.Contains(string(raw), "SHOP_LOOKUP_UNAVAILABLE") {
			t.Fatal(string(raw))
		}
		f.execProject(t, test.restoreSQL)
		if test.request.TargetID != "" {
			test.request.TargetID = randomCatalogPublicID()
		}
		f.require(t, f.editor, "POST", path, test.request, test.missingStatus)
	}
	var stock, receipts int
	if err := f.db.QueryRow(f.ctx, `select (select sum(quantity) from user_inventory where user_id=$1),
    (select count(*) from economy_operation_receipts where user_id=$1)`, uid).Scan(&stock, &receipts); err != nil || stock != 2 || receipts != 0 {
		t.Fatalf("stock=%d receipts=%d err=%v", stock, receipts, err)
	}
}

func TestF05DraftQuotaAfterTargetDeletionIntegration(t *testing.T) {
	f := newTEST015ServerFixture(t)
	user := f.userIDs[f.editor]
	a, b := f.seedServer(t, "a.invalid:25565", "pending"), f.seedServer(t, "b.invalid:25565", "pending")
	f.execProject(t, `insert into user_drafts(user_id,draft_key,project_key,kind,edit_url,payload,review_target_type,review_target_id,submitted_status,submitted_at,expires_at,completion_key)
      select $1,public_id,public_id,'server','/edit','{}','server',id,'pending',now(),now()+interval '1 day','server:'||public_id from minecraft_servers where id in ($2,$3)`, user, a, b)
	f.execProject(t, `insert into user_drafts(user_id,draft_key,project_key,kind,edit_url,payload,review_target_type,review_target_id,submitted_status,submitted_at,expires_at)
      select user_id,draft_key,project_key,kind,edit_url,payload,review_target_type,review_target_id,submitted_status,submitted_at,expires_at from user_drafts where review_target_id=$1`, a)
	check := func(count int64) {
		t.Helper()
		tx, err := f.db.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(f.ctx)
		policy := userDraftQuotaPolicy{MaximumActive: 2, MaximumCompleted: count, MaximumBytes: 1024}
		if err = enforceUserDraftQuota(f.ctx, tx, user, "third", json.RawMessage(`{}`), true, policy); !errors.Is(err, errUserDraftCountQuota) {
			t.Fatalf("lost completion at limit %d: %v", count, err)
		}
		policy.MaximumCompleted++
		if err = enforceUserDraftQuota(f.ctx, tx, user, "third", json.RawMessage(`{}`), true, policy); err != nil {
			t.Fatal(err)
		}
	}
	check(2)
	f.execProject(t, "delete from minecraft_servers where id in ($1,$2)", a, b)
	check(2)
	f.execProject(t, "update user_drafts set expires_at=now()-interval '1 second' where user_id=$1 and draft_key=(select draft_key from user_drafts where user_id=$1 group by draft_key having count(*)=2)", user)
	check(1)
}

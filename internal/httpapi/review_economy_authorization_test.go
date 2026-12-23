package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/database"
	"mcmods-cn-backend/internal/querycache"
)

func TestReviewEconomyIdempotencyKey(t *testing.T) {
	for _, tc := range []struct{ head, body, key, code string }{
		{"", "", "", "IDEMPOTENCY_KEY_REQUIRED"}, {"a", "b", "", "IDEMPOTENCY_KEY_INVALID"},
		{" a ", "a", "a", ""}, {"", "receipt-1", "receipt-1", ""}, {"", "x y", "", "IDEMPOTENCY_KEY_INVALID"},
		{"", strings.Repeat("x", 129), "", "IDEMPOTENCY_KEY_INVALID"},
	} {
		req := httptest.NewRequest("POST", "/", nil)
		if tc.head != "" {
			req.Header.Set("Idempotency-Key", tc.head)
		}
		w := httptest.NewRecorder()
		key, ok := economyIdempotencyKey(w, req, tc.body)
		if key != tc.key || ok != (tc.code == "") || !strings.Contains(w.Body.String(), tc.code) {
			t.Fatalf("key=%q, valid=%v, response=%s", key, ok, w.Body)
		}
	}
}

func TestReviewEmailCodeLimitedBeforeAccountRead(t *testing.T) {
	s := &Server{cache: querycache.New(config.RedisConfig{})}
	defer s.cache.Close()
	if !s.emailCodeRateLimit(context.Background(), "limited@example.invalid", "register", "", "").Allowed {
		t.Fatal("first challenge rejected")
	}
	req := httptest.NewRequest("POST", "/", strings.NewReader(`{"email":"limited@example.invalid","purpose":"register"}`))
	w := httptest.NewRecorder()
	s.requestEmailCode(w, req)
	if w.Code != 429 || w.Header().Get("Retry-After") != "30" {
		t.Fatalf("rate limited HTTP %d %s", w.Code, w.Body)
	}
}

func TestReviewEconomyReceiptsSurviveRetryAndConcurrency(t *testing.T) {
	f := newTEST013Fixture(t)
	sender := f.userIDs[f.editor]
	grantTEST044Permissions(t, f.ctx, f.db, sender, "economy.transfer", "shop.purchase")
	var currency int64
	if err := f.db.QueryRow(f.ctx, `update currencies set transfer_tax_bps=1000 where code='diamond' returning id`).Scan(&currency); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(f.ctx, `insert into user_currency_balances(user_id,currency_id,balance) values($1,$2,5000)`, sender, currency); err != nil {
		t.Fatal(err)
	}
	var oldName string
	if err := f.db.QueryRow(f.ctx, `select username from users where id=$1`, f.userIDs[f.otherEditor]).Scan(&oldName); err != nil {
		t.Fatal(err)
	}
	const transfer = "/api/v1/users/me/economy/transfer"
	const purchase = "/api/v1/users/me/shop/purchase"
	body := map[string]any{"recipient": oldName, "currency": "diamond", "amount": 100, "idempotencyKey": "stable-confirmation"}
	first := auditCompletionAsyncJSON(f, f.editor, "POST", transfer, body)
	second := auditCompletionAsyncJSON(f, f.editor, "POST", transfer, body)
	var receipt map[string]any
	for _, out := range []<-chan auditCompletionHTTPResult{first, second} {
		result := <-out
		if result.status != 200 || result.err != nil {
			t.Fatalf("HTTP %d %s %v", result.status, result.raw, result.err)
		}
		data := decodeTEST022Data[map[string]any](t, result.raw)
		if receipt != nil && !reflect.DeepEqual(receipt, data) {
			t.Fatalf("different receipts %v %v", receipt, data)
		}
		receipt = data
	}
	assertTEST044TransferLedger(t, f.ctx, f.db, currency, 2)
	body["idempotencyKey"] = "next-confirmation"
	f.require(t, f.editor, "POST", transfer, body, 200)
	assertTEST044TransferLedger(t, f.ctx, f.db, currency, 4)
	if _, err := f.db.Exec(f.ctx, `update users set username='renamed_target',status='disabled' where id=$1`, f.userIDs[f.otherEditor]); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(f.ctx, `update currencies set transfer_tax_bps=0 where id=$1`, currency); err != nil {
		t.Fatal(err)
	}
	body["idempotencyKey"] = "stable-confirmation"
	body["recipient"] = strings.ToUpper(oldName)
	if replay := decodeTEST022Data[map[string]any](t, f.require(t, f.editor, "POST", transfer, body, 200)); !reflect.DeepEqual(replay, receipt) {
		t.Fatalf("saved receipt %v, got %v", receipt, replay)
	}
	body["amount"] = 101
	if !bytes.Contains(f.require(t, f.editor, "POST", transfer, body, 409), []byte("IDEMPOTENCY_KEY_CONFLICT")) {
		t.Fatal("conflicting transfer accepted")
	}
	item := map[string]any{"itemCode": "project_heat_boost", "quantity": 1, "idempotencyKey": "stable-confirmation"}
	if !bytes.Contains(f.require(t, f.editor, "POST", purchase, item, 409), []byte("IDEMPOTENCY_KEY_CONFLICT")) {
		t.Fatal("cross-operation key accepted")
	}
	if _, err := f.db.Exec(f.ctx, `update shop_items set price_currency_id=$1,price_amount=5,purchase_permission='' where code='project_heat_boost'`, currency); err != nil {
		t.Fatal(err)
	}
	item["idempotencyKey"] = "purchase-confirmation"
	first = auditCompletionAsyncJSON(f, f.editor, "POST", purchase, item)
	second = auditCompletionAsyncJSON(f, f.editor, "POST", purchase, item)
	var bought map[string]any
	for _, out := range []<-chan auditCompletionHTTPResult{first, second} {
		r := <-out
		if r.status != 200 || r.err != nil {
			t.Fatalf("purchase HTTP %d %s %v", r.status, r.raw, r.err)
		}
		bought = decodeTEST022Data[map[string]any](t, r.raw)
	}
	if _, err := f.db.Exec(f.ctx, `update shop_items set status='disabled' where code='project_heat_boost'`); err != nil {
		t.Fatal(err)
	}
	if replay := decodeTEST022Data[map[string]any](t, f.require(t, f.editor, "POST", purchase, item, 200)); !reflect.DeepEqual(replay, bought) {
		t.Fatalf("saved inventory receipt=%v got=%v", bought, replay)
	}
	var purchases int
	if err := f.db.QueryRow(f.ctx, `select count(*) from shop_purchases where user_id=$1`, sender).Scan(&purchases); err != nil || purchases != 1 {
		t.Fatalf("purchases=%d err=%v", purchases, err)
	}
}

func TestReviewLoginAndOAuthCollisions(t *testing.T) {
	f := newTEST013Fixture(t)
	s := f.origin.Config.Handler.(*Server)
	var email string
	if err := f.db.QueryRow(f.ctx, `select email from users where id=$1`, f.userIDs[f.editor]).Scan(&email); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(f.ctx, `update users set username=$1 where id=$2`, email, f.userIDs[f.otherEditor]); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.findUserForLogin(f.ctx, email, ""); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("ambiguous account=%v", err)
	}
	for kind, id := range map[string]int64{"email": f.userIDs[f.editor], "username": f.userIDs[f.otherEditor]} {
		got, _, err := s.findUserForLogin(f.ctx, email, kind)
		if err != nil || got.ID != id {
			t.Fatalf("%s account %d %v", kind, got.ID, err)
		}
	}
	profile := oauthProviderProfile{Provider: "github", Username: strings.Repeat("a", 80), ProviderUserID: "9182736"}
	occupied := "github_" + strings.Repeat("a", 25)
	if _, err := f.db.Exec(f.ctx, `update users set username=$1 where id=$2`, occupied, f.userIDs[f.reviewer]); err != nil {
		t.Fatal(err)
	}
	user, err := s.bindOAuth(f.ctx, profile, clientLocation{}, 0, 0, true)
	if err != nil || user.ID == f.userIDs[f.reviewer] || user.Username == occupied || strings.Contains(user.Username, profile.ProviderUserID) || !strings.HasPrefix(user.Username, "player_") || validateUsername(user.Username) != nil {
		t.Fatalf("OAuth created %+v, err=%v", user, err)
	}
	again, err := s.bindOAuth(f.ctx, profile, clientLocation{}, 0, 0, true)
	if err != nil || again.ID != user.ID {
		t.Fatalf("repeated OAuth account=%d err=%v", again.ID, err)
	}
}

func TestReviewDirectMessageSerializesWithBlocking(t *testing.T) {
	f := newTEST022Fixture(t, false)
	conversation := f.start(t, 0, f.editor, f.otherEditor)
	tx, err := f.db.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	a, b := f.userIDs[f.editor], f.userIDs[f.otherEditor]
	if err = lockUserRelationshipPairTx(f.ctx, tx, a, b); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(f.ctx, `insert into user_blocks(blocker_id,blocked_id) values($1,$2)`, b, a); err != nil {
		t.Fatal(err)
	}
	send := auditCompletionAsyncJSON(f.test013Fixture, f.editor, "POST", "/api/v1/messages/conversations/"+conversation, map[string]string{"idempotencyKey": newExportID(), "body": "blocked"})
	start := auditCompletionAsyncJSON(f.test013Fixture, f.editor, "POST", "/api/v1/messages/conversations", map[string]string{"userId": f.publicIDs[f.otherEditor]})
	auditCompletionAwaitLocks(t, f.test013Fixture, 2)
	if err = tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	for _, ch := range []<-chan auditCompletionHTTPResult{send, start} {
		r := <-ch
		if r.err != nil || r.status != 403 {
			t.Fatalf("blocked HTTP %d %s %v", r.status, r.raw, r.err)
		}
	}
	var messages, outbox int
	if err = f.db.QueryRow(f.ctx, `select (select count(*) from direct_messages),(select count(*) from nats_outbox where aggregate_type='direct_message')`).Scan(&messages, &outbox); err != nil || messages != 0 || outbox != 0 {
		t.Fatalf("messages/outbox=%d/%d %v", messages, outbox, err)
	}
}

func TestReviewAccountMutationRechecksRevocationAfterLock(t *testing.T) {
	f := newTEST013Fixture(t)
	id := f.userIDs[f.reviewer]
	grantTEST044Permissions(t, f.ctx, f.db, id, "user.write")
	var public string
	if err := f.db.QueryRow(f.ctx, `select public_id from users where id=$1`, f.userIDs[f.editor]).Scan(&public); err != nil {
		t.Fatal(err)
	}
	tx, err := f.db.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	if _, err = tx.Exec(f.ctx, `select id from users where id=$1 for update`, f.userIDs[f.editor]); err != nil {
		t.Fatal(err)
	}
	result := auditCompletionAsyncJSON(f, f.reviewer, "PUT", "/api/v1/admin/users/"+public+"/status", map[string]string{"status": "disabled"})
	auditCompletionAwaitLocks(t, f, 1)
	if _, err = tx.Exec(f.ctx, `update auth_sessions set revoked_at=now() where user_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	if r := <-result; r.err != nil || r.status != 401 {
		t.Fatalf("revoked writer HTTP %d %s %v", r.status, r.raw, r.err)
	}
	var status string
	if err = f.db.QueryRow(f.ctx, `select status from users where id=$1`, f.userIDs[f.editor]).Scan(&status); err != nil || status != "active" {
		t.Fatalf("target status %s %v", status, err)
	}
}

func TestReviewProjectVisibilityInvalidatesAssignedEditor(t *testing.T) {
	f := newTEST013Fixture(t)
	user := f.userIDs[f.denied]
	redis := miniredis.RunT(t)
	cacheConfig := config.RedisConfig{Enabled: true, Addr: redis.Addr(), Prefix: "review", Namespace: "project-acl", RBACCacheEnabled: true, RBACCacheTTL: time.Hour}
	first := &Server{db: f.db, cache: querycache.New(cacheConfig)}
	second := &Server{db: f.db, cache: querycache.New(cacheConfig)}
	defer first.cache.Close()
	defer second.cache.Close()
	s := first
	if _, err := f.db.Exec(f.ctx, `insert into project_editor_assignments(target_route_id,user_id)
		select id,$1 from public_routes where entity_type='mod' and internal_id=$2`, user, f.modID); err != nil {
		t.Fatal(err)
	}
	before, err := readPermissionVersions(f.ctx, f.db, user)
	if err != nil {
		t.Fatal(err)
	}
	_, rules, err := s.resolveUserRootPermissions(f.ctx, user)
	if err != nil || !permissionRulesAllow(rules, "project.edit."+f.modCode) {
		t.Fatalf("initial rules=%v error=%v", rules, err)
	}
	tx, err := f.db.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	if err = s.moderationHideTarget(f.ctx, tx, "mod", f.modCode); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	after, err := readPermissionVersions(f.ctx, f.db, user)
	if err != nil || after.ProjectACL != before.ProjectACL+1 {
		t.Fatalf("versions %v -> %v err=%v", before, after, err)
	}
	_, rules, err = second.resolveUserRootPermissions(f.ctx, user)
	if err != nil || permissionRulesAllow(rules, "project.edit."+f.modCode) {
		t.Fatalf("permission after hiding=%v error=%v", rules, err)
	}
}

func TestReviewGovernanceRefundsHeldBountyExactlyOnce(t *testing.T) {
	f := newTEST042Fixture(t)
	f.reviewPolicy(t, false)
	currency := f.seedMoney(t)
	post := f.snapshot("discussion", "Governance refund")
	post.BountyCurrency = "test042"
	post.BountyAmount = 100
	item := f.create(t, f.editor, post)
	f.balance(t, f.editor, currency, 900)
	tx, err := f.db.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	s := f.origin.Config.Handler.(*Server)
	if err = s.moderationHideTarget(f.ctx, tx, "discussion", item.ID); err != nil {
		t.Fatal(err)
	}
	refund := auditCompletionAsyncJSON(f.test013Fixture, f.editor, "POST", "/api/v1/community/posts/"+item.ID+"/self-solved", nil)
	auditCompletionAwaitLocks(t, f.test013Fixture, 1)
	if err = tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	if r := <-refund; r.err != nil || r.status != 404 {
		t.Fatalf("hidden post self settlement %d %s %v", r.status, r.raw, r.err)
	}
	f.balance(t, f.editor, currency, 1000)
	var count int
	var state string
	if err = f.db.QueryRow(f.ctx, `select b.status,(select count(*) from currency_transactions where reference_key=p.public_id and transaction_type='question_bounty_refund') from community_post_bounties b join community_posts p on p.id=b.post_id where p.public_id=$1`, item.ID).Scan(&state, &count); err != nil || count != 1 || state != "refunded" {
		t.Fatalf("refund %s count=%d error=%v", state, count, err)
	}
}

func TestReviewForcedModerationAcrossCatalogAndCreatorWrites(t *testing.T) {
	f := newTEST013Fixture(t)
	server := f.origin.Config.Handler.(*Server)
	id := f.userIDs[f.editor]
	grantTEST044Permissions(t, f.ctx, f.db, id, "content.write", "content.no-review", "creator.edit", "creator.create")
	raw, err := json.Marshal(reviewConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.db.Exec(f.ctx, `update system_settings set value=$2 where key=$1`, reviewConfigSettingKey, raw); err != nil {
		t.Fatal(err)
	}
	submit := func(method, route string, body any, force bool, expected int) map[string]any {
		t.Helper()
		req := httptest.NewRequest(method, route, bytes.NewReader(catalogJSON(body)))
		req.Header.Set("Authorization", "Bearer "+f.editor)
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(context.WithValue(f.ctx, antiAbuseModerationContextKey, force))
		w := httptest.NewRecorder()
		server.ServeHTTP(w, req)
		if w.Code != expected {
			t.Fatalf("%s %s HTTP %d %s", method, route, w.Code, w.Body)
		}
		result := decodeTEST022Data[map[string]any](t, w.Body.Bytes())
		if force && result["reviewStatus"] != "pending" {
			t.Fatalf("forced moderation bypassed: %v", result)
		}
		return result
	}
	for _, op := range []string{"create", "edit", "delete"} {
		edit := catalogRecipeTypeEdit{CanonicalID: "review:forced_" + op, catalogEditBase: catalogEditBase{DefaultLocale: "en-US", Localizations: []catalogLocalizationEdit{{Locale: "en-US", Name: "original"}}}}
		created := submit("POST", "/api/v1/recipe-types", edit, op == "create", 202)
		entity := created["objectPublicId"].(string)
		if op != "create" {
			base := created["revisionId"].(string)
			if op == "edit" {
				edit.BaseRevisionID = &base
				edit.Localizations[0].Name = "changed"
				submit("PUT", "/api/v1/recipe-types/"+entity, edit, true, 202)
			} else {
				submit("DELETE", "/api/v1/recipe-types/"+entity, map[string]string{"baseRevisionId": base, "reason": "archived"}, true, 202)
			}
		}
		currentRevision := ""
		if op != "create" {
			currentRevision = created["revisionId"].(string)
		}
		var state string
		var sameBase bool
		if err = f.db.QueryRow(f.ctx, `select status,coalesce((select public_id from content_revisions where id=published_revision_id),'')=$2 from catalog_entities where public_id=$1`, entity, currentRevision).Scan(&state, &sameBase); err != nil || !sameBase || op != "create" && state != "active" {
			t.Fatalf("catalog %s %s same base=%v err=%v", op, state, sameBase, err)
		}
	}
	for _, op := range []string{"create", "edit"} {
		body := creatorSnapshot{Kind: "author", Name: "Forced author " + op, DescriptionMarkdown: "Original description", DefaultLocale: "en-US", Localizations: []creatorLocalizationEdit{{Locale: "en-US", ContentMarkdown: "Original description"}}}
		created := submit("POST", "/api/v1/creators", body, op == "create", 201)
		if op == "edit" {
			body.Name = "Changed Author"
			submit("PUT", "/api/v1/creators/"+created["publicId"].(string), struct {
				creatorSnapshot
				BaseRevisionID string `json:"baseRevisionId"`
			}{body, created["revisionId"].(string)}, true, 200)
		}
		var name, status string
		if err = f.db.QueryRow(f.ctx, `select name,review_status from creators where public_id=$1`, created["publicId"]).Scan(&name, &status); err != nil || name != "Forced author "+op || op == "create" && status != "pending" {
			t.Fatalf("creator %s %s %s %v", op, name, status, err)
		}
	}
}

func TestReviewModContentRevocationAfterAggregateLock(t *testing.T) {
	f := newTEST013Fixture(t)
	version := f.version(t, f.editor, "test013-mod", "Owned current permission check")
	id := f.userIDs[f.editor]
	for _, tc := range []struct {
		code     string
		expected int
	}{{"content.no-review", 200}, {"project.edit." + f.modCode, 403}} {
		if tc.expected == 200 {
			grantTEST044Permissions(t, f.ctx, f.db, id, tc.code)
		}
		tx, err := f.db.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(f.ctx)
		if err = lockContentAggregateTx(f.ctx, tx, modContentAggregateVersion, version.PublicID); err != nil {
			t.Fatal(err)
		}
		ch := auditCompletionAsyncJSON(f, f.editor, "DELETE", "/api/v1/mods/test013-mod/content-versions/"+version.PublicID, nil)
		auditCompletionAwaitLocks(t, f, 1)
		if _, err = tx.Exec(f.ctx, `delete from user_permissions u using permissions p where p.id=u.permission_id and u.user_id=$1 and p.code=$2`, id, tc.code); err != nil {
			t.Fatal(err)
		}
		if err = tx.Commit(f.ctx); err != nil {
			t.Fatal(err)
		}
		r := <-ch
		if r.err != nil || r.status != tc.expected {
			t.Fatalf("revoked %s, HTTP %d %s %v", tc.code, r.status, r.raw, r.err)
		}
		if tc.expected == 200 {
			pending := decodeTEST022Data[modContentMutationResult](t, r.raw)
			if pending.ReviewStatus != "pending" {
				t.Fatalf("unexpected auto-approval: %s", r.raw)
			}
			f.review(t, pending, f.editor, "rejected")
		}
	}
}

func TestReviewStickerMutationRechecksAtPackLock(t *testing.T) {
	f := newTEST013Fixture(t)
	id := f.userIDs[f.editor]
	grantTEST044Permissions(t, f.ctx, f.db, id, "sticker.manage")
	var packID, fileID int64
	if err := f.db.QueryRow(f.ctx, `insert into sticker_packs(code,status,created_by) values('review_pack','active',$1) returning id`, id).Scan(&packID); err != nil {
		t.Fatal(err)
	}
	if err := f.db.QueryRow(f.ctx, `insert into oss_files(object_key,bucket,endpoint,region,original_name,content_type,size_bytes,source,uploader_id,status,scan_status)
		values('review/locked.png','owned','https://owned.invalid','cn-test','locked.png','image/png',45,'sticker_derived',$1,'active','trusted_generated') returning id`, id).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(f.ctx, `insert into stickers(pack_id,code,image_file_id,mime_type,width,height,file_size,checksum,status)
		values($1,'locked',$2,'image/png',1,1,45,'owned','active')`, packID, fileID); err != nil {
		t.Fatal(err)
	}
	tx, err := f.db.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	if _, err = tx.Exec(f.ctx, `select id from sticker_packs where id=$1 for update`, packID); err != nil {
		t.Fatal(err)
	}
	names := stickerTranslationMap{}
	for _, locale := range editableStickerLocales() {
		names[locale] = "Owned revised name"
	}
	result := auditCompletionAsyncJSON(f, f.editor, "PUT", "/api/v1/admin/sticker-packs/review_pack/stickers/locked", stickerMutation{Status: "disabled", Translations: names})
	auditCompletionAwaitLocks(t, f, 1)
	if _, err = tx.Exec(f.ctx, `delete from user_permissions u using permissions p where p.id=u.permission_id and u.user_id=$1 and p.code='sticker.manage'`, id); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	if r := <-result; r.err != nil || r.status != 403 {
		t.Fatalf("revoked sticker writer HTTP %d %s %v", r.status, r.raw, r.err)
	}
	var status string
	if err = f.db.QueryRow(f.ctx, `select status from stickers where pack_id=$1 and code='locked'`, packID).Scan(&status); err != nil || status != "active" {
		t.Fatalf("sticker status=%s error=%v", status, err)
	}
}

func TestReviewBountyRefundAtBalanceCeilingSettlesWithOrdinaryDebits(t *testing.T) {
	f := newTEST042Fixture(t)
	f.reviewPolicy(t, false)
	currency := f.seedMoney(t)
	owner := f.userIDs[f.editor]
	grantTEST044Permissions(t, f.ctx, f.db, owner, "economy.transfer")
	makeBounty := func(title string, amount int64) test042Mutation {
		t.Helper()
		snapshot := f.snapshot("discussion", title)
		snapshot.BountyCurrency, snapshot.BountyAmount = "test042", amount
		return f.create(t, f.editor, snapshot)
	}
	old := makeBounty("Historical deleted escrow", 100)
	fresh := makeBounty("New governance at capacity", 40)
	if _, err := f.db.Exec(f.ctx, `update user_currency_balances set balance=$3 where user_id=$1 and currency_id=$2`, owner, currency, maxCurrencyBalance-10); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(f.ctx, `update community_posts set status='deleted' where public_id=$1`, old.ID); err != nil {
		t.Fatal(err)
	}
	upgrade := func() {
		t.Helper()
		tx, err := f.db.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(f.ctx)
		for _, stmt := range database.ReviewAuthorizationStatements() {
			if _, err = tx.Exec(f.ctx, stmt); err != nil {
				t.Fatal(err)
			}
		}
		if err = tx.Commit(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	check := func(post string, paid, due int64) {
		t.Helper()
		var total, remaining int64
		var state string
		var settled bool
		if err := f.db.QueryRow(f.ctx, `select b.status,b.settled_at is not null,coalesce(c.remaining,0),
			coalesce((select sum(amount_delta) from currency_transactions where user_id=$2 and currency_id=$3
				and transaction_type='question_bounty_refund' and reference_type='community_post_bounty' and reference_key=p.public_id),0)
			from community_posts p join community_post_bounties b on b.post_id=p.id left join community_bounty_refund_claims c on c.post_id=p.id
			where p.public_id=$1 and p.status='deleted'`, post, owner, currency).Scan(&state, &settled, &remaining, &total); err != nil {
			t.Fatal(err)
		}
		wantState := "held"
		if due == 0 {
			wantState = "refunded"
		}
		if total != paid || remaining != due || settled != (due == 0) || state != wantState {
			t.Fatalf("post %s state=%s settled=%v refunded=%d remaining=%d; want %s/%d/%d", post, state, settled, total, remaining, wantState, paid, due)
		}
	}
	upgrade()
	check(old.ID, 10, 90)
	tx, err := f.db.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(f.ctx)
	if err = f.origin.Config.Handler.(*Server).moderationHideTarget(f.ctx, tx, "discussion", fresh.ID); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	upgrade()
	check(old.ID, 10, 90)
	check(fresh.ID, 0, 40)
	var recipient string
	if err = f.db.QueryRow(f.ctx, `select public_id from users where id=$1`, f.userIDs[f.otherEditor]).Scan(&recipient); err != nil {
		t.Fatal(err)
	}
	transfer := func(key string, amount int64) <-chan auditCompletionHTTPResult {
		return auditCompletionAsyncJSON(f.test013Fixture, f.editor, "POST", "/api/v1/users/me/economy/transfer", map[string]any{
			"currency": "test042", "amount": amount, "recipientPublicId": recipient, "idempotencyKey": key})
	}
	verify := func(result <-chan auditCompletionHTTPResult) {
		t.Helper()
		r := <-result
		if r.err != nil || r.status != 200 {
			t.Fatalf("transfer %d %s: %v", r.status, r.raw, r.err)
		}
		value := decodeTEST022Data[struct{ SenderBalance int64 }](t, r.raw)
		if value.SenderBalance != maxCurrencyBalance {
			t.Fatalf("reported wallet %d", value.SenderBalance)
		}
	}
	verify(transfer("partial", 30))
	check(old.ID, 40, 60)
	check(fresh.ID, 0, 40)
	x, y := transfer("concurrent-a", 40), transfer("concurrent-b", 60)
	verify(x)
	verify(y)
	upgrade()
	verify(transfer("partial", 30))
	check(old.ID, 100, 0)
	check(fresh.ID, 40, 0)
	f.balance(t, f.editor, currency, maxCurrencyBalance)
}

func TestReviewCreatorVisibilitySerializesWithFirstRelationships(t *testing.T) {
	f := newTEST013Fixture(t)
	user := f.userIDs[f.denied]
	var role int64
	if err := f.db.QueryRow(f.ctx, `select id from creator_role_definitions where code='developer'`).Scan(&role); err != nil {
		t.Fatal(err)
	}
	newCreator := func(t *testing.T, kind, status string) int64 {
		t.Helper()
		var id int64
		if err := f.db.QueryRow(f.ctx, `insert into creators(kind,name,normalized_name,review_status) values($1,$2,$2,$3) returning id`,
			kind, randomCatalogPublicID(), status).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	for _, rel := range []string{"claim", "binding", "member", "change-member", "change-team"} {
		t.Run(rel, func(t *testing.T) {
			kind := "author"
			if rel == "change-team" {
				kind = "team"
			}
			target := newCreator(t, kind, "pending")
			team := newCreator(t, "team", "approved")
			author := newCreator(t, "author", "approved")
			var operation string
			var args []any
			switch rel {
			case "claim":
				if _, err := f.db.Exec(f.ctx, `insert into creator_claims(creator_id,user_id) values($1,$2)`, target, user); err != nil {
					t.Fatal(err)
				}
				operation, args = `update creator_claims set status='approved' where creator_id=$1`, []any{target}
			case "binding":
				if _, err := f.db.Exec(f.ctx, `insert into content_creator_bindings(subject_type,subject_id,creator_id,role_id) values('mod',$1,$2,$3)`, f.modID, target, role); err != nil {
					t.Fatal(err)
				}
				operation, args = `update content_creator_bindings set status='approved',permission_granting=true where creator_id=$1`, []any{target}
			case "member":
				if _, err := f.db.Exec(f.ctx, `insert into creator_team_members(team_id,member_creator_id,role_id) values($1,$2,$3)`, team, target, role); err != nil {
					t.Fatal(err)
				}
				operation, args = `update creator_team_members set status='approved' where team_id=$1 and member_creator_id=$2`, []any{team, target}
			default:
				if _, err := f.db.Exec(f.ctx, `insert into creator_team_members(team_id,member_creator_id,role_id,status) values($1,$2,$3,'approved')`, team, author, role); err != nil {
					t.Fatal(err)
				}
				operation, args = `update creator_team_members set member_creator_id=$1 where team_id=$2 and member_creator_id=$3`, []any{target, team, author}
				if rel == "change-team" {
					operation = `update creator_team_members set team_id=$1 where team_id=$2 and member_creator_id=$3`
				}
			}
			tx, err := f.db.Begin(f.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(f.ctx)
			before, err := readPermissionVersions(f.ctx, tx, user)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = tx.Exec(f.ctx, `update creators set review_status='approved' where id=$1`, target); err != nil {
				t.Fatal(err)
			}
			after, err := readPermissionVersions(f.ctx, tx, user)
			if err != nil || before != after {
				t.Fatalf("no live relationship existed during approval: %v -> %v, %v", before, after, err)
			}
			done := make(chan error, 1)
			go func() { _, err := f.db.Exec(f.ctx, operation, args...); done <- err }()
			auditCompletionAwaitLocks(t, f, 1)
			if err = tx.Commit(f.ctx); err != nil {
				t.Fatal(err)
			}
			if err = <-done; err != nil {
				t.Fatal(err)
			}
			after, err = readPermissionVersions(f.ctx, f.db, user)
			if err != nil || before == after {
				t.Fatalf("grant committed without fresh permission versions: %v -> %v, %v", before, after, err)
			}
		})
	}
}

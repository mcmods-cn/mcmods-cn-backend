package httpapi

import (
	"strings"
	"testing"
	"time"
)

func TestWave7BountySettlementAndCreateReplayIntegration(t *testing.T) {
	f := newTEST042Fixture(t)
	coin := f.seedMoney(t)
	const base = "/api/v1/community/posts"
	req := communityPostMutationRequest{communityPostSnapshot: f.snapshot("discussion", "Available settlement"), IdempotencyKey: newExportID()}
	req.BountyCurrency = "test042"
	req.BountyAmount = 1
	f.require(t, f.editor, "POST", base, req, 400)
	f.balance(t, f.editor, coin, 1000)
	req.BountyAmount = 100
	var item test042Mutation
	op := test038Operation{"POST", base, req}
	for _, resp := range f.parallel(t, f.editor, []test038Operation{op, op, op, op}) {
		if resp.status != 201 {
			t.Fatalf("creation %d %s", resp.status, resp.raw)
		}
		next := decodeTEST022Data[test042Mutation](t, resp.raw)
		if next.ID == "" || item.ID != "" && next.ID != item.ID {
			t.Fatalf("duplicate %v %v", item, next)
		}
		item = next
	}
	req.Title += " conflict"
	f.require(t, f.editor, "POST", base, req, 409)
	f.balance(t, f.editor, coin, 900)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.reviewer], "economy.write")
	var code string
	if err := f.db.QueryRow(f.ctx, "select public_id from currencies where id=$1", coin).Scan(&code); err != nil {
		t.Fatal(err)
	}
	for _, change := range []map[string]any{{"code": "test042", "name": "pending", "status": "disabled"}, {"code": "othercoin", "name": "pending", "status": "active"}} {
		raw := f.require(t, f.reviewer, "PUT", "/api/v1/admin/economy/currencies/"+code, change, 409)
		if !strings.Contains(string(raw), "outstanding") {
			t.Fatal(string(raw))
		}
	}
	const full = 100_000_000_000_000
	if _, err := f.db.Exec(f.ctx, "update user_currency_balances set balance=$2 where currency_id=$1", coin, int64(full)); err != nil {
		t.Fatal(err)
	}
	f.review(t, item, "rejected")
	pending := func(want int64) {
		t.Helper()
		var left int64
		if err := f.db.QueryRow(f.ctx, "select coalesce(sum(remaining),0) from community_bounty_refund_claims where currency_id=$1", coin).Scan(&left); err != nil || left != want {
			t.Fatal(left, want, err)
		}
	}
	spend := func(token string, amount int64) {
		t.Helper()
		tx, err := f.db.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(f.ctx)
		if _, err = changeCurrencyBalanceByIDTx(f.ctx, tx, f.userIDs[token], coin, -amount, "wave7", nil, "wave7", "spend", nil); err != nil {
			t.Fatal(err)
		}
		if err = tx.Commit(f.ctx); err != nil {
			t.Fatal(err)
		}
		f.balance(t, token, coin, full)
	}
	pending(100)
	overview := decodeTEST022Data[struct{ PendingCurrency map[string]string }](t, f.require(t, f.editor, "GET", "/api/v1/users/me/economy", nil, 200))
	if overview.PendingCurrency["test042"] != "100" {
		t.Fatal(overview)
	}
	spend(f.editor, 40)
	pending(60)
	spend(f.editor, 60)
	pending(0)
	f.reviewPolicy(t, false)
	next := f.create(t, f.editor, req.communityPostSnapshot)
	if _, err := f.db.Exec(f.ctx, "update user_currency_balances set balance=$2 where currency_id=$1", coin, int64(full)); err != nil {
		t.Fatal(err)
	}
	f.require(t, f.editor, "POST", base+"/"+next.ID+"/self-solved", nil, 200)
	pending(100)
	spend(f.editor, 100)
	pending(0)
	req.Title = "Award at capacity"
	next = f.create(t, f.editor, req.communityPostSnapshot)
	answer := f.comment(t, f.otherEditor, next.ID, "capacity")
	f.require(t, f.editor, "POST", base+"/"+next.ID+"/answers/"+answer.ID, nil, 200)
	var outstanding int64
	if err := f.db.QueryRow(f.ctx, "select remaining from currency_reward_claims where reference_key=$1", next.ID).Scan(&outstanding); err != nil || outstanding != 90 {
		t.Fatal(outstanding, err)
	}
	spend(f.otherEditor, 90)
}

func TestWave7ShopAndCalendarBoundaries(t *testing.T) {
	zone, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		month      time.Month
		day, hours int
	}{{time.March, 8, 23}, {time.November, 1, 25}, {time.January, 31, 24}} {
		last := time.Date(2026, tc.month, tc.day, 0, 0, 0, 0, zone)
		eligible, claimed := checkinEligibility(last.Add(time.Minute), &last, last.Format("2006-01-02"), zone, 12)
		if !claimed || eligible == nil || eligible.Sub(last) != time.Duration(tc.hours)*time.Hour {
			t.Fatal(tc, eligible, claimed)
		}
		later, claimed := checkinEligibility(last.Add(26*time.Hour), &last, last.Format("2006-01-02"), zone, 30)
		if claimed || later == nil || later.Sub(last) != 30*time.Hour {
			t.Fatal(later, claimed)
		}
	}
	for _, bad := range []string{`{"power":"2"}`, `{"durationHours":1.25}`, `{"halfLifeHours":0}`, `{"power":101}`, `{"power":null}`, `{"unknown":1}`} {
		if _, err := heatConfiguration([]byte(bad)); err == nil {
			t.Fatal(bad)
		}
	}
	if cfg, err := heatConfiguration([]byte(`{"power":2.5}`)); err != nil || cfg.HalfLifeHours != 72 || cfg.DurationHours != 432 {
		t.Fatal(cfg, err)
	}
	allow := func(string) bool { return true }
	if shopEligibility(1, "delisted", "shop.use", "", 1, allow) != "" || shopEligibility(1, "disabled", "shop.use", "", 1, allow) != "disabled" ||
		shopEligibility(1, "active", "shop.purchase", "", maxInventoryQuantity, allow) != "inventory_full" || shopEligibility(1, "active", "shop.use", "", 1, func(string) bool { return false }) != "permission_required" {
		t.Fatal("shop availability mismatch")
	}
}

func TestWave7CommunityTextAndReceiptArchiveIntegration(t *testing.T) {
	f := newTEST042Fixture(t)
	post := f.snapshot("discussion", "Title")
	post.BodyMarkdown = "   "
	if normalizeCommunityPostSnapshot(&post) == nil {
		t.Fatal("empty body accepted")
	}
	for _, bad := range []string{"http:example.invalid", "https:///path", "https://:443"} {
		issue := f.snapshot("issue", "Malformed issue")
		issue.IssueURL = bad
		if normalizeCommunityPostSnapshot(&issue) == nil {
			t.Fatal(bad)
		}
	}
	post = f.snapshot("discussion", "No issue URL")
	post.IssueURL = "https:///path"
	if err := normalizeCommunityPostSnapshot(&post); err != nil || post.IssueURL != "" {
		t.Fatal(post.IssueURL, err)
	}
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.editor], "shop.purchase", "shop.use", "shop.project_heat_boost.purchase", "shop.project_heat_boost.use")
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.reviewer], "shop.write")
	if _, err := f.db.Exec(f.ctx, `insert into user_currency_balances(user_id,currency_id,balance) select $1,id,100 from currencies where code='diamond' on conflict(user_id,currency_id) do update set balance=100`, f.userIDs[f.editor]); err != nil {
		t.Fatal(err)
	}
	const purchase = "/api/v1/users/me/shop/purchase"
	const code = "project_heat_boost"
	req := map[string]any{"itemCode": code, "idempotencyKey": "wave7-purchase"}
	f.require(t, f.editor, "POST", purchase, req, 200)
	var item string
	if err := f.db.QueryRow(f.ctx, `select public_id from shop_items where code=$1`, code).Scan(&item); err != nil {
		t.Fatal(err)
	}
	f.require(t, f.reviewer, "PUT", "/api/v1/admin/shop/items/"+item, shopItemPayload{Code: code, Name: "Stock conflict", ItemType: "profile_background", PriceCurrency: "diamond", PriceAmount: 5, Status: "active"}, 409)
	if _, err := f.db.Exec(f.ctx, `update economy_operation_receipts set completed_at=now()-interval '91 days' where operation_key='wave7-purchase'`); err != nil {
		t.Fatal(err)
	}
	f.require(t, f.editor, "POST", purchase, map[string]any{"itemCode": code, "idempotencyKey": "wave7-next"}, 200)
	if raw := f.require(t, f.editor, "POST", purchase, req, 409); !strings.Contains(string(raw), "RECEIPT_ARCHIVED") {
		t.Fatal(string(raw))
	}
	req["quantity"] = 2
	if raw := f.require(t, f.editor, "POST", purchase, req, 409); !strings.Contains(string(raw), "IDEMPOTENCY_KEY_CONFLICT") {
		t.Fatal(string(raw))
	}
	if _, err := f.db.Exec(f.ctx, `update shop_items set status='disabled' where public_id=$1`, item); err != nil {
		t.Fatal(err)
	}
	use := map[string]any{"itemCode": code, "targetId": f.modCode, "targetType": "mod", "idempotencyKey": "retained-item"}
	f.require(t, f.editor, "POST", "/api/v1/users/me/shop/use", use, 409)
	if _, err := f.db.Exec(f.ctx, `update shop_items set status='delisted' where public_id=$1`, item); err != nil {
		t.Fatal(err)
	}
	raw := f.require(t, f.editor, "POST", "/api/v1/users/me/shop/use", use, 200)
	if !strings.Contains(string(raw), `"remaining":1`) {
		t.Fatal(string(raw))
	}
}

func TestWave7MixedLanguageProse(t *testing.T) {
	for _, sample := range []string{
		"This tutorial is for the new version of the mod あいう",
		"This tutorial is for the new version of the mod Это",
		"This tutorial is for the new version of the mod 敎程",
		"This is a tutorial for the mod\n```text\nこれはとても長い日本語の解説です。これはとても長い日本語の解説です\n```",
		"This is a tutorial for the mod `Это руководство по установке мода`",
	} {
		if got := detectCommunityPostLocale(sample); got != "en-US" {
			t.Fatalf("tagged %q as %q", sample, got)
		}
	}
}

func TestWave7WalletPagesAndCheckinFailureIntegration(t *testing.T) {
	f := newTEST042Fixture(t)
	uid := f.userIDs[f.editor]
	grantTEST044Permissions(t, f.ctx, f.db, uid, "economy.checkin")
	for _, name := range []string{"economy", "experience"} {
		path := "/api/v1/users/me/" + name + "/transactions"
		f.require(t, f.editor, "GET", path+"?cursor=1", nil, 200)
		for _, invalid := range []string{"", "0", "-1", "1.5", "99999999999999999999", "1&cursor=2"} {
			f.require(t, f.editor, "GET", path+"?cursor="+invalid, nil, 400)
		}
	}
	var indexes int
	if err := f.db.QueryRow(f.ctx, `select count(*) from pg_indexes where schemaname=current_schema()
		and (tablename,indexname) in (('currency_transactions','currency_wallet_page'),('experience_transactions','experience_wallet_page'))
		and indexdef like '%(user_id, id DESC)'`).Scan(&indexes); err != nil || indexes != 2 {
		t.Fatal(indexes, err)
	}
	const checkin = "/api/v1/users/me/economy/checkin"
	if _, err := f.db.Exec(f.ctx, `alter table user_checkins add constraint injected_checkin_fault check(false) not valid`); err != nil {
		t.Fatal(err)
	}
	f.require(t, f.editor, "POST", checkin, nil, 500)
	if _, err := f.db.Exec(f.ctx, `alter table user_checkins drop constraint injected_checkin_fault`); err != nil {
		t.Fatal(err)
	}
	f.require(t, f.editor, "POST", checkin, nil, 200)
	f.require(t, f.editor, "POST", checkin, nil, 409)
	var events int
	if err := f.db.QueryRow(f.ctx, `select count(*) from currency_transactions where user_id=$1 and transaction_type='checkin'`, uid).Scan(&events); err != nil || events != 1 {
		t.Fatal(events, err)
	}
}

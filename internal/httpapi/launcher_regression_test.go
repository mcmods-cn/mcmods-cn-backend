package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestLauncherSessionRevocationRefreshAndWaitExpiry(t *testing.T) {
	f := newTEST013Fixture(t)
	db, ctx := f.db, f.ctx
	s := f.origin.Config.Handler.(*Server)
	run := func(q string, args ...any) {
		t.Helper()
		if _, e := db.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	run(`insert into permissions(code,module,name) values('skin.launcher.login','skin','Login') on conflict do nothing`)
	players := seedYggdrasilJoinPlayers(t, ctx, db)
	p := players[0]
	refresh := func(ctx context.Context, token string) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(map[string]string{"accessToken": token})
		out := httptest.NewRecorder()
		s.yggdrasilRefresh(out, httptest.NewRequestWithContext(ctx, "POST", "/refresh", bytes.NewReader(raw)))
		return out
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if w := refresh(canceled, p.accessToken); w.Code != 503 || w.Header().Get("Retry-After") != "1" || strings.Contains(w.Body.String(), "Invalid token") {
		t.Fatalf("DB error: %d %s", w.Code, w.Body)
	}
	run(`insert into yggdrasil_tokens(access_token_hash,user_id,client_token,status,expires_at) select md5(i::text)||md5(i::text),$1,'busy','active',now()+interval '1 hour' from generate_series(1,60) i`, p.userID)
	if w := refresh(ctx, p.accessToken); w.Code != 503 || w.Header().Get("Retry-After") != "60" {
		t.Fatalf("quota: %d %s", w.Code, w.Body)
	}
	run(`delete from yggdrasil_tokens where user_id=$1 and client_token='busy'`, p.userID)
	if w := invokeYggdrasilJoin(ctx, s, p, "restore-test"); w.Code != 204 {
		t.Fatal(w.Code, w.Body)
	}
	run(`update users set status='disabled' where id=$1`, p.userID)
	run(`update users set status='active' where id=$1`, p.userID)
	if w := refresh(ctx, p.accessToken); w.Code != 403 {
		t.Fatalf("restored launcher token %d", w.Code)
	}
	var count int
	if e := db.QueryRow(ctx, `select count(*) from yggdrasil_join_sessions where token_id=$1`, p.tokenID).Scan(&count); e != nil || count != 0 {
		t.Fatal("restore revived join", e, count)
	}
	p = players[1]
	run(`update yggdrasil_tokens set expires_at=clock_timestamp()+interval '1200 milliseconds' where id=$1`, p.tokenID)
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	var pid int
	if e := tx.QueryRow(ctx, `select pg_backend_pid() from yggdrasil_tokens where id=$1 for update`, p.tokenID).Scan(&pid); e != nil {
		t.Fatal(e)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- invokeYggdrasilJoin(ctx, s, p, "held-expiry") }()
	deadline := time.Now().Add(1 * time.Second)
	for {
		var waiting bool
		if e := db.QueryRow(ctx, `select exists(select from pg_stat_activity where $1=any(pg_blocking_pids(pid)))`, pid).Scan(&waiting); e != nil {
			t.Fatal(e)
		}
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("join did not reach token lock")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, e := tx.Exec(ctx, `select pg_sleep(greatest(0,extract(epoch from expires_at-clock_timestamp()))+0.05) from yggdrasil_tokens where id=$1`, p.tokenID); e != nil {
		t.Fatal(e)
	}
	if e := tx.Commit(ctx); e != nil {
		t.Fatal(e)
	}
	if w := <-done; w.Code != 403 {
		t.Fatalf("expired join: %d %s", w.Code, w.Body)
	}
	if e := db.QueryRow(ctx, `select count(*) from yggdrasil_join_sessions where token_id=$1`, p.tokenID).Scan(&count); e != nil || count != 0 {
		t.Fatal("failed join committed", e, count)
	}
	run(`update yggdrasil_tokens set expires_at=clock_timestamp()+interval '1 hour' where id=$1`, p.tokenID)
	cfg := s.cfg.Yggdrasil
	cfg.MaxTokens = 1
	single := context.WithValue(ctx, yggdrasilRequestRuntimeKey{}, &yggdrasilRuntime{config: cfg})
	w := refresh(single, p.accessToken)
	var result struct{ AccessToken string }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.AccessToken == "" {
		t.Fatalf("refresh %d %s", w.Code, w.Body)
	}
	var active string
	if e := db.QueryRow(ctx, `select access_token_hash from yggdrasil_tokens where user_id=$1 and status='active'`, p.userID).Scan(&active); e != nil || active != hashYggdrasilToken(result.AccessToken) {
		t.Fatal("new token evicted", e)
	}
	run(`update yggdrasil_accounts set launcher_password_hash='current' where user_id=$1`, p.userID)
	record := &yggdrasilProfileRecord{InternalID: p.profileID, Name: p.username}
	if _, _, err := s.issueYggdrasilToken(ctx, p.userID, record, "old", "client", "", ""); !errors.Is(err, errYggdrasilCredentialChanged) {
		t.Fatal("credential swap", err)
	}
	run(`update player_profiles set status='deleted' where id=$1`, p.profileID)
	if _, _, err := s.issueYggdrasilToken(ctx, p.userID, record, "current", "client", "", ""); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal("removed profile allowed account token", err)
	}
	admitted := make(chan error, 12)
	for range 12 {
		go func() { _, e := s.reserveLauncherAttempt(ctx, &p.userID, "192.0.2.1"); admitted <- e }()
	}
	accepted := 0
	for range 12 {
		if e := <-admitted; e == nil {
			accepted++
		} else if !errors.Is(e, errLauncherQuota) {
			t.Fatal(e)
		}
	}
	if accepted != 10 {
		t.Fatal("non-atomic reservations", accepted)
	}
	if _, e := s.reserveLauncherAttempt(ctx, nil, "192.0.2.1"); !errors.Is(e, errLauncherQuota) {
		t.Fatal("source bypass", e)
	}
	if _, e := s.reserveLauncherAttempt(ctx, &p.userID, "192.0.2.2"); !errors.Is(e, errLauncherQuota) {
		t.Fatal("account bypass", e)
	}
}

func TestLauncherPrivateTextureAuthorizationAndUnlockedUpload(t *testing.T) {
	f := newTEST039Fixture(t)
	ctx, db, s := f.ctx, f.db, f.server
	if _, e := db.Exec(ctx, `insert into permissions(code,module,name) values('skin.launcher.login','skin','Login') on conflict do nothing`); e != nil {
		t.Fatal(e)
	}
	p := seedYggdrasilJoinPlayers(t, ctx, db)[0]
	run := func(q string, args ...any) {
		t.Helper()
		if _, e := db.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	run(`update player_profiles set visibility='private' where id=$1`, p.profileID)
	png := test039PNG(t, 64, 64, 17)
	upload := func(method string, data []byte) *httptest.ResponseRecorder {
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		file, _ := form.CreateFormFile("file", "test.png")
		_, _ = file.Write(data)
		_ = form.Close()
		r := httptest.NewRequestWithContext(ctx, method, "/texture", &body)
		r.Header.Set("Content-Type", form.FormDataContentType())
		r.Header.Set("Authorization", "Bearer "+p.accessToken)
		r.SetPathValue("textureType", "skin")
		r.SetPathValue("uuid", p.profileUUID)
		w := httptest.NewRecorder()
		if method == "PUT" {
			s.yggdrasilSetTexture(w, r)
		} else {
			s.yggdrasilDeleteTexture(w, r)
		}
		return w
	}
	if w := upload("PUT", png); w.Code != 403 {
		t.Fatal("write permission missing", w.Code, w.Body)
	}
	grantTEST044Permissions(t, ctx, db, p.userID, "skin.profile.write")
	if w := upload("PUT", png); w.Code != 403 {
		t.Fatal("upload permission missing", w.Code, w.Body)
	}
	grantTEST044Permissions(t, ctx, db, p.userID, "skin.library.upload")
	barrier := func(uid int64, action func() *httptest.ResponseRecorder) *httptest.ResponseRecorder {
		t.Helper()
		entered, release := make(chan struct{}), make(chan struct{})
		blocked := func() { close(entered); <-release }
		f.store.putBarrier.Store(&blocked)
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- action() }()
		select {
		case <-entered:
		case w := <-done:
			t.Fatalf("did not reach PUT %d %s", w.Code, w.Body)
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("provider not reached")
		}
		_, err := db.Exec(ctx, `select id from users where id=$1 for update nowait`, uid)
		close(release)
		response := <-done
		if err != nil {
			t.Fatal("account locked during object upload", err)
		}
		return response
	}
	w := barrier(p.userID, func() *httptest.ResponseRecorder { return upload("PUT", png) })
	if w.Code != 204 || w.Header().Get("X-Texture-Visibility") != "private" || w.Header().Get("Link") == "" {
		t.Fatal("private success", w.Code, w.Header(), w.Body)
	}
	profile, e := s.buildYggdrasilProfile(ctx, p.profileID, false)
	if e != nil {
		t.Fatal(e)
	}
	for _, prop := range profile.Properties {
		if prop.Name == "uploadableTextures" && prop.Value != "" {
			t.Fatal("advertised public upload")
		}
		if prop.Name == "textures" {
			raw, e := base64.StdEncoding.DecodeString(prop.Value)
			if e != nil || bytes.Contains(raw, []byte("SKIN")) {
				t.Fatal("private upload exposed", e)
			}
		}
	}
	run(`delete from user_permissions where user_id=$1 and permission_id=(select id from permissions where code='skin.library.upload')`, p.userID)
	if w := upload("PUT", png); w.Code != 204 {
		t.Fatal("reuse was denied", w.Code, w.Body)
	}
	run(`update user_permissions set allow=false where user_id=$1 and permission_id=(select id from permissions where code='skin.profile.write')`, p.userID)
	if w := upload("DELETE", nil); w.Code != 403 {
		t.Fatal("delete without write", w.Code)
	}
	grantTEST044Permissions(t, ctx, db, p.userID, "skin.profile.write")
	if w := upload("DELETE", nil); w.Code != 204 {
		t.Fatal("delete failed", w.Code, w.Body)
	}
	id := f.upload(t, f.editor, "skin.png", test039PNG(t, 64, 64, 51))
	web := barrier(f.userIDs[f.editor], func() *httptest.ResponseRecorder {
		data, _ := json.Marshal(skinAssetCreateRequest{FileID: id, Kind: "skin", Name: "Web candidate", Visibility: "public"})
		req := httptest.NewRequestWithContext(ctx, "POST", "/api/v1/skins", bytes.NewReader(data))
		req.Header.Set("Authorization", "Bearer "+f.editor)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		return w
	})
	if web.Code != 201 {
		t.Fatal("web texture", web.Code, web.Body)
	}
	asset := decodeTEST022Data[playerTextureResponse](t, web.Body.Bytes())
	before := f.store.objectReads.Load()
	req := httptest.NewRequestWithContext(ctx, "HEAD", fmt.Sprintf("/api/yggdrasil/textures/%s", asset.TextureHash), nil)
	req.Header.Set("Authorization", "Bearer "+f.editor)
	head := httptest.NewRecorder()
	s.ServeHTTP(head, req)
	if head.Code != http.StatusOK || head.Header().Get("Content-Length") == "" || head.Body.Len() != 0 || f.store.objectReads.Load() != before {
		t.Fatalf("HEAD read storage or missing headers: %d %v %s", head.Code, head.Header(), head.Body)
	}
}

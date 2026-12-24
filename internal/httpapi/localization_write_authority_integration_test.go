package httpapi

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestLocalizationEditChecksCurrentOwnerVisibilityAndGrantIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	owner, editor := f.userIDs[f.editor], f.userIDs[f.denied]
	grantTEST044Permissions(t, f.ctx, f.db, editor, "content.write")
	var assetID int64
	var publicID string
	if err := f.db.QueryRow(f.ctx, `with file as (
		insert into oss_files(object_key,category,source,original_name,source_original_name,content_type,
			size_bytes,source_size_bytes,sha256,uploader_id,status,scan_status) values('localization/skin.png',$1,'minecraft_texture',
			'skin.png','skin.png','image/png',128,128,repeat('a',64),$2,'active','trusted_generated') returning id
	), blob as (
		insert into skin_texture_blobs(hash,oss_file_id,object_key,width,height,size_bytes)
			select repeat('a',64),id,'localization/skin.png',64,64,128 from file returning hash
	) insert into skin_assets(owner_id,blob_hash,kind,model,display_name,visibility,review_status,status)
		select $2,hash,'skin','default','Localization fixture','private','approved','active' from blob returning id,public_id`,
		ossSharedSkinTextureCategory(), owner).Scan(&assetID, &publicID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(f.ctx, `insert into content_subjects(subject_type,subject_id,default_locale) values('skin',$1,'en-US') on conflict do nothing`, assetID); err != nil {
		t.Fatal(err)
	}
	form := map[string]string{"locale": "en-US", "name": "Owner translation"}
	generic := "/api/v1/content/" + publicID
	owned := "/api/v1/skins/" + publicID + "/content"
	f.require(t, f.denied, http.MethodPut, generic, form, http.StatusNotFound)
	f.require(t, f.denied, http.MethodPut, owned, form, http.StatusForbidden)
	type reviewResult struct {
		RevisionID   string `json:"revisionId"`
		ReviewStatus string `json:"reviewStatus"`
	}
	submission := decodeTEST022Data[reviewResult](t, f.require(t, f.editor, http.MethodPut, owned, form, http.StatusOK))
	if submission.ReviewStatus != "pending" {
		t.Fatalf("private skin review bypassed: %+v", submission)
	}
	path := "/api/v1/content-revisions/" + submission.RevisionID
	f.require(t, f.denied, http.MethodPatch, path, map[string]string{"status": "approved"}, 403)
	// A submission holding the subject can still acquire the aggregate while
	// the reviewer waits on the subject. The reverse order would deadlock.
	submit, err := f.db.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer submit.Rollback(f.ctx)
	var pid int32
	if err = submit.QueryRow(f.ctx, `select pg_backend_pid() from content_subjects where subject_type='skin' and subject_id=$1 for update`, assetID).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	reviewDone := make(chan int, 1)
	go func() {
		r, _ := http.NewRequestWithContext(f.ctx, http.MethodPatch, f.origin.URL+path, strings.NewReader(`{"status":"approved"}`))
		r.Header.Set("Authorization", "Bearer "+f.reviewer)
		r.Header.Set("Content-Type", "application/json")
		response, e := f.origin.Client().Do(r)
		if e != nil {
			reviewDone <- 0
			return
		}
		defer response.Body.Close()
		reviewDone <- response.StatusCode
	}()
	wait, stop := context.WithTimeout(f.ctx, 5*time.Second)
	defer stop()
	for {
		var blocked bool
		if err = f.db.QueryRow(wait, `select exists(select from pg_stat_activity where $1=any(pg_blocking_pids(pid)))`, pid).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case status := <-reviewDone:
			t.Fatalf("review before subject lock: %d", status)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err = lockContentAggregateTx(wait, submit, catalogAggregateLocalization, contentLocalizationAggregateKey(publicID, "skin", "en-US")); err != nil {
		t.Fatal(err)
	}
	if err = submit.Commit(wait); err != nil {
		t.Fatal(err)
	}
	if status := <-reviewDone; status != 200 {
		t.Fatalf("private review returned %d", status)
	}
	f.require(t, "", http.MethodGet, generic, nil, 404)
	second := decodeTEST022Data[reviewResult](t, f.require(t, f.editor, http.MethodPut, owned, map[string]string{"locale": "zh-CN", "name": "Decline"}, 200))
	f.require(t, f.reviewer, http.MethodPatch, "/api/v1/content-revisions/"+second.RevisionID, map[string]string{"status": "rejected"}, 200)
	var rejected int
	if err = f.db.QueryRow(f.ctx, `select count(*) from content_localizations where subject_type='skin' and subject_id=$1 and locale='zh-CN'`, assetID).Scan(&rejected); err != nil || rejected != 0 {
		t.Fatalf("rejected locale was published: %d %v", rejected, err)
	}

	before := f.require(t, f.editor, http.MethodGet, owned, nil, 200)
	f.require(t, f.editor, http.MethodHead, owned, map[string]string{"locale": "en-US", "name": "Forbidden mutation"}, 200)
	if after := f.require(t, f.editor, http.MethodGet, owned, nil, 200); string(after) != string(before) || strings.Contains(string(after), "Forbidden mutation") {
		t.Fatal("HEAD wrote localized content")
	}
	f.require(t, f.editor, http.MethodPost, owned, form, 405)

	if _, err := f.db.Exec(f.ctx, `update skin_assets set visibility='public' where id=$1`, assetID); err != nil {
		t.Fatal(err)
	}
	barrier, err := f.db.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer barrier.Rollback(f.ctx)
	var blocker int32
	if err = barrier.QueryRow(f.ctx, `select pg_backend_pid() from content_subjects where subject_id=$1 and subject_type='skin' for update`, assetID).Scan(&blocker); err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(f.ctx, http.MethodPut, f.origin.URL+generic, strings.NewReader(`{"locale":"zh-CN","name":"New locale"}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+f.denied)
	result := make(chan int, 1)
	go func() {
		response, err := f.origin.Client().Do(request)
		if err != nil {
			result <- 0
			return
		}
		defer response.Body.Close()
		result <- response.StatusCode
	}()
	waitCtx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
	defer cancel()
	for {
		var waiting bool
		if err = f.db.QueryRow(waitCtx, `select exists(select 1 from pg_stat_activity where datname=current_database() and $1=any(pg_blocking_pids(pid)))`, blocker).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case status := <-result:
			t.Fatalf("write finished before the target lock was released: %d", status)
		case <-time.After(5 * time.Millisecond):
		}
	}
	if _, err = f.db.Exec(f.ctx, `delete from user_permissions where user_id=$1 and permission_id=(select id from permissions where code='content.write')`, editor); err != nil {
		t.Fatal(err)
	}
	if err = barrier.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case status := <-result:
		if status != http.StatusForbidden {
			t.Fatalf("write after grant withdrawal returned %d", status)
		}
	case <-f.ctx.Done():
		t.Fatal(f.ctx.Err())
	}
	var revisions int
	if err = f.db.QueryRow(f.ctx, `select count(*) from change_requests where aggregate_key=$1 and status<>'rejected'`, contentLocalizationAggregateKey(publicID, "skin", "zh-CN")).Scan(&revisions); err != nil || revisions != 0 {
		t.Fatalf("withdrawn write created revisions=%d err=%v", revisions, err)
	}
}

package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

func TestPublicLogShareResponsesStayBoundedForSingleAndZipScaleIntegration(t *testing.T) {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
		t.Skip("set MCMODS_RUN_DB_INTEGRATION=1 to run the log share scale integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	pool := newTEST018IsolatedDatabase(t, ctx)
	started := time.Now()
	if _, err := pool.Exec(ctx, `with owner as (insert into users(username,email,password_hash) values('scale-owner','scale-owner@example.invalid','disabled') returning id)
		insert into log_shares(id,public_code,owner_user_id,source_type,title,original_name,status,redaction_version,redaction_applied_version,expires_at) values
		(1,'single-scale-code',(select id from owner),'file','Single scale','latest.log','ready',$1,$1,now()+interval '1 day'),
		(2,'zip-scale-code',(select id from owner),'file','ZIP scale','logs.zip','ready',$1,$1,now()+interval '1 day')`, logRedactionVersion); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `insert into log_share_entries(log_share_id,entry_index,safe_display_name,content_type,sanitized_text,byte_size,line_count,checksum,status)
		select 1,0,'latest.log','text/plain',repeat('<',$1),$1,500000,'single-checksum','ready'`, 20<<20); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `insert into log_share_entries(log_share_id,entry_index,safe_display_name,content_type,sanitized_text,byte_size,line_count,checksum,status)
		select 2,value-1,'logs/entry-'||lpad(value::text,3,'0')||'.log','text/plain',repeat('<',$1),$1,10000,'zip-checksum-'||value,'ready'
		from generate_series(1,$2) value`, 512<<10, maxLogArchiveFiles); err != nil {
		t.Fatal(err)
	}
	// Supply the same indexed projection that production publication writes.
	if _, err := pool.Exec(ctx, `insert into log_share_chunks(log_share_id,entry_index,part,body)
 select log_share_id,entry_index,p,repeat('<',$1) from log_share_entries cross join lateral generate_series(0,byte_size/$1::int-1) p`, maxLogShareChunkRunes); err != nil {
		t.Fatal(err)
	}
	fixtureElapsed := time.Since(started)
	server := &Server{db: pool, logShareBodyReads: make(chan struct{}, 8)}

	singleMetadata, singleElapsed := loadLogShareScaleResponse(t, server.publicLogShare, "/api/v1/log-shares/s/single-scale-code", "single-scale-code", "", "")
	assertLogShareMetadataBudget(t, singleMetadata, 1)
	zipMetadata, zipElapsed := loadLogShareScaleResponse(t, server.publicLogShare, "/api/v1/log-shares/s/zip-scale-code", "zip-scale-code", "", "")
	assertLogShareMetadataBudget(t, zipMetadata, maxLogArchiveFiles)

	firstChunk, firstChunkElapsed := loadLogShareScaleResponse(t, server.publicLogShareEntryContent,
		"/api/v1/log-shares/s/single-scale-code/entries/0/content", "single-scale-code", "0", "")
	assertLogShareChunkBudget(t, firstChunk, true)
	deepCursor := encodeLogShareChunkCursor(logShareChunkCursorScope("single-scale-code", 0, "single-checksum"), (20<<20)-maxLogShareChunkRunes)
	deepChunk, deepChunkElapsed := loadLogShareScaleResponse(t, server.publicLogShareEntryContent,
		"/api/v1/log-shares/s/single-scale-code/entries/0/content?cursor="+deepCursor, "single-scale-code", "0", deepCursor)
	assertLogShareChunkBudget(t, deepChunk, false)
	zipChunk, zipChunkElapsed := loadLogShareScaleResponse(t, server.publicLogShareEntryContent,
		"/api/v1/log-shares/s/zip-scale-code/entries/199/content", "zip-scale-code", "199", "")
	assertLogShareChunkBudget(t, zipChunk, true)
	for label, elapsed := range map[string]time.Duration{
		"single metadata": singleElapsed, "zip metadata": zipElapsed, "first chunk": firstChunkElapsed,
		"deep chunk": deepChunkElapsed, "zip chunk": zipChunkElapsed,
	} {
		if elapsed > 3*time.Second {
			t.Fatalf("%s exceeded 3 seconds: %s", label, elapsed)
		}
	}
	t.Logf("fixture=%s single-metadata=%s/%dB zip200-metadata=%s/%dB first=%s/%dB deep=%s/%dB zip-entry=%s/%dB",
		fixtureElapsed, singleElapsed, singleMetadata.Body.Len(), zipElapsed, zipMetadata.Body.Len(),
		firstChunkElapsed, firstChunk.Body.Len(), deepChunkElapsed, deepChunk.Body.Len(), zipChunkElapsed, zipChunk.Body.Len())
}

func loadLogShareScaleResponse(
	t *testing.T,
	handler http.HandlerFunc,
	path, code, entryIndex, cursor string,
) (*httptest.ResponseRecorder, time.Duration) {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, path, nil)
	request.SetPathValue("code", code)
	if entryIndex != "" {
		request.SetPathValue("entryIndex", entryIndex)
	}
	if cursor != "" {
		query := request.URL.Query()
		query.Set("cursor", cursor)
		request.URL.RawQuery = query.Encode()
	}
	response := httptest.NewRecorder()
	started := time.Now()
	handler(response, request)
	return response, time.Since(started)
}

func assertLogShareMetadataBudget(t *testing.T, response *httptest.ResponseRecorder, entries int) {
	t.Helper()
	if response.Code != http.StatusOK || response.Body.Len() > maxLogShareMetadataResponseBytes || bytes.Contains(response.Body.Bytes(), []byte(`"text":`)) {
		t.Fatalf("unbounded metadata response: status=%d bytes=%d body-prefix=%q", response.Code, response.Body.Len(), response.Body.Bytes()[:min(256, response.Body.Len())])
	}
	var envelope struct {
		Data publicLogShareResponse `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil || len(envelope.Data.Entries) != entries {
		t.Fatalf("metadata decode/count: entries=%d err=%v", len(envelope.Data.Entries), err)
	}
}

func assertLogShareChunkBudget(t *testing.T, response *httptest.ResponseRecorder, hasMore bool) {
	t.Helper()
	if response.Code != http.StatusOK || response.Body.Len() > maxLogShareChunkResponseBytes {
		t.Fatalf("unbounded chunk response: status=%d bytes=%d", response.Code, response.Body.Len())
	}
	var envelope struct {
		Data logShareChunkPage `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil || envelope.Data.HasMore != hasMore || len([]rune(envelope.Data.Text)) > maxLogShareChunkRunes {
		t.Fatalf("chunk decode/bounds: hasMore=%v runes=%d err=%v", envelope.Data.HasMore, len([]rune(envelope.Data.Text)), err)
	}
}

func TestLogShareDownloadRequiresEveryReadyEntryIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool := newTEST018IsolatedDatabase(t, ctx)
	var shareID int64
	err := pool.QueryRow(ctx, `with owner as (
		insert into users(username,email,password_hash) values('download-owner','download-owner@example.invalid','disabled') returning id
	) insert into log_shares(public_code,owner_user_id,source_type,original_name,status,redaction_version,redaction_applied_version,expires_at)
	select 'complete-zip-test',id,'file','report.zip','ready',$1,$1,now()+interval '1 day' from owner returning id`, logRedactionVersion).Scan(&shareID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `insert into log_share_entries(log_share_id,entry_index,safe_display_name,sanitized_text,byte_size,status)
 values($1,0,'one.log','one',3,'ready'),($1,1,'two.log','two',3,'ready')`, shareID); err != nil {
		t.Fatal(err)
	}
	s := &Server{db: pool}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /s/{code}/download", s.downloadLogShare)
	origin := httptest.NewServer(mux)
	defer origin.Close()
	get := func() ([]byte, int, error) {
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, origin.URL+"/s/complete-zip-test/download", nil)
		if err != nil {
			return nil, 0, err
		}
		res, err := origin.Client().Do(r)
		if err != nil {
			return nil, 0, err
		}
		defer res.Body.Close()
		data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		return data, res.StatusCode, err
	}
	body, status, err := get()
	if err != nil || status != http.StatusOK {
		t.Fatalf("complete download status %d: %v", status, err)
	}
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil || len(zr.File) != 2 {
		t.Fatalf("incomplete initial ZIP: %v", err)
	}
	for i, want := range []string{"one", "two"} {
		file := zr.File[i]
		r, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		text, err := io.ReadAll(r)
		r.Close()
		if err != nil || file.Name != want+".log" || string(text) != want {
			t.Fatalf("entry %d: name=%s body=%q err=%v", i, file.Name, text, err)
		}
	}
	if _, err = pool.Exec(ctx, "update log_share_entries set sanitized_text=null,sanitized_object_key='test-only/non-inline' where log_share_id=$1 and entry_index=1", shareID); err != nil {
		t.Fatal(err)
	}
	body, status, err = get()
	if err == nil && status == http.StatusOK {
		t.Fatalf("incomplete archive reported success with %d bytes", len(body))
	}
}

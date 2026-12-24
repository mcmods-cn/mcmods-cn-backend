package httpapi

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/searchindex"
)

func TestW13ProfileConflictReviewAndObservation(t *testing.T) {
	f := newTEST015ServerFixture(t)
	req := test015Submission("versioned.invalid:25565", f.proof(t, f.editor, "active", "clean", 50))
	badProof := req
	badProof.ProofFileIDs = []string{"!"}
	if b := f.require(t, f.editor, "POST", "/api/v1/servers", badProof, 400); !bytes.Contains(b, []byte("INVALID_SERVER_PROOF")) || !bytes.Contains(b, []byte("proofFileIds")) {
		t.Fatal(string(b))
	}
	if _, err := f.db.Exec(f.ctx, "alter table oss_files rename column source_size_bytes to broken_proof_size"); err != nil {
		t.Fatal(err)
	}
	if b := f.require(t, f.editor, "POST", "/api/v1/servers", req, 503); !bytes.Contains(b, []byte("SERVER_PROOF_UNAVAILABLE")) || bytes.Contains(b, []byte("source_size_bytes")) {
		t.Fatal(string(b))
	}
	if _, err := f.db.Exec(f.ctx, "alter table oss_files rename column broken_proof_size to source_size_bytes"); err != nil {
		t.Fatal(err)
	}
	id, public := f.create(t, f.editor, req)
	ctx := f.ctx
	path := "/api/v1/servers/" + public
	review := "/api/v1/admin/server-reviews/" + public
	grantTEST044Permissions(t, ctx, f.db, f.userIDs[f.otherEditor], "server.edit."+public)
	f.require(t, f.otherEditor, "GET", path, nil, 200)
	before := f.require(t, f.reviewer, "GET", review, nil, 200)
	if !bytes.Contains(before, []byte(`"profileVersion":1`)) {
		t.Fatal(string(before))
	}
	update := updateMinecraftServerRequest{serverProfile: req.serverProfile, BaseProfileVersion: 1}
	update.Mods = []createServerModRequest{}
	bad := update
	bad.MinecraftVersions = []string{"9.99.99"}
	f.require(t, f.otherEditor, "PATCH", path, bad, 400)
	bad = update
	bad.Languages = []string{"not_a_locale"}
	f.require(t, f.otherEditor, "PATCH", path, bad, 400)
	results := make(chan int, 2)
	start := make(chan struct{})
	for i := range 2 {
		go func() {
			<-start
			body := update
			body.Name = fmt.Sprintf("writer %d", i)
			r, err := http.NewRequestWithContext(ctx, "PATCH", f.origin.URL+path, bytes.NewReader(catalogJSON(body)))
			if err != nil {
				t.Error(err)
				results <- 0
				return
			}
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Authorization", "Bearer "+f.otherEditor)
			res, err := f.origin.Client().Do(r)
			if err != nil {
				t.Error(err)
				results <- 0
				return
			}
			defer res.Body.Close()
			data, _ := io.ReadAll(res.Body)
			if res.StatusCode != 200 && !bytes.Contains(data, []byte("SERVER_PROFILE_CHANGED")) {
				t.Error(string(data))
			}
			results <- res.StatusCode
		}()
	}
	close(start)
	codes := []int{<-results, <-results}
	slices.Sort(codes)
	if !slices.Equal(codes, []int{200, 409}) {
		t.Fatal(codes)
	}
	f.require(t, f.denied, "GET", path+"/profiles/1", nil, 403)
	if b := f.require(t, f.otherEditor, "GET", path+"/profiles/1", nil, 200); !bytes.Contains(b, []byte("manual-v1")) || bytes.Contains(b, []byte("observed")) {
		t.Fatal(string(b))
	}
	f.require(t, f.reviewer, "PATCH", review, map[string]any{"status": "approved", "profileVersion": 1}, 409)
	f.require(t, f.reviewer, "PATCH", review, map[string]any{"status": "approved", "profileVersion": 2}, 200)
	b := f.require(t, "", "GET", path, nil, 200)
	if !bytes.Contains(b, []byte(`"declaredMods":[]`)) || !bytes.Contains(b, []byte("observed")) || bytes.Contains(b, []byte("manual-v1")) {
		t.Fatal(string(b))
	}
	update.BaseProfileVersion = 2
	update.Name = "final"
	f.require(t, f.otherEditor, "PATCH", path, update, 200)
	var claim minecraftServerProbeClaim
	claim.id = id
	var updated time.Time
	if err := f.db.QueryRow(ctx, `select next_probe_at,updated_at from minecraft_servers where id=$1`, id).Scan(&claim.nextProbeAt, &updated); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewNRGBA(image.Rect(0, 0, 64, 64))); err != nil {
		t.Fatal(err)
	}
	result := test015ProbeResult(req.Address)
	result.IconDataURI = "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
	persist := func() {
		t.Helper()
		if err := persistMinecraftServerProbe(ctx, f.db, claim, result, nil); err != nil {
			t.Fatal(err)
		}
	}
	persist()
	exec := func(sql string) {
		t.Helper()
		if _, err := f.db.Exec(ctx, sql, id); err != nil {
			t.Fatal(err)
		}
	}
	exec(`delete from search_index_queue where document_type='server' and document_id=$1`)
	stamp := func() string {
		t.Helper()
		var v string
		if err := f.db.QueryRow(ctx, `select m.xmin::text||'/'||e.xmin::text from minecraft_server_mods m join minecraft_server_mod_evidence e on e.server_mod_id=m.id where m.server_id=$1 and e.source='forge_status'`, id).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	initial := stamp()
	exec(`update unresolved_references set status='ignored' where source_type='minecraft_server_mod' and source_id in(select id from minecraft_server_mods where server_id=$1)`)
	exec(`update minecraft_servers set next_probe_at=next_probe_at where id=$1`)
	persist()
	if stamp() != initial {
		t.Fatal("identical observations rewrote evidence")
	}
	var ok bool
	if err := f.db.QueryRow(ctx, `select updated_at=$2 and profile_version=3 and last_complete_at is not null and
 exists(select from project_update_batches where publication_batch_id='server-profile:'||s.id||':3')
 and exists(select from unresolved_references u join minecraft_server_mods m on m.id=u.source_id where m.server_id=s.id and u.source_type='minecraft_server_mod' and u.status='ignored')
 and not exists(select from search_index_queue where document_type='server' and document_id=s.id)
 from minecraft_servers s where id=$1`, id, updated).Scan(&ok); err != nil || !ok {
		t.Fatal("unexpected probe side effect", err)
	}
	iconPath := "/api/v1/server-icons/" + sha256Hex(buf.Bytes())
	directory := f.require(t, "", "GET", "/api/v1/servers?sort=name", nil, 200)
	if !bytes.Contains(directory, []byte(iconPath)) || bytes.Contains(directory, []byte("base64")) {
		t.Fatal(string(directory))
	}
	for _, code := range []int{200, 304} {
		r := httptest.NewRequest("GET", iconPath, nil)
		r.SetPathValue("digest", sha256Hex(buf.Bytes()))
		if code == 304 {
			r.Header.Set("If-None-Match", `"`+sha256Hex(buf.Bytes())+`"`)
		}
		w := httptest.NewRecorder()
		f.server.serverIcon(w, r)
		if w.Code != code || code == 200 && !bytes.Equal(w.Body.Bytes(), buf.Bytes()) {
			t.Fatal(w.Code)
		}
	}
	result.Mods = nil
	result.Modded = false
	result.Loader = ""
	result.ModListComplete = false
	persist()
	if stamp() != initial {
		t.Fatal("incomplete observation erased evidence")
	}
	result.ModListComplete = true
	persist()
	if err := f.db.QueryRow(ctx, `select not modded and mod_list_complete and not exists(select from minecraft_server_mods where server_id=$1) from minecraft_servers where id=$1`, id).Scan(&ok); err != nil || !ok {
		t.Fatal(ok, err)
	}
	cleanupMinecraftServerSamples(ctx, f.db)
	if err := f.db.QueryRow(ctx, "select exists(select from minecraft_server_icons where digest=$1)", sha256Hex(buf.Bytes())).Scan(&ok); err != nil || !ok {
		t.Fatal("live icon collected", err)
	}
	result.IconDataURI = ""
	persist()
	cleanupMinecraftServerSamples(ctx, f.db)
	if err := f.db.QueryRow(ctx, "select not exists(select from minecraft_server_icons where digest=$1)", sha256Hex(buf.Bytes())).Scan(&ok); err != nil || !ok {
		t.Fatal("orphan icon retained", err)
	}
	exec(`delete from minecraft_server_status_samples where server_id=$1`)
	exec(`insert into minecraft_server_status_samples(server_id,checked_at,online,players_online,players_max)
 select $1,now()-i*interval '5 minutes',i<>21,case i when 20 then 100 when 19 then 0 else 5 end,120 from generate_series(1,40)i where i not between 8 and 14`)
	raw := f.require(t, "", "GET", path+"/history?range=24h&resolution=4", nil, 200)
	var history struct {
		Data struct {
			Points []struct {
				PlayersOnline int
				GapBefore     bool
				SampleCount   int
			}
		}
	}
	if err := json.Unmarshal(raw, &history); err != nil {
		t.Fatal(err)
	}
	low, high, gap := false, false, false
	for _, p := range history.Data.Points {
		low = low || p.PlayersOnline == 0
		high = high || p.PlayersOnline == 100
		gap = gap || p.GapBefore
		if p.SampleCount != 33 {
			t.Fatal(p)
		}
	}
	if len(history.Data.Points) > 4 || !low || !high || !gap {
		t.Fatal(string(raw))
	}
	if _, err := f.db.Exec(ctx, `insert into system_settings(key,value) values($1,'{"historyDays":7}') on conflict(key) do update set value=excluded.value`, serverSettingsKey); err != nil {
		t.Fatal(err)
	}
	f.require(t, "", "GET", path+"/history?resolution=3", nil, 400)
	window := decodeTEST022Data[struct {
		Start, End    time.Time
		RetentionDays int
	}](t, f.require(t, "", "GET", path+"/history?range=90d", nil, 200))
	if window.End.Sub(window.Start) != 7*24*time.Hour || window.RetentionDays != 7 {
		t.Fatal(window)
	}
	exec(`insert into minecraft_server_status_samples(server_id,checked_at,online)
 select $1,now()-interval '9 days'-n*interval '1 second',false from generate_series(1,2001)n`)
	lock, err := f.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback(ctx)
	if _, err = lock.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended('minecraft-server-retention',0))`); err != nil {
		t.Fatal(err)
	}
	checkRetention := func(n int) {
		t.Helper()
		cleanupMinecraftServerSamples(ctx, f.db)
		var count int
		if err := f.db.QueryRow(ctx, "select count(*) from minecraft_server_status_samples where server_id=$1", id).Scan(&count); err != nil || count != n {
			t.Fatal(count, err)
		}
	}
	checkRetention(2034)
	if err = lock.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	checkRetention(33)
}

func TestW13StaleServerRanking(t *testing.T) {
	f := newTEST015ServerFixture(t)
	ids := []int64{}
	for i := range 5 {
		ids = append(ids, f.seedServer(t, fmt.Sprintf("rank%d.invalid:25565", i), "approved"))
	}
	if _, err := f.db.Exec(f.ctx, `update minecraft_servers set last_online=id<>$1,languages=case when id=$2 then array['en-US'] else array['zh-CN'] end`, ids[0], ids[1]); err != nil {
		t.Fatal(err)
	}
	// Move a second-page server through a successful probe. The directory
	// key must stay put even though last_checked_at advances.
	reqSQL, err := parseServerCatalogPageRequest(url.Values{"limit": {"2"}, "sort": {"updated"}})
	if err != nil {
		t.Fatal(err)
	}
	page1, more, err := f.server.databaseServerCatalogPage(f.ctx, reqSQL)
	if err != nil || !more || len(page1) != 2 {
		t.Fatal(page1, err)
	}
	cursor := serverCatalogDatabaseNextCursor(reqSQL, page1[1])
	reqSQL.Cursor, err = decodeServerCatalogPageCursor(cursor, reqSQL)
	if err != nil {
		t.Fatal(err)
	}
	page2, _, err := f.server.databaseServerCatalogPage(f.ctx, reqSQL)
	if err != nil || len(page2) != 2 {
		t.Fatal(page2, err)
	}
	claim := minecraftServerProbeClaim{id: page2[0].InternalID}
	if err = f.db.QueryRow(f.ctx, "select next_probe_at from minecraft_servers where id=$1", claim.id).Scan(&claim.nextProbeAt); err != nil {
		t.Fatal(err)
	}
	if err = persistMinecraftServerProbe(f.ctx, f.db, claim, test015ProbeResult("rank.invalid"), nil); err != nil {
		t.Fatal(err)
	}
	again, _, err := f.server.databaseServerCatalogPage(f.ctx, reqSQL)
	if err != nil || len(again) != 2 || again[0].InternalID != claim.id {
		t.Fatal(again, err)
	}
	if _, err = f.db.Exec(f.ctx, `update minecraft_servers set last_online=false where id=$1`, ids[0]); err != nil {
		t.Fatal(err)
	}
	var modID int64
	if err = f.db.QueryRow(f.ctx, `insert into mods(project_code,slug,primary_name,review_status) values('wavealias','w13-private','DirectoryAlias','pending') returning id`).Scan(&modID); err != nil {
		t.Fatal(err)
	}
	if _, err = f.db.Exec(f.ctx, `insert into mod_identifiers(mod_id,identifier,is_primary) values($1,'wave_alias',true)`, modID); err != nil {
		t.Fatal(err)
	}
	if _, err = f.db.Exec(f.ctx, `insert into minecraft_server_mods(server_id,mod_id,raw_mod_id) values($1,$2,'wave_raw')`, ids[4], modID); err != nil {
		t.Fatal(err)
	}
	matches := func(key, value string, want int) {
		t.Helper()
		request, err := parseServerCatalogPageRequest(url.Values{key: {value}, "sort": {"name"}})
		if err != nil {
			t.Fatal(err)
		}
		results, _, err := f.server.databaseServerCatalogPage(f.ctx, request)
		if err != nil || len(results) != want || want == 1 && results[0].InternalID != ids[4] {
			t.Fatal(key, value, results, err)
		}
	}
	matches("mods", "wave_raw", 1)
	matches("mods", "wave_alias", 0)
	matches("q", "DirectoryAlias", 0)
	if _, err = f.db.Exec(f.ctx, `update mods set review_status='approved' where id=$1`, modID); err != nil {
		t.Fatal(err)
	}
	matches("mods", "wave_alias", 1)
	matches("q", "DirectoryAlias", 1)
	var calls atomic.Int64
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		var hits []any
		start := 0
		if n > 1 {
			start = 3
		}
		for i := start; i < min(start+3, len(ids)); i++ {
			hits = append(hits, map[string]any{"document": map[string]any{"internal_id": ids[i], "updated_at": 1700000000 - i}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"found": len(ids) - start, "hits": hits})
	}))
	defer backend.Close()
	s := &Server{db: f.db, search: searchindex.New(config.TypesenseConfig{Enabled: true, URL: backend.URL, APIKey: "test", CollectionPrefix: "test", Timeout: time.Second})}
	s.search.SetReady(true)
	req, err := parseServerCatalogPageRequest(url.Values{"language": {"zh-CN"}, "online": {"true"}, "limit": {"2"}, "sort": {"updated"}})
	if err != nil {
		t.Fatal(err)
	}
	page := s.searchServerPage(f.ctx, req)
	if !page.Used || !page.HasMore || len(page.Items) != 2 || page.Hits[0].InternalID != ids[2] || page.Hits[1].InternalID != ids[3] || calls.Load() != 2 {
		t.Fatal(page, calls.Load())
	}
}

package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"mcmods-cn-backend/internal/security"
)

func TestW12BoundedEscapedSummaryAndEqualSubtrees(t *testing.T) {
	for _, x := range []string{"<>&", "\x01\n\t", "中🔧"} {
		input := strings.Repeat(x, 3000)
		encoded, err := encodeStoredContentChangeValue(input)
		if err != nil || encoded == nil || len(*encoded) > maximumStoredContentChangeValueBytes || !utf8.ValidString(*encoded) {
			t.Fatalf("escaped summary: %v %v", encoded, err)
		}
		var result struct {
			Preview string
			Bytes   int
			SHA256  string
		}
		raw, _ := json.Marshal(input)
		if json.Unmarshal([]byte(*encoded), &result) != nil || !strings.HasPrefix(input, result.Preview) || result.Bytes != len(raw) || len(result.SHA256) != 64 {
			t.Fatal(*encoded)
		}
		tree := map[string]any{input: map[string]any{"value": input}}
		if changes := boundedContentChanges(tree, tree); len(changes) != 0 {
			t.Fatalf("equal subtree created changes: %v", changes)
		}
		if changes := boundedContentChanges(tree, map[string]any{input: map[string]any{"value": "changed"}}); len(changes) != 1 {
			t.Fatal("actual change lost")
		}
	}
}

func TestW12TypedProjectAuthorityAndLoaders(t *testing.T) {
	for _, kind := range []string{"mod", "modpack", "map", "plugin", "shader_pack"} {
		for _, rule := range []string{"project.edit", "project.edit.*", "project.edit.abc123456"} {
			claims := security.Claims{Subject: 1, PermissionRules: []security.PermissionRule{{Code: rule, Allow: true}}}
			if !canEditProjectRevision(claims, kind, "abc123456") {
				t.Errorf("missing %s %s", kind, rule)
			}
			claims.PermissionRules = append(claims.PermissionRules, security.PermissionRule{Code: "project.edit.abc123456", Priority: 1})
			if canEditProjectRevision(claims, kind, "abc123456") {
				t.Errorf("ignored deny for %s", kind)
			}
		}
	}
	for kind, want := range map[string]string{"plugin": "paper", "shader_pack": "iris", "map": "", "mod": "Fabric"} {
		got, v := curseForgeFileCompatibility([]string{"1.21.1", "Paper", "Iris", "Fabric", "Java 17"}, kind)
		if strings.Join(got, ",") != want || !slices.Equal(v, []string{"1.21.1"}) {
			t.Errorf("%s: %v %v", kind, got, v)
		}
	}
}

func TestW12ProviderAnchorsAndCreatorWindow(t *testing.T) {
	ctx := t.Context()
	var loads atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/versions":
			var ids []string
			if err := json.Unmarshal([]byte(r.URL.Query().Get("ids")), &ids); err != nil || len(ids) > 4 {
				t.Errorf("unbounded version batch %v", err)
			}
			out := []any{}
			slices.Reverse(ids)
			for _, id := range ids {
				out = append(out, map[string]any{"id": id, "project_id": "pack", "status": "listed"})
			}
			_ = json.NewEncoder(w).Encode(out)
		case "/mods/search":
			loads.Add(1)
			author := "https://evil.invalid/members/right"
			if r.URL.Query().Get("index") == "1" {
				author = "https://www.curseforge.com/members/right/projects"
			}
			fmt.Fprintf(w, `{"data":[{"authors":[{"name":"right","url":%q,"avatarUrl":"https://media.forgecdn.net/right.png"}]}],"pagination":{"totalCount":2}}`, author)
		case "/mods/18/files":
			offset, _ := strconv.Atoi(r.URL.Query().Get("index"))
			out := []any{}
			for i := offset; i < min(26+offset, 302); i++ {
				out = append(out, map[string]int{"id": i + 1, "modId": 18})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": out, "pagination": map[string]int{"totalCount": 302, "index": offset}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer provider.Close()
	cfg := defaultModImportConfig()
	cfg.Modrinth.BaseURL, cfg.CurseForge.BaseURL = provider.URL, provider.URL
	profile, err := importCurseForgeAuthor(ctx, provider.Client(), cfg, creatorImportReference{Identifier: "right", URL: "https://www.curseforge.com/members/right/projects"})
	if err != nil || profile.Name != "right" || loads.Load() != 2 {
		t.Fatalf("author search: %v %v", profile, err)
	}
	worker := ProjectAutomationWorker{server: &Server{}}
	job := projectAutomationJob{ExternalID: "pack", Manifest: modrinthProjectFileManifest{ID: "pack", Status: "approved"}}
	for i := 0; i < 601; i++ {
		job.Manifest.Versions = append(job.Manifest.Versions, strconv.Itoa(i))
	}
	for i := 0; i < 2; i++ {
		job.Next = &automationCheckpoint{}
		page, err := worker.loadModrinthBatch(ctx, job, cfg)
		if err != nil || len(page) != 4 || page[0].ID != strconv.Itoa(600-4*i) || !job.Next.more() {
			t.Fatalf("page %d: %v %v", i, page, err)
		}
		job.Checkpoint = *job.Next
		job.Manifest.Versions = append(job.Manifest.Versions, "new"+strconv.Itoa(i))
	}
	job = projectAutomationJob{ExternalID: "18", ProjectType: "plugin"}
	count := 0
	for i := 0; i < 15; i++ {
		job.Next = &automationCheckpoint{}
		files, e := forgeFileBatch(ctx, job, cfg)
		if e != nil || len(files) > 25 {
			t.Fatalf("page %d: %v", i, e)
		}
		for _, file := range files {
			count++
			if file.ID != strconv.Itoa(count) {
				t.Fatal("skipped file")
			}
		}
		if !job.Next.more() {
			break
		}
		job.Checkpoint = *job.Next
	}
	if count != 302 {
		t.Fatalf("only %d files traversed", count)
	}
}

func TestW12ForgeIncrementalFailureIsolationIntegration(t *testing.T) {
	db := newOCT02IsolatedDatabase(t, t.Context())
	worker := ProjectAutomationWorker{server: &Server{db: db}}
	var loads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		loads.Add(1)
		if strings.Contains(r.URL.Path, "/2/") {
			http.Error(w, "unavailable", 503)
			return
		}
		fmt.Fprint(w, `{"data":"release notes"}`)
	}))
	defer server.Close()
	cfg := defaultModImportConfig()
	cfg.CurseForge.BaseURL = server.URL
	job := projectAutomationJob{ExternalID: "18", SourceURL: "https://www.curseforge.com/minecraft/texture-packs/test"}
	files := []providerProjectFile{{ID: "1"}, {ID: "2"}, {ID: "3"}}
	for i, want := range []int32{3, 3, 4, 5} {
		if i == 2 {
			files[0].ProviderVersionID = "updated"
		}
		if i == 3 {
			if _, e := db.Exec(t.Context(), `update project_release_cache set next_check_at=now() where file_id='2'`); e != nil {
				t.Fatal(e)
			}
		}
		r, err := worker.forgeReleases(t.Context(), job, cfg, files)
		if err != nil || len(r) != 3 || r[1].Issue == "" || r[0].Body != "release notes" || r[2].URL != job.SourceURL+"/files/3" || loads.Load() != want {
			t.Fatalf("load %d: %v requests %d %v", i, r, loads.Load(), err)
		}
	}
}

func TestW12WithdrawalRecoveryAndExpiryIntegration(t *testing.T) {
	f := newTEST016FileFixture(t)
	base := "/api/v1/projects/mod/" + f.modCode + "/files"
	oss, _ := f.register(t, f.editor, base, "retained.jar")
	id := f.attach(t, f.editor, base, oss)
	path := base + "/" + id
	f.require(t, "", http.MethodGet, path, nil, 401)
	f.require(t, f.denied, http.MethodGet, path, nil, 403)
	for _, state := range []string{"processing", "rejected", "active", "deleted"} {
		switch state {
		case "rejected":
			f.scan(t, oss, "rejected", 200)
		case "active":
			f.scan(t, oss, "clean", 200)
		case "deleted":
			f.require(t, f.editor, http.MethodDelete, path, nil, 200)
		}
		facts := decodeTEST022Data[map[string]any](t, f.require(t, f.editor, http.MethodGet, path, nil, 200))
		if facts["status"] != state || facts["canRestore"] != (state == "deleted") || facts["reasonCode"] != map[string]string{"processing": "scan_pending", "rejected": "scan_rejected"}[state] {
			t.Fatalf("state %v", facts)
		}
	}
	f.require(t, f.editor, http.MethodPatch, path, nil, 200)
	f.assertList(t, "", base, id)
	f.require(t, f.editor, http.MethodDelete, path, nil, 200)
	due := func() {
		if _, e := f.db.Exec(f.ctx, `update project_files set retain_until=now()-interval '1 second',check_after=now() where public_id=$1`, id); e != nil {
			t.Fatal(e)
		}
	}
	due()
	f.require(t, f.editor, http.MethodPatch, path, nil, 409)
	if _, e := f.db.Exec(f.ctx, `update oss_upload_capabilities set max_expires_at=now()+interval '1 hour'`); e != nil {
		t.Fatal(e)
	}
	if e := f.server.releaseExpiredProjectFiles(f.ctx); e != nil {
		t.Fatal(e)
	}
	var status string
	if e := f.db.QueryRow(f.ctx, `select status from oss_files where public_id=$1`, oss).Scan(&status); e != nil || status != "active" {
		t.Fatalf("live grant lost %s %v", status, e)
	}
	if _, e := f.db.Exec(f.ctx, `update oss_upload_capabilities set max_expires_at=now()-interval '1 second',first_issued_at=now()-interval '2 hours',last_issued_at=now()-interval '2 hours'`); e != nil {
		t.Fatal(e)
	}
	due()
	for range 2 {
		if e := f.server.releaseExpiredProjectFiles(f.ctx); e != nil {
			t.Fatal(e)
		}
	}
	var n int
	if e := f.db.QueryRow(f.ctx, `select o.status,(select count(*) from oss_object_deletion_outbox where oss_file_id=o.id) from oss_files o where public_id=$1`, oss).Scan(&status, &n); e != nil || status != "deleted" || n < 2 {
		t.Fatalf("retirement receipts %s %d %v", status, n, e)
	}
}

func TestW12ReviewUnavailableApplicationIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.otherEditor], "project.editor.apply")
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.reviewer], "project.editor.review")
	app := decodeTEST022Data[projectEditorApplicationResponse](t, f.require(t, f.otherEditor, http.MethodPost, "/api/v1/projects/mod/"+f.modCode+"/editor-applications", map[string]string{"proofMarkdown": "Verified independent project application"}, 201))
	if _, err := f.db.Exec(f.ctx, `update mods set review_status='rejected' where id=$1`, f.modID); err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/admin/project-editor-applications/" + app.ID
	f.require(t, f.reviewer, http.MethodPatch, path, map[string]string{"status": "approved"}, 409)
	f.require(t, f.reviewer, http.MethodPatch, path, map[string]string{"status": "rejected"}, 200)
	var closed bool
	if err := f.db.QueryRow(f.ctx, `select status='rejected' and review_note<>'' and reviewed_by=$2 from project_editor_applications where public_id=$1`, app.ID, f.userIDs[f.reviewer]).Scan(&closed); err != nil || !closed {
		t.Fatalf("not closed: %v", err)
	}
}

func TestW12ParentAliasesCreatorIdentityAndVisibilityIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	db := newOCT02IsolatedDatabase(t, ctx)
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	var child, target int64
	if err = tx.QueryRow(ctx, `insert into simple_projects(project_type,slug,primary_name,review_status) values('addon','fixture-child','Child','approved') returning id`).Scan(&child); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `insert into simple_projects(project_type,slug,primary_name,review_status,modrinth_project_id,curseforge_project_id) values('plugin','fixture-target','Target','approved','CaseID','42') returning id`).Scan(&target); err != nil {
		t.Fatal(err)
	}
	parents := []simpleProjectParent{{Type: "plugin", Identifier: "curseforge:42"}, {Type: "plugin", Identifier: "fixture-target"}, {Type: "plugin", Identifier: "modrinth:CaseID"}, {Type: "plugin", Identifier: "CaseID"}}
	batch, err := resolveSimpleProjectParentsTx(ctx, tx, parents)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = batch.insertTx(ctx, tx, child); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err = resolvePendingSimpleProjectReferencesTx(ctx, tx, target, "plugin"); err != nil {
			t.Fatal(err)
		}
	}
	var hits, unmatched, position int
	if err = tx.QueryRow(ctx, `select count(*) filter(where target_id=$2),count(*) filter(where target_id is null),min(display_order) filter(where target_id=$2) from simple_project_parent_refs where project_id=$1`, child, target).Scan(&hits, &unmatched, &position); err != nil || hits != 1 || unmatched != 1 || position != 0 {
		t.Fatalf("alias merge: %d %d %d %v", hits, unmatched, position, err)
	}
	if _, err = tx.Exec(ctx, `insert into creators(kind,name,normalized_name,review_status) values('author','Same','same','approved'),('author','Same','same','approved'),('author','Private','private','pending')`); err != nil {
		t.Fatal(err)
	}
	_, _, _, err = ensureNamedCreatorSnapshotTx(ctx, tx, creatorSnapshot{Kind: "author", Name: "Same"}, 0, "pending", nil)
	var choice *creatorChoiceError
	if !errors.As(err, &choice) || len(choice.Candidates) != 2 {
		t.Fatalf("ambiguous author: %v", err)
	}
	if _, err = tx.Exec(ctx, `insert into content_creator_bindings(subject_type,subject_id,creator_id,status) select 'plugin',$1,id,'approved' from creators where normalized_name in ('same','private')`, target); err != nil {
		t.Fatal(err)
	}
	seen := 0
	if err = publishedProjectAuthors(ctx, tx, []int64{target}, []string{"plugin"}, func(_ int64, a modAuthorPayload) {
		if a.Name != "Same" {
			t.Error("private creator leaked")
		}
		seen++
	}); err != nil || seen != 2 {
		t.Fatalf("published creators %d %v", seen, err)
	}
}

func TestW12StaleRunSnapshotsAndSchedulingIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	db, ctx := f.db, f.ctx
	worker := &ProjectAutomationWorker{server: &Server{db: db}}
	var route, setting int64
	if err := db.QueryRow(ctx, `select id from public_routes where internal_id=$1 and entity_type='mod'`, f.modID).Scan(&route); err != nil {
		t.Fatal(err)
	}
	enableMirrorPublicationFixture(t, ctx, db, route)
	if err := db.QueryRow(ctx, `select id from project_auto_update_settings where project_route_id=$1`, route).Scan(&setting); err != nil {
		t.Fatal(err)
	}
	for _, trigger := range []string{"manual", "scheduled"} {
		var id int64
		if err := db.QueryRow(ctx, `insert into project_auto_update_runs(setting_id,trigger_kind,next_attempt_at) values($1,$2,now()+interval '1 day') returning id`, setting, trigger).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if trigger == "manual" {
			if _, err := db.Exec(ctx, `update project_auto_update_settings set interval_code='month',updated_at=now() where id=$1`, setting); err != nil {
				t.Fatal(err)
			}
			if _, err := worker.processOne(ctx); err != nil {
				t.Fatal(err)
			}
			var pending bool
			if err := db.QueryRow(ctx, `select status='pending' from project_auto_update_runs where id=$1`, id).Scan(&pending); err != nil || !pending {
				t.Fatalf("manual job cancelled by schedule change: %v", err)
			}
			if _, err := db.Exec(ctx, `update project_external_sources set external_project_id='rebound' where project_route_id=$1`, route); err != nil {
				t.Fatal(err)
			}
		}
		if claimed, err := worker.processOne(ctx); err != nil || claimed {
			t.Fatalf("stale run claimed: %v %v", claimed, err)
		}
		var dead bool
		if err := db.QueryRow(ctx, `select status='dead_letter' and last_error_code='source_binding_invalid' and finished_at is not null from project_auto_update_runs where id=$1`, id).Scan(&dead); err != nil || !dead {
			t.Fatalf("%s run still blocks queue: %v", trigger, err)
		}
	}
	page := func(url string, want int) map[string]any {
		w := httptest.NewRecorder()
		worker.server.adminProjectAutomationOverview(w, httptest.NewRequest(http.MethodGet, url, nil).WithContext(ctx))
		if w.Code != want {
			t.Fatalf("history response %d: %s", w.Code, w.Body.String())
		}
		if want != 200 {
			return nil
		}
		return decodeTEST022Data[map[string]any](t, w.Body.Bytes())
	}
	first := page("/?limit=1&projectId="+f.modCode, 200)
	next := first["nextCursor"].(string)
	second := page("/?limit=1&projectId="+f.modCode+"&cursor="+next, 200)
	if second["runs"].([]any)[0].(map[string]any)["externalId"] != "fixture-provider-project" || second["hasMore"] != false {
		t.Fatalf("overwritten source: %v", second)
	}
	page("/?projectId="+f.otherModCode+"&limit=1&cursor="+next, 400)
}

func TestW12AutoApprovedEditAndBatchReplayIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.editor], "project.create.map")
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.reviewer], "project.review")
	snapshot := test014Snapshot(f, "map", "wave-map", "Wave Map", "1.21.1")
	project := test014Create(t, f, snapshot)
	test014Approve(t, f, project.SubmissionRevisionID, f.editor)
	grantTEST044Permissions(t, f.ctx, f.db, f.userIDs[f.editor], "project.edit", "project.no-review."+project.PublicID)
	path := "/api/v1/content-projects/map/" + project.SiteID
	current := decodeTEST022Data[simpleProjectResponse](t, f.require(t, f.editor, http.MethodGet, path+"/editor", nil, 200))
	snapshot.Localizations[0].Summary = "Approved immediately"
	update := map[string]any{"snapshot": snapshot, "baseRevisionId": current.PublishedRevisionID, "changeReason": "edit for W12"}
	edit := decodeTEST022Data[struct {
		ID string `json:"id"`
	}](t, f.require(t, f.editor, http.MethodPut, path, update, 201))
	var n int
	var routeID int64
	if err := f.db.QueryRow(f.ctx, `select count(*),max(b.project_route_id) from review_events e join change_requests q on q.id=e.change_request_id
 join content_revisions v on v.id=q.proposed_revision_id join project_update_batches b on b.revision_id=v.id
 where v.public_id=$1 and e.event_type='published'`, edit.ID).Scan(&n, &routeID); err != nil || n != 1 {
		t.Fatalf("publication chain %d %v", n, err)
	}
	for _, batch := range []string{"A", "B", "B", "A"} {
		tx, err := f.db.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(f.ctx)
		if err = enqueueProjectUpdateEventTx(f.ctx, tx, routeID, 0, 0, "content_updated", []string{"name"}, batch); err != nil {
			t.Fatal(err)
		}
		if err = tx.Commit(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	var valid bool
	if err := f.db.QueryRow(f.ctx, `select count(*)=2 and count(distinct b.event_id)=1 and bool_and(o.available_at=t.next_attempt_at)
    from project_update_batches b join project_update_notification_tasks t on b.event_id=t.event_id
    join nats_outbox o on o.aggregate_id=t.event_id::text and o.aggregate_type='project_update_event'
    where b.project_route_id=$1 and publication_batch_id in ('A','B')`, routeID).Scan(&valid); err != nil || !valid {
		t.Fatalf("missing delayed wake or duplicate merge: %v", err)
	}
}

func TestW12MirrorFailuresDoNotBlockHealthyNeighborIntegration(t *testing.T) {
	f := newTEST013Fixture(t)
	configureSeededAutomationFixture(t, f.ctx, f.db, "project.edit."+f.modCode, "project.no-review."+f.modCode)
	var route int64
	if err := f.db.QueryRow(f.ctx, `select id from public_routes where internal_id=$1 and entity_type='mod'`, f.modID).Scan(&route); err != nil {
		t.Fatal(err)
	}
	enableMirrorPublicationFixture(t, f.ctx, f.db, route)
	for _, id := range []string{"fault", "healthy"} {
		insertBUG035CleanMirror(t, f.ctx, f.db, route, id)
	}
	if _, err := f.db.Exec(f.ctx, `alter table project_files add constraint w12_injected_error check(sha256<>'sha-fault')`); err != nil {
		t.Fatal(err)
	}
	worker := ProjectAutomationWorker{server: &Server{db: f.db}}
	if err := worker.promoteCleanMirrors(f.ctx); err == nil {
		t.Fatal("item failure not reported")
	}
	if err := worker.promoteCleanMirrors(f.ctx); err != nil {
		t.Fatal(err)
	}
	var good bool
	if err := f.db.QueryRow(f.ctx, `select count(*) filter(where status='ready' and external_file_id='healthy')=1 and
   count(*) filter(where promote_attempts=1 and promote_after>now() and external_file_id='fault')=1 from mirrored_project_files`).Scan(&good); err != nil || !good {
		t.Fatalf("bad item blocked queue: %v", err)
	}
}

func TestW12LargeModrinthExport(t *testing.T) {
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/project/pack/version":
			if r.URL.Query().Get("loaders") != `["fabric"]` || r.URL.Query().Get("game_versions") != `["1.21"]` {
				t.Error("missing compatibility filter")
			}
			_ = json.NewEncoder(w).Encode(make([]struct{}, 501))
		case "/project/pack":
			ids := make([]string, 601)
			for i := range ids {
				ids[i] = fmt.Sprintf("ID%d", i)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "pack", "status": "approved", "versions": ids})
		case "/versions":
			calls.Add(1)
			var ids []string
			if json.Unmarshal([]byte(r.URL.Query().Get("ids")), &ids) != nil || len(ids) > 4 {
				t.Error("unbounded export read")
			}
			out := []any{}
			for _, id := range ids {
				v := map[string]any{"id": id, "project_id": "pack", "status": "listed", "version_type": "release", "loaders": []string{"fabric"}, "game_versions": []string{"1.21"}}
				if id == "ID596" {
					v["files"] = []any{map[string]any{"primary": true, "filename": "safe.jar", "url": "https://cdn.modrinth.com/data/pack/versions/ID596/safe.jar", "size": 123, "hashes": map[string]string{"sha1": strings.Repeat("a", 40), "sha512": strings.Repeat("b", 128)}}}
				}
				out = append(out, v)
			}
			_ = json.NewEncoder(w).Encode(out)
		default:
			http.NotFound(w, r)
		}
	}))
	defer provider.Close()
	cfg := defaultModImportConfig()
	cfg.Modrinth.BaseURL = provider.URL
	files, err := (&Server{}).cachedModrinthExportFiles(t.Context(), "pack", "1.21", "fabric", cfg)
	if err != nil || len(files) != 1 || files[0].ProviderVersionID != "ID596" || calls.Load() != 2 {
		t.Fatalf("large filtered export calls=%d files=%v err=%v", calls.Load(), files, err)
	}
}

func TestW12StructuredImportAndInputBoundaries(t *testing.T) {
	for _, tc := range []struct {
		labels  map[string]map[string][]string
		resolve func(string, []string) []string
	}{{simpleProjectCategoryLabels, simpleProjectCategoriesFromExternal}, {simpleProjectFeatureLabels, simpleProjectFeaturesFromExternal}} {
		for kind, labels := range tc.labels {
			for key := range labels {
				if got := tc.resolve(kind, []string{key}); !slices.Equal(got, []string{key}) {
					t.Errorf("%s/%s = %v", kind, key, got)
				}
			}
		}
	}
	if got := simpleProjectCategoriesFromExternal("shader_pack", []string{"semi realistic shaders"}); !slices.Equal(got, []string{"semi_realistic"}) {
		t.Fatal(got)
	}
	for kind, suggest := range map[string]string{"datapack": "vanilla", "shader_pack": "optifine"} {
		draft := simpleProjectDraftFromExternal(simpleProjectImportData{ProjectType: kind})
		if len(draft.Loaders) != 0 || !slices.Equal(draft.SuggestedLoaders, []string{suggest}) || draft.LoaderEvidence != "suggestion" {
			t.Fatal(draft)
		}
	}
	ids, err := proofPublicIDs([]string{" ABC123456 ", "abc123456", ""})
	if err != nil || !slices.Equal(ids, []string{"abc123456"}) {
		t.Fatalf("proof dedup %v %v", ids, err)
	}
	if _, err = proofPublicIDs([]string{"abc123456", "bad"}); err == nil || !strings.Contains(err.Error(), "index 1") {
		t.Fatalf("missing proof index: %v", err)
	}
	if _, ok := projectReferenceIdentity(strings.Repeat("a", 257)); ok {
		t.Fatal("oversized reference")
	}
	if id, ok := projectReferenceIdentity("modrinth:CaseID"); !ok || id != "modrinth:CaseID" {
		t.Fatal(id)
	}
	for field, input := range map[string]func(*projectChangelogSnapshot){
		"eventAt":                    func(s *projectChangelogSnapshot) { s.EventAt = time.Time{} },
		"projectVersion":             func(s *projectChangelogSnapshot) { s.ProjectVersion = strings.Repeat("词", 121) },
		"localizations.bodyMarkdown": func(s *projectChangelogSnapshot) { s.Localizations[0].BodyMarkdown = "" },
	} {
		s := test017Snapshot("release body")
		input(&s)
		var invalid *changelogFieldError
		if err := normalizeProjectChangelogSnapshot(&s); !errors.As(err, &invalid) || invalid.field != field || field == "localizations.bodyMarkdown" && invalid.index != 0 {
			t.Fatalf("%s got %v", field, err)
		}
	}
}

func TestW12CurseForgeClassesSharedOnlyWithinCredentials(t *testing.T) {
	var reads atomic.Int32
	p := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("classesOnly") != "true" || r.URL.Query().Get("gameId") != "432" {
			t.Error("missing classes filter")
		}
		n := reads.Add(1)
		if n == 1 {
			fmt.Fprint(w, `{"data":[{"id":1,"slug":"maps"}]}`)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":1,"slug":"maps"},{"id":2,"slug":"new-section"}]}`)
	}))
	defer p.Close()
	cfg := defaultModImportConfig()
	cfg.CurseForge.BaseURL = p.URL
	cfg.CurseForge.APIKey = "test-one"
	done := make(chan error, 16)
	for range 16 {
		go func() {
			id, e := curseForgeClassID(t.Context(), p.Client(), cfg, nil, "maps")
			if id != 1 || e != nil {
				done <- fmt.Errorf("class %d: %v", id, e)
				return
			}
			done <- nil
		}()
	}
	for range 16 {
		if e := <-done; e != nil {
			t.Error(e)
		}
	}
	if reads.Load() != 1 {
		t.Fatalf("duplicate class reads %d", reads.Load())
	}
	if id, e := curseForgeClassID(t.Context(), p.Client(), cfg, nil, "new-section"); e != nil || id != 2 || reads.Load() != 2 {
		t.Fatalf("refresh %d %v", id, e)
	}
	cfg.CurseForge.APIKey = "test-two"
	if _, e := curseForgeClassID(t.Context(), p.Client(), cfg, nil, "maps"); e != nil || reads.Load() != 3 {
		t.Fatalf("credential scope %v", e)
	}
}

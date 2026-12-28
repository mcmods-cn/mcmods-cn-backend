package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/querycache"
)

// This fixture is synthetic and lives in the marker-owned disposable database
// created by newOCT02IsolatedDatabase. No supplier or object storage is contacted.
func TestModExportEntryAndMetricVisibilityAuditIntegration(t *testing.T) {
	ctx := t.Context()
	pool := newOCT02IsolatedDatabase(t, ctx)
	cfg := config.Load()
	cache := querycache.New(config.RedisConfig{})
	t.Cleanup(func() { _ = cache.Close() })
	s := &Server{db: pool, cfg: cfg, cache: cache}
	var modID, versionID, entityID, actorID int64
	var publicID string
	if err := pool.QueryRow(ctx, `insert into users(username,email,password_hash) values('synthetic_importer','synthetic_importer@invalid.example','fixture') returning id`).Scan(&actorID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `insert into mods(project_code,slug,primary_name,review_status,submitted_by)
 values(new_public_id(),'synthetic-entry-audit','Synthetic entry audit','approved',$1) returning id`, actorID).Scan(&modID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `insert into mod_content_versions(mod_id,label,minecraft_versions,loaders,status)
 values($1,'Synthetic version',array['1.20.1'],array['forge'],'active') returning id`, modID).Scan(&versionID); err != nil {
		t.Fatal(err)
	}
	var archiveID int64
	if err := pool.QueryRow(ctx, `insert into oss_files(object_key,bucket,endpoint,original_name,content_type,size_bytes,uploader_id,status,scan_status)
	values('entry/fixture.zip','fixture','https://storage.invalid','fixture.zip','application/zip',64,$1,'active','clean') returning id`, actorID).Scan(&archiveID); err != nil {
		t.Fatal(err)
	}
	statements := []struct {
		sql  string
		args []any
	}{
		{`insert into catalog_import_packages(id,sha256,archive_file_id,archive_name,schema_version,exporter_version,minecraft_version,loader,manifest,uploaded_by)
 values('entry-audit-package',$1,$2,'synthetic.zip','mcmods-export/v1','fixture','1.20.1','forge','{}',$3)`, []any{strings.Repeat("a", 64), archiveID, actorID}},
		{`insert into catalog_import_jobs(id,mod_id,package_id,target_version_id,importer_version,status)
 values('entry-audit-job',$1,'entry-audit-package',$2,'fixture','ready')`, []any{modID, versionID}},
		{`insert into catalog_import_revisions(id,mod_id,package_id,job_id,target_version_id,revision_no,status,minecraft_version,loader,exporter_version,source_namespace,is_active,submitted_by)
 values('entry-audit-revision',$1,'entry-audit-package','entry-audit-job',$2,1,'ready','1.20.1','forge','fixture','synthetic',true,$3)`, []any{modID, versionID, actorID}},
	}
	for _, statement := range statements {
		if _, err := pool.Exec(ctx, statement.sql, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := pool.QueryRow(ctx, `insert into catalog_entities(identity_key,entity_type) values('synthetic:entry-audit','resource') returning id,public_id`).Scan(&entityID, &publicID); err != nil {
		t.Fatal(err)
	}
	statements = []struct {
		sql  string
		args []any
	}{
		{`insert into game_resources(entity_id,kind_code,canonical_id,namespace,resource_path,owner_mod_id,resolved) values($1,'minecraft.item','synthetic:audit_item','synthetic','audit_item',$2,true)`, []any{entityID, modID}},
		{`insert into mod_resource_bindings(resource_id,mod_id) values($1,$2)`, []any{entityID, modID}},
		{`insert into resource_import_snapshots(id,resource_id,revision_id,registry,names,data)
 values('entry-audit-snapshot',$1,'entry-audit-revision','items','{"en-US":"Synthetic English item","zh-CN":"合成测试物品"}','{}')`, []any{entityID}},
		{`insert into knowledge_pages(entity_id,locale,content_markdown) values($1,'en-US','Synthetic English page'),($1,'zh-CN','合成中文页面')`, []any{entityID}},
	}
	for _, statement := range statements {
		if _, err := pool.Exec(ctx, statement.sql, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	requestEntry := func(query, language string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, "/api/v1/mod-exports/revisions/entry-audit-revision/entry?registry=items&publicId="+publicID+query, nil).WithContext(ctx)
		request.SetPathValue("revisionId", "entry-audit-revision")
		request.Header.Set("Accept-Language", language)
		response := httptest.NewRecorder()
		s.modExportEntryDetail(response, request)
		return response
	}
	decodeEntry := func(t *testing.T, response *httptest.ResponseRecorder) modExportEntryDetailResponse {
		t.Helper()
		if response.Code != http.StatusOK {
			t.Fatalf("entry status=%d body=%s", response.Code, response.Body.String())
		}
		var value struct {
			Data modExportEntryDetailResponse `json:"data"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &value); err != nil {
			t.Fatal(err)
		}
		return value.Data
	}
	t.Run("available versions use the public identity", func(t *testing.T) {
		value := decodeEntry(t, requestEntry("&locale=en-US", "en-US"))
		if len(value.Versions) != 1 || value.Versions[0]["modSiteId"] != "synthetic-entry-audit" {
			t.Fatalf("missing approved version: %#v", value.Versions)
		}
	})
	t.Run("absent locale uses the request preference", func(t *testing.T) {
		value := decodeEntry(t, requestEntry("", "en-US"))
		if value.Name != "Synthetic English item" || value.ContentMarkdown != "Synthetic English page" || value.ContentLocale != "en-US" {
			t.Fatalf("wrong locale resolution: %#v", value)
		}
	})
	t.Run("explicit locale overrides request preference", func(t *testing.T) {
		value := decodeEntry(t, requestEntry("&locale=zh-CN", "en-US"))
		if value.Name != "合成测试物品" || value.ContentMarkdown != "合成中文页面" {
			t.Fatalf("explicit locale ignored: %#v", value)
		}
	})
	t.Run("knowledge page database failure is not a successful empty page", func(t *testing.T) {
		if _, err := pool.Exec(ctx, `alter table knowledge_pages rename to synthetic_saved_knowledge_pages`); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := pool.Exec(ctx, `alter table synthetic_saved_knowledge_pages rename to knowledge_pages`); err != nil {
				t.Error(err)
			}
		})
		response := requestEntry("&locale=en-US", "en-US")
		if response.Code != http.StatusInternalServerError {
			t.Fatalf("database failure hidden: status=%d", response.Code)
		}
	})
	t.Run("secondary knowledge locale", func(t *testing.T) {
		if _, err := pool.Exec(ctx, `insert into knowledge_pages(entity_id,locale,content_markdown) values($1,'fr-FR','Page française')`, entityID); err != nil {
			t.Fatal(err)
		}
		got := decodeEntry(t, requestEntry("&locale=de-DE&secondaryLocale=fr-FR", "de-DE"))
		if got.ContentMarkdown != "Page française" || got.ContentLocale != "fr-FR" {
			t.Fatalf("wrong secondary knowledge page %q %q", got.ContentLocale, got.ContentMarkdown)
		}
	})
	t.Run("cold missing locale cannot open its sibling archive", func(t *testing.T) {
		if _, err := pool.Exec(ctx, `insert into catalog_import_locales(revision_id,locale) values('entry-audit-revision','en-US')`); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `insert into catalog_import_media(revision_id,asset_path,media_kind,oss_file_id,sha256,content_type,byte_length)
			values('entry-audit-revision','_locales/en-US.json.gz',$1,$2,$3,'application/gzip',10)`, exportLocaleBundleKind, archiveID, strings.Repeat("a", 64)); err != nil {
			t.Fatal(err)
		}
		values, err := s.loadExportLocaleBundle(ctx, "entry-audit-revision", "fr-FR")
		if err != nil || len(values) != 0 {
			t.Fatalf("cold missing locale opened another file: %v %v", values, err)
		}
	})
	t.Run("tag counts include only public members", func(t *testing.T) {
		var tagID, hiddenID int64
		if err := pool.QueryRow(ctx, `insert into catalog_entities(identity_key,entity_type,archived_at) values('synthetic:hidden-item','resource',now()) returning id`).Scan(&hiddenID); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `insert into catalog_entities(identity_key,entity_type) values('synthetic:tag-audit','tag') returning id`).Scan(&tagID); err != nil {
			t.Fatal(err)
		}
		for _, stmt := range []struct {
			sql  string
			args []any
		}{
			{`insert into game_resources(entity_id,kind_code,canonical_id,namespace,resource_path,resolved) values($1,'minecraft.item','synthetic:hidden','synthetic','hidden',true)`, []any{hiddenID}},
			{`insert into catalog_tags(entity_id,registry,canonical_id) values($1,'minecraft:item','synthetic:tag-audit')`, []any{tagID}},
			{`insert into tag_import_snapshots(id,tag_id,revision_id,member_count) values('tag-audit-snapshot',$1,'entry-audit-revision',2)`, []any{tagID}},
			{`insert into tag_import_members(tag_snapshot_id,resource_id,raw_member_id,ordinal) values('tag-audit-snapshot',$1,'visible',0),('tag-audit-snapshot',$2,'hidden',1)`, []any{entityID, hiddenID}},
		} {
			if _, err := pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
				t.Fatal(err)
			}
		}
		for _, want := range []int{1, 0} {
			if want == 0 {
				if _, err := pool.Exec(ctx, "update catalog_entities set archived_at=now() where id=$1", entityID); err != nil {
					t.Fatal(err)
				}
			}
			rec := httptest.NewRecorder()
			s.catalogTags(rec, httptest.NewRequest(http.MethodGet, "/api/v1/tags?canonicalId=synthetic:tag-audit", nil).WithContext(ctx))
			var page struct {
				Data struct{ Items []struct{ MemberCount int } }
			}
			if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &page) != nil || len(page.Data.Items) != 1 || page.Data.Items[0].MemberCount != want {
				t.Fatalf("tag list want %d: %d %s", want, rec.Code, rec.Body)
			}
			members, err := s.catalogTagMemberRows(ctx, tagID, "en-US", "zh-CN", true)
			if err != nil || len(members) != want {
				t.Fatalf("tag detail want %d: %#v %v", want, members, err)
			}
		}
		if _, err := pool.Exec(ctx, "update catalog_entities set archived_at=null where id=$1", entityID); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("community resource filter and cover revalidate publication", func(t *testing.T) {
		sealed, err := s.sealSystemSetting(ossConfigPayload{Enabled: true, Region: "cn-hangzhou", PublicEndpoint: "https://storage.invalid", Endpoint: "https://oss-cn-hangzhou.aliyuncs.com", Bucket: "fixture", AccessKeyID: "test-only", AccessKeySecret: "test-only"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Exec(ctx, `insert into system_settings(key,value) values('oss.aliyun',$1::jsonb) on conflict(key) do update set value=excluded.value`, sealed); err != nil {
			t.Fatal(err)
		}
		var coverID, postID int64
		var coverPublicID string
		if err := pool.QueryRow(ctx, `insert into oss_files(region,api_endpoint,stored_sha256,raster_digest,object_key,bucket,endpoint,original_name,content_type,size_bytes,uploader_id,status,scan_status)
			values('cn-hangzhou','https://oss-cn-hangzhou.aliyuncs.com',repeat('a',64),repeat('a',64),'community/audit.png','fixture','https://storage.invalid','audit.png','image/png',64,$1,'active','pending') returning id,public_id`, actorID).Scan(&coverID, &coverPublicID); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `insert into community_posts(kind,category,author_id,title,source_locale,cover_file_id,review_status,published_at)
			values('tutorial','other',$1,'Community fixture','en-US',$2,'approved',now()) returning id`, actorID, coverID).Scan(&postID); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `insert into community_post_resource_refs(post_id,kind_code,resource_id) values($1,'minecraft.item',$2)`, postID, entityID); err != nil {
			t.Fatal(err)
		}
		verify := func(count int, cover string) {
			t.Helper()
			rec := httptest.NewRecorder()
			s.communityPosts(rec, httptest.NewRequest(http.MethodGet, "/api/v1/community/posts?kind=tutorial&resourceId="+publicID, nil).WithContext(ctx))
			var page struct{ Data communityPostPageResponse }
			if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &page) != nil || len(page.Data.Items) != count {
				t.Fatalf("community page want %d: %d %s", count, rec.Code, rec.Body)
			}
			if count != 0 && (page.Data.Items[0].CoverFileID != cover || (cover == "" && page.Data.Items[0].CoverURL != "")) {
				t.Fatalf("unexpected cover %q %q", page.Data.Items[0].CoverFileID, page.Data.Items[0].CoverURL)
			}
		}
		verify(1, "")
		if _, err := pool.Exec(ctx, "update oss_files set scan_status='clean' where id=$1", coverID); err != nil {
			t.Fatal(err)
		}
		verify(1, coverPublicID)
		if _, err := pool.Exec(ctx, "update catalog_entities set archived_at=now() where id=$1", entityID); err != nil {
			t.Fatal(err)
		}
		verify(0, "")
		if _, err := pool.Exec(ctx, "update catalog_entities set archived_at=null where id=$1", entityID); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("unpublished snapshot cannot decorate public versions", func(t *testing.T) {
		if _, err := pool.Exec(ctx, `update catalog_import_revisions set is_active=false,status='rejected' where id='entry-audit-revision'`); err != nil {
			t.Fatal(err)
		}
		if got := requestEntry("&locale=en-US", "en-US"); got.Code != http.StatusForbidden {
			t.Fatalf("rejected revision returned %d: %s", got.Code, got.Body)
		}
		row := map[string]any{"publicId": publicID}
		if err := s.decorateResourceVersionRows(ctx, []map[string]any{row}, "en-US", "zh-CN"); err != nil {
			t.Fatal(err)
		}
		for _, v := range row["versions"].([]map[string]any) {
			if v["revisionId"] == "entry-audit-revision" {
				t.Fatalf("rejected snapshot leaked: %#v", v)
			}
		}
	})
}

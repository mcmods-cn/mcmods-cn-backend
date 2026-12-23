package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/database"
)

// This test exercises the real PostgreSQL JSON aggregation used by the public
// manual-resource endpoints. It is opt-in because it creates a short-lived,
// committed fixture so the handlers can query it through their pool.
func TestModContentResourceVersionDetailsIntegration(t *testing.T) {
	databaseURL := os.Getenv("MCMODS_TEST_DATABASE_URL")
	if databaseURL == "" {
		if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" {
			t.Skip("set MCMODS_TEST_DATABASE_URL or MCMODS_RUN_DB_INTEGRATION=1 to run the mod content resource integration test")
		}
		databaseURL = config.Load().DB.ConnString()
	}
	ctx := context.Background()
	poolConfig, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	ephemeral := os.Getenv("MCMODS_RUN_DB_INTEGRATION") == "1"
	if ephemeral {
		poolConfig.MaxConns = 1
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if ephemeral {
		if err = database.InstallEphemeralSchema(ctx, pool); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if dropErr := database.DropEphemeralSchema(context.Background(), pool); dropErr != nil {
				t.Errorf("drop ephemeral schema: %v", dropErr)
			}
		}()
	}

	suffix := time.Now().UnixNano() % 1_000_000
	projectCode := fmt.Sprintf("mcr%06d", suffix)
	resourcePublicID := fmt.Sprintf("rcr%06d", suffix)
	slug := fmt.Sprintf("content-resource-smoke-%06d", suffix)
	resourceIdentityKey := fmt.Sprintf("resource:content-resource-smoke:%06d", suffix)
	canonicalID := fmt.Sprintf("smokemod:gear_%06d", suffix)
	var modID, resourceID, detailedVersionID int64
	if err = pool.QueryRow(ctx, `insert into mods(project_code,slug,primary_name,review_status)
		values($1,$2,'Content resource smoke','approved') returning id`, projectCode, slug).Scan(&modID); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = pool.Exec(ctx, `delete from mods where id=$1`, modID)
		_, _ = pool.Exec(ctx, `delete from catalog_entities where id=$1`, resourceID)
	}()
	if err = pool.QueryRow(ctx, `insert into catalog_entities(identity_key,public_id,entity_type,status)
		values($1,$2,'resource','active') returning id`, resourceIdentityKey, resourcePublicID).Scan(&resourceID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `insert into game_resources(entity_id,kind_code,canonical_id,namespace,resource_path,owner_mod_id,resolved)
		values($1,'minecraft.item',$2,'smokemod',$3,$4,true)`, resourceID, canonicalID, fmt.Sprintf("gear_%06d", suffix), modID); err != nil {
		t.Fatal(err)
	}
	var detailedVersionPublicID, missingVersionPublicID string
	if err = pool.QueryRow(ctx, `insert into mod_content_versions(mod_id,label,minecraft_versions,loaders,mod_version,status)
		values($1,'1.20.1 / Forge',array['1.20.1'],array['forge'],'1.0.0','active') returning id,public_id`, modID).Scan(&detailedVersionID, &detailedVersionPublicID); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `insert into mod_content_versions(mod_id,label,minecraft_versions,loaders,mod_version,status)
		values($1,'1.21.1 / NeoForge',array['1.21.1'],array['neoforge'],'2.0.0','active') returning public_id`, modID).Scan(&missingVersionPublicID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `insert into mod_resource_bindings(resource_id,mod_id) values($1,$2)`, resourceID, modID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `insert into mod_resource_version_details(resource_id,version_id,default_locale,definition,status)
		values($1,$2,'zh-CN','{"hardness":3,"tool":"pickaxe"}'::jsonb,'active')`, resourceID, detailedVersionID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `insert into mod_resource_version_detail_localizations(resource_id,version_id,locale,name,summary,content_markdown)
		values($1,$2,'zh-CN','版本名称','版本简介','版本正文')`, resourceID, detailedVersionID); err != nil {
		t.Fatal(err)
	}
	var templateID, sectionID, categoryID int64
	var sectionPublicID, categoryPublicID string
	if err = pool.QueryRow(ctx, `select id from mod_content_templates where builtin order by id limit 1`).Scan(&templateID); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `insert into mod_content_sections(mod_id,version_id,template_id,default_locale,display_mode,status)
		values($1,$2,$3,'zh-CN','compact','active') returning id,public_id`, modID, detailedVersionID, templateID).Scan(&sectionID, &sectionPublicID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `insert into mod_content_section_localizations(section_id,locale,name,description)
		values($1,'zh-CN','测试分类','测试分类简介')`, sectionID); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `insert into mod_content_sections(mod_id,version_id,template_id,parent_id,default_locale,display_mode,status)
		values($1,$2,$3,$4,'zh-CN','compact','active') returning id,public_id`, modID, detailedVersionID, templateID, sectionID).Scan(&categoryID, &categoryPublicID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `insert into mod_content_section_localizations(section_id,locale,name,description)
		values($1,'zh-CN','Nested category','Nested category description')`, categoryID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `insert into mod_content_section_resources(section_id,version_id,resource_id,ordinal)
		values($1,$2,$3,0)`, categoryID, detailedVersionID, resourceID); err != nil {
		t.Fatal(err)
	}

	server := &Server{db: pool}
	listRequest := httptest.NewRequest(http.MethodGet, "/api/v1/mods/"+slug+"/content-resources", nil)
	listRequest.SetPathValue("siteId", slug)
	listResponse := httptest.NewRecorder()
	server.modContentResources(listResponse, listRequest)
	if listResponse.Code != http.StatusOK {
		t.Fatalf("list returned %d: %s", listResponse.Code, listResponse.Body.String())
	}
	var listPayload struct {
		Data struct {
			Items []struct {
				PublicID string `json:"publicId"`
				Details  []struct {
					VersionPublicID string         `json:"versionPublicId"`
					Definition      map[string]any `json:"definition"`
				} `json:"details"`
			} `json:"items"`
		} `json:"data"`
	}
	if err = json.Unmarshal(listResponse.Body.Bytes(), &listPayload); err != nil {
		t.Fatal(err)
	}
	if len(listPayload.Data.Items) != 1 || len(listPayload.Data.Items[0].Details) != 1 || listPayload.Data.Items[0].Details[0].VersionPublicID != detailedVersionPublicID || listPayload.Data.Items[0].Details[0].Definition != nil || strings.Contains(listResponse.Body.String(), `"localizations"`) {
		t.Fatalf("unexpected resource list payload: %s", listResponse.Body.String())
	}

	sectionRequest := httptest.NewRequest(http.MethodGet, "/api/v1/mods/"+slug+"/content-sections", nil)
	sectionRequest.SetPathValue("siteId", slug)
	sectionResponse := httptest.NewRecorder()
	server.modContentSections(sectionResponse, sectionRequest)
	if sectionResponse.Code != http.StatusOK {
		t.Fatalf("sections returned %d: %s", sectionResponse.Code, sectionResponse.Body.String())
	}
	var sectionPayload struct {
		Data struct {
			Items []struct {
				PublicID      string          `json:"publicId"`
				ParentID      string          `json:"parentPublicId"`
				ResourceCount int             `json:"resourceCount"`
				Resources     json.RawMessage `json:"resources"`
			} `json:"items"`
		} `json:"data"`
	}
	if err = json.Unmarshal(sectionResponse.Body.Bytes(), &sectionPayload); err != nil {
		t.Fatal(err)
	}
	if len(sectionPayload.Data.Items) != 2 || sectionPayload.Data.Items[0].PublicID != sectionPublicID ||
		sectionPayload.Data.Items[0].ResourceCount != 1 || len(sectionPayload.Data.Items[0].Resources) != 0 ||
		sectionPayload.Data.Items[1].ParentID != sectionPublicID {
		t.Fatalf("unexpected content section payload: %s", sectionResponse.Body.String())
	}

	sectionPageRequest := httptest.NewRequest(http.MethodGet, "/api/v1/mods/"+slug+"/content-sections/section/resources?locale=zh-CN&limit=20", nil)
	sectionPageRequest.SetPathValue("siteId", slug)
	sectionPageRequest.SetPathValue("sectionId", sectionPublicID)
	sectionPageResponse := httptest.NewRecorder()
	server.modContentSectionResources(sectionPageResponse, sectionPageRequest)
	if sectionPageResponse.Code != http.StatusOK {
		t.Fatalf("section resource page returned %d: %s", sectionPageResponse.Code, sectionPageResponse.Body.String())
	}
	var sectionPagePayload struct {
		Data struct {
			Total int `json:"total"`
			Items []struct {
				SectionPublicID string            `json:"sectionPublicId"`
				CanonicalID     string            `json:"canonicalId"`
				KindCode        string            `json:"kindCode"`
				Names           map[string]string `json:"names"`
				Definition      map[string]any    `json:"definition"`
			} `json:"items"`
			Categories []struct {
				ParentPublicID string `json:"parentPublicId"`
			} `json:"categories"`
		} `json:"data"`
	}
	if err = json.Unmarshal(sectionPageResponse.Body.Bytes(), &sectionPagePayload); err != nil {
		t.Fatal(err)
	}
	if sectionPagePayload.Data.Total != 1 || len(sectionPagePayload.Data.Items) != 1 || sectionPagePayload.Data.Items[0].CanonicalID != canonicalID ||
		sectionPagePayload.Data.Items[0].KindCode != "minecraft.item" || sectionPagePayload.Data.Items[0].SectionPublicID == sectionPublicID ||
		len(sectionPagePayload.Data.Categories) != 1 || sectionPagePayload.Data.Categories[0].ParentPublicID != sectionPublicID ||
		len(sectionPagePayload.Data.Items[0].Definition) != 0 {
		t.Fatalf("unexpected paginated content section payload: %s", sectionPageResponse.Body.String())
	}

	layoutTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer layoutTx.Rollback(ctx)
	var actorID, revisionID int64
	if err = layoutTx.QueryRow(ctx, `insert into users(username,email,password_hash,email_verified)
		values($1,$2,'test',true) returning id`, "layout-user-"+projectCode, "layout-"+projectCode+"@example.invalid").Scan(&actorID); err != nil {
		t.Fatal(err)
	}
	advancementParentPublicID := fmt.Sprintf("apr%06d", suffix)
	advancementChildPublicID := fmt.Sprintf("ach%06d", suffix)
	advancementParentCanonicalID := fmt.Sprintf("smokemod:root_%06d", suffix)
	advancementChildCanonicalID := fmt.Sprintf("smokemod:child_%06d", suffix)
	var advancementParentID, advancementChildID int64
	if err = layoutTx.QueryRow(ctx, `insert into catalog_entities(identity_key,public_id,entity_type,status)
		values($1,$2,'resource','active') returning id`,
		"resource:"+advancementParentCanonicalID, advancementParentPublicID).Scan(&advancementParentID); err != nil {
		t.Fatal(err)
	}
	if err = layoutTx.QueryRow(ctx, `insert into catalog_entities(identity_key,public_id,entity_type,status)
		values($1,$2,'resource','active') returning id`,
		"resource:"+advancementChildCanonicalID, advancementChildPublicID).Scan(&advancementChildID); err != nil {
		t.Fatal(err)
	}
	if _, err = layoutTx.Exec(ctx, `insert into game_resources(entity_id,kind_code,canonical_id,namespace,resource_path,owner_mod_id,resolved)
		values($1,'minecraft.advancement',$2,'smokemod',$3,$5,true),
		      ($4,'minecraft.advancement',$6,'smokemod',$7,$5,true)`,
		advancementParentID, advancementParentCanonicalID, fmt.Sprintf("root_%06d", suffix),
		advancementChildID, modID, advancementChildCanonicalID, fmt.Sprintf("child_%06d", suffix)); err != nil {
		t.Fatal(err)
	}
	if _, err = layoutTx.Exec(ctx, `insert into mod_resource_bindings(resource_id,mod_id) values($1,$3),($2,$3)`,
		advancementParentID, advancementChildID, modID); err != nil {
		t.Fatal(err)
	}
	if _, err = layoutTx.Exec(ctx, `insert into mod_resource_version_details(resource_id,version_id,default_locale,definition,status)
		values($1,$3,'en-US','{"criterion":"parent"}'::jsonb,'active'),
		      ($2,$3,'en-US','{"criterion":"child"}'::jsonb,'active')`,
		advancementParentID, advancementChildID, detailedVersionID); err != nil {
		t.Fatal(err)
	}
	if err = layoutTx.QueryRow(ctx, `insert into content_revisions(entity_type,entity_id,aggregate_type,aggregate_key,revision_no,snapshot,snapshot_hash,created_by,source)
		select route.entity_type,route.internal_id,'mod_content_section',$1,1,'{}'::jsonb,$2,$3,'test'
		from public_routes route where route.public_id=$1 and route.entity_type='mod_content_section' returning id`,
		sectionPublicID, "layout-"+projectCode, actorID).Scan(&revisionID); err != nil {
		t.Fatal(err)
	}
	newCategoryPublicID := fmt.Sprintf("cat%06d", suffix)
	layout := modContentLayoutEdit{
		VersionPublicID:     detailedVersionPublicID,
		RootSectionPublicID: sectionPublicID,
		DisplayMode:         "compact",
		Categories: []modContentLayoutCategoryEdit{
			{PublicID: categoryPublicID, ParentPublicID: sectionPublicID, DefaultLocale: "zh-CN", Ordinal: 0,
				Localizations: []catalogLocalizationEdit{{Locale: "zh-CN", Name: "Nested category"}}},
			{PublicID: newCategoryPublicID, ParentPublicID: categoryPublicID, DefaultLocale: "zh-CN", Ordinal: 0,
				Localizations: []catalogLocalizationEdit{{Locale: "zh-CN", Name: "Nested child"}}},
		},
		Resources: []modContentLayoutResourceEdit{
			{ResourcePublicID: resourcePublicID, SectionPublicID: newCategoryPublicID, Ordinal: 0},
			{ResourcePublicID: advancementParentPublicID, SectionPublicID: newCategoryPublicID, Ordinal: 1,
				Advancement: &modContentAdvancementLayoutEdit{GroupID: "advancement:test", X: 1.5, Y: 2.5}},
			{ResourcePublicID: advancementChildPublicID, SectionPublicID: newCategoryPublicID, Ordinal: 2,
				Advancement: &modContentAdvancementLayoutEdit{
					ParentResourcePublicID: advancementParentPublicID,
					GroupID:                "advancement:test",
					X:                      3.5,
					Y:                      4.5,
				}},
		},
	}
	if err = publishModContentLayoutTx(ctx, layoutTx, revisionID, modContentSnapshot{
		Kind: "layout", Operation: "edit", ModID: modID, PublicID: sectionPublicID, Layout: &layout,
	}, actorID); err != nil {
		t.Fatal(err)
	}
	var publishedRevisionID int64
	var movedSectionPublicID string
	if err = layoutTx.QueryRow(ctx, `select published_revision_id from mod_content_sections where id=$1`, sectionID).Scan(&publishedRevisionID); err != nil {
		t.Fatal(err)
	}
	if err = layoutTx.QueryRow(ctx, `select section.public_id from mod_content_section_resources member
		join mod_content_sections section on section.id=member.section_id
		where member.resource_id=$1 and member.version_id=$2`, resourceID, detailedVersionID).Scan(&movedSectionPublicID); err != nil {
		t.Fatal(err)
	}
	if publishedRevisionID != revisionID || movedSectionPublicID != newCategoryPublicID {
		t.Fatalf("layout publication did not move the resource atomically: revision=%d section=%s", publishedRevisionID, movedSectionPublicID)
	}
	var advancementParentDefinition, advancementChildDefinition []byte
	if err = layoutTx.QueryRow(ctx, `select definition from mod_resource_version_details
		where resource_id=$1 and version_id=$2`, advancementParentID, detailedVersionID).Scan(&advancementParentDefinition); err != nil {
		t.Fatal(err)
	}
	if err = layoutTx.QueryRow(ctx, `select definition from mod_resource_version_details
		where resource_id=$1 and version_id=$2`, advancementChildID, detailedVersionID).Scan(&advancementChildDefinition); err != nil {
		t.Fatal(err)
	}
	var parentDefinition, childDefinition map[string]any
	if err = json.Unmarshal(advancementParentDefinition, &parentDefinition); err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(advancementChildDefinition, &childDefinition); err != nil {
		t.Fatal(err)
	}
	parentDisplay, _ := parentDefinition["display"].(map[string]any)
	childDisplay, _ := childDefinition["display"].(map[string]any)
	if parentDefinition["criterion"] != "parent" || parentDefinition["parentId"] != nil || parentDefinition["parent"] != nil ||
		parentDisplay["x"] != float64(1.5) || parentDisplay["y"] != float64(2.5) {
		t.Fatalf("unexpected parent advancement layout: %#v", parentDefinition)
	}
	if childDefinition["criterion"] != "child" || childDefinition["parentId"] != advancementParentCanonicalID || childDefinition["parent"] != nil ||
		childDisplay["x"] != float64(3.5) || childDisplay["y"] != float64(4.5) {
		t.Fatalf("unexpected child advancement layout: %#v", childDefinition)
	}
	// Reimport updates upstream content while retaining only the explicit
	// graph override. Removing that override should expose the new source.
	var protected, reset bool
	if err = layoutTx.QueryRow(ctx, `update mod_resource_version_details set projection_source='import', import_source_namespace='smokemod',
	import_source_kind='minecraft.advancement',import_revision_id='reimport',definition='{"criterion":"fresh","parent":"remote","display":{"x":22,"title":"new"}}'
	where resource_id=$1 and version_id=$2 returning definition->>'criterion'='fresh' and definition->>'parentId'=$3 and not definition?'parent'
	and definition#>>'{display,title}'='new' and definition#>>'{display,x}'='3.5'`, advancementChildID, detailedVersionID, advancementParentCanonicalID).Scan(&protected); err != nil || !protected {
		t.Fatal("lost advancement override", err)
	}
	if err = layoutTx.QueryRow(ctx, `update mod_resource_version_details set advancement_override=null,definition='{"display":{"x":22}}'
	where resource_id=$1 and version_id=$2 returning definition#>>'{display,x}'='22' and not definition?'parentId'`, advancementChildID, detailedVersionID).Scan(&reset); err != nil || !reset {
		t.Fatal("could not release advancement override", err)
	}
	if err = layoutTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	detailRequest := httptest.NewRequest(http.MethodGet, "/api/v1/mods/"+slug+"/content-resources/"+resourcePublicID, nil)
	detailRequest.SetPathValue("siteId", slug)
	detailRequest.SetPathValue("resourceId", resourcePublicID)
	detailResponse := httptest.NewRecorder()
	server.modContentResource(detailResponse, detailRequest)
	if detailResponse.Code != http.StatusOK {
		t.Fatalf("detail returned %d: %s", detailResponse.Code, detailResponse.Body.String())
	}
	var detailPayload struct {
		Data struct {
			Details []struct {
				VersionPublicID string         `json:"versionPublicId"`
				Definition      map[string]any `json:"definition"`
			} `json:"details"`
			Versions []struct {
				PublicID  string `json:"publicId"`
				HasDetail bool   `json:"hasDetail"`
			} `json:"versions"`
		} `json:"data"`
	}
	if err = json.Unmarshal(detailResponse.Body.Bytes(), &detailPayload); err != nil {
		t.Fatal(err)
	}
	if len(detailPayload.Data.Details) != 1 || detailPayload.Data.Details[0].VersionPublicID != detailedVersionPublicID || detailPayload.Data.Details[0].Definition["hardness"] != float64(3) || len(detailPayload.Data.Versions) != 2 {
		t.Fatalf("unexpected resource detail payload: %s", detailResponse.Body.String())
	}
	states := map[string]bool{}
	for _, version := range detailPayload.Data.Versions {
		states[version.PublicID] = version.HasDetail
	}
	if !states[detailedVersionPublicID] || states[missingVersionPublicID] {
		t.Fatalf("version content was inherited across versions: %s", detailResponse.Body.String())
	}
}

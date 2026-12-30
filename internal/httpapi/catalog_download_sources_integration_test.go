package httpapi

import (
	"net/http"
	"strings"
	"testing"

	"mcmods-cn-backend/internal/config"
)

func TestCatalogDownloadSourcesTrackTheFileListAndProviderBindingsIntegration(t *testing.T) {
	f := newTEST016FileFixture(t)
	var packID string
	if _, err := f.db.Exec(f.ctx, `update mods set curseforge_project_id='',modrinth_project_id='' where id=$1`, f.modID); err != nil {
		t.Fatal(err)
	}
	if err := f.db.QueryRow(f.ctx, `insert into modpacks(slug,primary_name,review_status,submitted_by)
		values('catalog-download-fixture','Catalog download fixture','approved',$1) returning public_id`, f.userIDs[f.editor]).Scan(&packID); err != nil {
		t.Fatal(err)
	}
	check := func(collection, id string, want bool) {
		t.Helper()
		before := f.requests.Load()
		catalog := decodeTEST022Data[struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
		}](t,
			f.require(t, "", http.MethodGet, "/api/v1/"+collection+"?feature=downloads", nil, http.StatusOK))
		var found bool
		for _, item := range catalog.Items {
			if item.ID == id {
				found = true
			}
		}
		if found != want || f.requests.Load() != before {
			t.Fatalf("%s source filter: found=%v, want=%v, storage requests=%d", collection, found, want, f.requests.Load()-before)
		}
	}
	check("mods", f.modCode, false)
	check("modpacks", packID, false)
	base := "/api/v1/projects/mod/" + f.modCode + "/files"
	file, _ := f.register(t, f.editor, base, "source-filter.jar")
	id := f.attach(t, f.editor, base, file)
	f.assertList(t, "", base)
	check("mods", f.modCode, false)
	f.scan(t, file, "clean", http.StatusOK)
	f.assertList(t, "", base, id)
	check("mods", f.modCode, true)
	f.scan(t, file, "rejected", http.StatusOK)
	f.assertList(t, "", base)
	check("mods", f.modCode, false)
	if _, err := f.db.Exec(f.ctx, `update modpacks set modrinth_project_id='fixture-provider' where public_id=$1`, packID); err != nil {
		t.Fatal(err)
	}
	check("modpacks", packID, true)

	if _, err := f.db.Exec(f.ctx, `update mods set modrinth_project_id='external-source',curseforge_project_id='1234' where id=$1`, f.modID); err != nil {
		t.Fatal(err)
	}
	check("mods", f.modCode, true)
	t.Setenv("CATALOG_LINK_ONLY_PROJECT_IDS", " "+strings.ToUpper(f.modCode)+", ,"+packID)
	f.server.cfg.LinkOnlyProjectIDs = config.Load().LinkOnlyProjectIDs
	check("mods", f.modCode, false)
	check("modpacks", packID, false)
	for _, source := range []string{"modrinth", "curseforge"} {
		list := decodeTEST022Data[struct {
			Items     []projectFileItem
			Providers map[string]bool
		}](t, f.require(t, "", "GET", base+"?source="+source, nil, 200))
		if len(list.Items) != 0 || list.Providers[source] || !list.Providers["internal"] {
			t.Fatalf("unexpected %s file availability", source)
		}
		f.require(t, "", "POST", base+"/"+source+"/1234/download", nil, 404)
	}
	var upstream string
	if err := f.db.QueryRow(f.ctx, "select modrinth_project_id from mods where id=$1", f.modID).Scan(&upstream); err != nil || upstream != "external-source" {
		t.Fatal("provider attribution changed")
	}
	file, _ = f.register(t, f.editor, base, "link-only-internal.jar")
	id = f.attach(t, f.editor, base, file)
	f.scan(t, file, "clean", http.StatusOK)
	f.assertList(t, "", base, id)
	check("mods", f.modCode, true)
	f.server.cfg.LinkOnlyProjectIDs = nil
	check("modpacks", packID, true)
}

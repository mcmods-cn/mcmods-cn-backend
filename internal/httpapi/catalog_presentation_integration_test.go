package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestCatalogCardPublishedLocalesIntegration(t *testing.T) {
	f := newAuditFixGRFixture(t)
	locales := []string{"zh-CN", "zh-TW", "en-US", "ja-JP", "fr-FR", "de-DE", "es-ES", "ru-RU"}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.db.Exec(f.ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	var packID int64
	var packCode string
	if err := f.db.QueryRow(f.ctx, `insert into modpacks(slug,primary_name,review_status) values('locales-pack','Pack','approved') returning id,public_id`).Scan(&packID, &packCode); err != nil {
		t.Fatal(err)
	}
	for _, project := range []struct {
		kind, code string
		id         int64
	}{{"mod", f.modCode, f.modID}, {"modpack", packCode, packID}} {
		var revision int64
		if err := f.db.QueryRow(f.ctx, `insert into content_revisions(entity_type,entity_id,aggregate_type,aggregate_key,revision_no,snapshot,snapshot_hash,created_by,source)
   values($1,$2,$1,$3,1,'{}','localized',$4,'test') returning id`, project.kind, project.id, project.code, f.userIDs[f.editor]).Scan(&revision); err != nil {
			t.Fatal(err)
		}
		exec("update "+project.kind+"s set primary_name='Base',secondary_name='原名',summary='Original',published_at=now(),published_revision_id=$1 where id=$2", revision, project.id)
		exec(`insert into content_localizations(subject_type,subject_id,locale,name,summary,review_status,published_revision_id)
   select $1::text,$2,locale,$1||'-'||locale,'Summary '||locale,'approved',$3 from unnest($4::text[]) locale`, project.kind, project.id, revision, locales)
	}
	exec(`insert into simple_projects(project_type,slug,primary_name,review_status,published_at)
 select kind,'languages-'||replace(kind,'_','-'),'Test','approved',now() from unnest($1::text[]) kind`, simpleProjectTypeValues())
	exec(`insert into simple_project_localizations(project_id,locale,name,summary)
 select p.id,l,p.project_type||'-'||l,'Summary '||l from simple_projects p cross join unnest($1::text[]) l`, locales)

	type card struct {
		ID, PrimaryName, SecondaryName, Summary string
		Localizations                           []simpleProjectCatalogLocalization
	}
	read := func(path, id, lang, source string) card {
		t.Helper()
		if source == "query" {
			path += "&locale=" + lang
		}
		r, err := http.NewRequestWithContext(f.ctx, "GET", f.origin.URL+"/api/v1/"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Accept-Language", "en-US")
		if source == "header" {
			r.Header.Set("Accept-Language", "ja-JP;q=0.1,"+lang+";q=0.9")
		} else {
			value := "zh-TW"
			if source == "cookie" {
				value = lang
			}
			r.AddCookie(&http.Cookie{Name: "mcmods-ui-locale", Value: value})
		}
		res, err := f.origin.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		vary := strings.Join(res.Header.Values("Vary"), ",")
		if res.StatusCode != 200 || !strings.Contains(vary, "Accept-Language") || !strings.Contains(vary, "Cookie") || res.Header.Get("Cache-Control") != "private, no-store" {
			t.Fatalf("%s status=%d vary=%s", path, res.StatusCode, vary)
		}
		var result struct{ Data struct{ Items []card } }
		if err = json.NewDecoder(res.Body).Decode(&result); err != nil {
			t.Fatal(err)
		}
		for _, item := range result.Data.Items {
			if item.ID == id || id == "" {
				return item
			}
		}
		t.Fatalf("%s missing project", path)
		return card{}
	}
	for _, lang := range locales {
		for _, source := range []string{"query", "cookie", "header"} {
			for kind, code := range map[string]string{"mod": f.modCode, "modpack": packCode} {
				item := read(kind+"s?limit=6", code, lang, source)
				name, second := "Base", "原名"
				if strings.HasPrefix(lang, "zh-") {
					second = kind + "-" + lang
				} else {
					name = kind + "-" + lang
				}
				if item.PrimaryName != name || item.SecondaryName != second || item.Summary != "Summary "+lang {
					t.Fatalf("%s %s %s unexpected card %+v", kind, lang, source, item)
				}
			}
		}
		for _, kind := range simpleProjectTypeValues() {
			item := read("content-projects/"+kind+"?limit=6", "", lang, "cookie")
			if len(item.Localizations) == 0 || item.Localizations[0].Name != kind+"-"+lang || item.Localizations[0].Summary != "Summary "+lang {
				t.Fatalf("%s %s localization mismatch", kind, lang)
			}
		}
	}
	exec(`update content_localizations set review_status='pending' where subject_type='mod' and locale='ja-JP'`)
	exec(`update content_localizations set published_revision_id=(select published_revision_id from modpacks where id=$1) where subject_type='mod' and locale='fr-FR'`, packID)
	exec(`update content_localizations set name=' ',summary='' where subject_type='mod' and locale='en-US'`)
	for _, lang := range []string{"ja-JP", "fr-FR", "en-US"} {
		if got := read("mods?limit=6", f.modCode, lang, "query"); got.PrimaryName != "Base" || got.Summary != "Original" {
			t.Fatalf("invalid localization exposed for %s", lang)
		}
	}
}

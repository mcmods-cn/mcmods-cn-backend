package database

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"mcmods-cn-backend/internal/domain"
)

var seedLocales = []string{"zh-CN", "zh-TW", "en-US", "ja-JP", "fr-FR", "de-DE", "es-ES", "ru-RU"}

func TestSeedPermissionAndRoleTranslations(t *testing.T) {
	placeholders := regexp.MustCompile("<[A-Za-z]+>")
	check := func(code, name, description string, labels domain.LocalizedTexts) {
		t.Helper()
		if len(labels) != len(seedLocales)-1 {
			t.Fatalf("%s has %d supplemental locales", code, len(labels))
		}
		for _, locale := range seedLocales {
			if locale == "en-US" {
				continue
			}
			text := labels[locale]
			if strings.TrimSpace(text.Name) == "" || strings.TrimSpace(text.Description) == "" || text.Name == name || text.Description == description {
				t.Errorf("%s %s missing translated name or description: %+v", code, locale, text)
			}
			if !slices.Equal(placeholders.FindAllString(description, -1), placeholders.FindAllString(text.Description, -1)) {
				t.Errorf("%s %s changed permission parameters: %q", code, locale, text.Description)
			}
		}
	}
	var permissions, roles map[string]domain.LocalizedTexts
	if err := json.Unmarshal([]byte(permissionTranslations), &permissions); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(roleTranslations), &roles); err != nil {
		t.Fatal(err)
	}
	if len(permissions) != len(seedPermissions) || len(roles) != len(seedRoles) {
		t.Fatal("translation catalogs diverged from the seeds")
	}
	for _, p := range seedPermissions {
		check(p.Code, p.Name, p.Description, permissions[p.Code])
	}
	for _, r := range seedRoles {
		check(r.Code, r.Name, r.Description, roles[r.Code])
	}
}

func TestDefaultSystemTranslationsIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	db := newBaselineTestDatabase(t, ctx)
	if err := Initialize(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := VerifySchema(ctx, db); err != nil {
		t.Fatal(err)
	}
	for table, want := range map[string]int{
		"permissions": len(seedPermissions), "roles": len(seedRoles),
		"creator_role_definitions": 11, "currencies": 3, "shop_items": 3,
	} {
		var count int
		err := db.QueryRow(ctx, `select count(*) from `+table+` t
            where t.translations->'en-US'=jsonb_build_object('name',t.name,'description',t.description)
              and (select count(*) from jsonb_object_keys(t.translations))=cardinality($1::text[])
              and not exists(select from unnest($1::text[]) l where
                coalesce(btrim(t.translations->l->>'name'),'')='' or
                coalesce(btrim(t.translations->l->>'description'),'')='' or
                (l<>'en-US' and t.translations->l->>'description'=t.description))`, seedLocales).Scan(&count)
		if err != nil || count != want {
			t.Fatalf("%s complete records %d, want %d: %v", table, count, want, err)
		}
	}

	// Walk every group and field, including nested compatibility and storage
	// fields. Check names, optional descriptions and page titles.
	const nestedNames, nestedDescriptions = 270, 3
	var templates, pages, about, bans, labels, incomplete int
	if err := db.QueryRow(ctx, `with labels as (
        select jsonb_path_query(definition,'strict $.**.names') value from mod_content_templates where builtin
        union all select jsonb_path_query(definition,'strict $.**.descriptions') from mod_content_templates where builtin
        union all select translations from ban_reasons)
        select (select count(*) from mod_content_templates where builtin),
            (select count(*) from mod_content_template_localizations l join mod_content_templates t on t.id=l.template_id
             where builtin and locale=any($1) and btrim(name)<>''),
            (select count(*) from site_page_translations l join site_pages p on p.id=l.page_id
             where p.code='about' and l.status='published' and locale=any($1) and btrim(title)<>'' and body_markdown like '# %'),
            (select count(*) from ban_reasons),count(*),
            count(*) filter(where exists(select from unnest($1::text[]) l where
                coalesce(btrim(value->>l),'')='' or jsonb_typeof(value->l)<>'string'))
        from labels`, seedLocales).Scan(&templates, &pages, &about, &bans, &labels, &incomplete); err != nil {
		t.Fatal(err)
	}
	if templates != 18 || pages != templates*len(seedLocales) || about != len(seedLocales) || bans != 12 || labels != nestedNames+nestedDescriptions+bans || incomplete != 0 {
		t.Fatalf("templates=%d titles=%d about=%d bans=%d labels=%d incomplete=%d", templates, pages, about, bans, labels, incomplete)
	}
	if _, err := db.Exec(ctx, `update roles set translations=jsonb_set(translations,'{ja-JP,name}','"独自のロール名"') where code='registered'`); err != nil {
		t.Fatal(err)
	}
	if err := Initialize(ctx, db); err != nil {
		t.Fatal(err)
	}
	var name string
	if err := db.QueryRow(ctx, `select translations#>>'{ja-JP,name}' from roles where code='registered'`).Scan(&name); err != nil || name != "独自のロール名" {
		t.Fatalf("reinitialization changed customized role %q: %v", name, err)
	}
}

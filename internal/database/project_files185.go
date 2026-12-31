package database

import (
	"context"
	"embed"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

const generation184Definition = "2e92b872a353cf30b8a05520396472aebda004b85c2c3ff0b8ad6cff7a3222d1"

const projectFiles185 = `alter table project_files add column changelog_markdown text not null default ''
 check(octet_length(changelog_markdown)<=65536);
 create index idx_project_files_manager_history
 on project_files(project_type,project_internal_id,created_at desc,id desc);
 insert into role_permissions(role_id,permission_id,allow)
 select r.id,p.id,true from roles r cross join permissions p
 where r.code='project_developer.[ProjectID]' and p.code='project.download.upload.<projectID>'
 on conflict(role_id,permission_id) do nothing;`

//go:embed legal/*.md
var legalPages embed.FS

// The publication trigger snapshots each initial revision. Preserve every existing
// translation, including unpublished drafts and deliberately withdrawn copies.
func seedLegalPages(ctx context.Context, tx pgx.Tx) error {
	var batch pgx.Batch
	for _, code := range []string{"terms", "privacy"} {
		batch.Queue(`insert into site_pages(code,status,published_revision) values($1,'published',1) on conflict(code) do nothing`, code)
		for _, locale := range []string{"zh-CN", "zh-TW", "en-US", "ja-JP", "de-DE", "fr-FR", "es-ES", "ru-RU"} {
			raw, err := legalPages.ReadFile("legal/" + code + "." + locale + ".md")
			if err != nil {
				return err
			}
			body := strings.ReplaceAll(string(raw), "\r\n", "\n")
			title, _, ok := strings.Cut(body, "\n")
			if !ok || !strings.HasPrefix(title, "# ") {
				return fmt.Errorf("invalid %s page for %s", code, locale)
			}
			batch.Queue(`insert into site_page_translations(page_id,locale,title,body_markdown,status)
 select id,$2,$3,$4,'published' from site_pages where code=$1
 on conflict(page_id,locale) do nothing`, code, locale, strings.TrimPrefix(title, "# "), strings.TrimSpace(body))
		}
	}
	return tx.SendBatch(ctx, &batch).Close()
}

package database

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// The installation statements are fingerprinted, including their original
// three-language JSON. Expand only the built-ins in the new database transaction.
// Later starts must leave administrators' edits and removals alone.
func seedContentTranslations(ctx context.Context, tx pgx.Tx) error {
	rows, err := tx.Query(ctx, `select id,definition from mod_content_templates where builtin order by id`)
	if err != nil {
		return err
	}
	type template struct {
		ID         int64
		Definition map[string]any
	}
	templates, err := pgx.CollectRows(rows, pgx.RowToStructByPos[template])
	if err != nil {
		return err
	}
	var batch pgx.Batch
	for _, t := range templates {
		if err := expandContentLabels(t.Definition); err != nil {
			return fmt.Errorf("content template %d: %w", t.ID, err)
		}
		batch.Queue(`update mod_content_templates set definition=$2 where id=$1 and builtin`, t.ID, t.Definition)
	}
	// The combined item/block page is the only title distinct from the first
	// non-default entry type.
	batch.Queue(`insert into mod_content_template_localizations(template_id,locale,name)
        select t.id,label.key,label.value
        from mod_content_templates t cross join lateral jsonb_each_text(case when t.code='item_block' then
            '{"zh-CN":"物品与方块","zh-TW":"物品與方塊","en-US":"Items and blocks","ja-JP":"アイテムとブロック","fr-FR":"Objets et blocs","de-DE":"Gegenstände und Blöcke","es-ES":"Objetos y bloques","ru-RU":"Предметы и блоки"}'::jsonb
            else t.definition#>'{entryTypes,1,names}' end) label
        where t.builtin on conflict(template_id,locale) do nothing`)
	return tx.SendBatch(ctx, &batch).Close()
}

func expandContentLabels(value any) error {
	switch v := value.(type) {
	case []any:
		for _, child := range v {
			if err := expandContentLabels(child); err != nil {
				return err
			}
		}
	case map[string]any:
		for key, child := range v {
			if key == "names" || key == "descriptions" {
				labels, _ := child.(map[string]any)
				en, _ := labels["en-US"].(string)
				text, ok := contentLabels[en]
				if !ok {
					return fmt.Errorf("missing %s translations for %q", key, en)
				}
				labels["ja-JP"], labels["fr-FR"], labels["de-DE"], labels["es-ES"], labels["ru-RU"] = text.ja, text.fr, text.de, text.es, text.ru
				continue
			}
			if err := expandContentLabels(child); err != nil {
				return err
			}
		}
	}
	return nil
}

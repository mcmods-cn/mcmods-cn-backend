package httpapi

import (
	"context"
	"net/http"
	"strings"
)

func setCatalogHeaders(w http.ResponseWriter) {
	setPrivateProjectHeaders(w)
	w.Header().Add("Vary", "Accept-Language")
}

// Keep the base names for clients with no language preference. Ignore
// unsupported browser languages when ranking the remaining alternatives.
func catalogCardLocale(r *http.Request) string {
	if raw := strings.TrimSpace(r.URL.Query().Get("locale")); raw != "" {
		return catalogLanguage(raw)
	}
	if cookie, err := r.Cookie("mcmods-ui-locale"); err == nil {
		if locale := catalogLanguage(cookie.Value); locale != "" {
			return locale
		}
	}
	return bestAcceptedLocale(strings.Join(r.Header.Values("Accept-Language"), ","), catalogLanguage)
}

func catalogLanguage(raw string) string {
	if len(raw) > 63 || !validContentLocaleTag(raw) {
		return ""
	}
	locale := normalizeContentLocale(raw)
	if isEditableContentLocale(locale) {
		return locale
	}
	// Common browser regional variants use the corresponding supported language.
	if locale == "zh-HK" || locale == "zh-MO" || strings.HasPrefix(locale, "zh-Hant-") {
		return "zh-TW"
	}
	base, _, _ := strings.Cut(locale, "-")
	if isEditableContentLocale(base) {
		return normalizeContentLocale(base)
	}
	return ""
}

// Hydrate just the displayed page. The approved translation must refer to
// this project's current publication, even for a signed-in submitter.
func (s *Server) localizeCatalogCards(ctx context.Context, ids []int64, cards map[int64]*modpackCatalogCard, kind, locale string) error {
	if locale == "" || len(ids) == 0 {
		return nil
	}
	table := "mods"
	if kind == "modpack" {
		table = "modpacks"
	}
	rows, err := s.db.Query(ctx, `select l.subject_id,l.name,l.summary
 from content_localizations l join `+table+` p on p.id=l.subject_id and p.published_revision_id=l.published_revision_id
 where l.subject_type=$2 and l.subject_id=any($1) and l.locale=$3
 and l.review_status='approved' and p.review_status='approved' and p.published_at is not null`, ids, kind, locale)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var name, summary string
		if err = rows.Scan(&id, &name, &summary); err != nil {
			return err
		}
		card := cards[id]
		// projectDisplayNames expects Chinese titles in the secondary slot.
		if name = strings.TrimSpace(name); name != "" {
			if strings.HasPrefix(locale, "zh-") {
				card.SecondaryName = name
			} else {
				card.PrimaryName = name
			}
		}
		if summary = strings.TrimSpace(summary); summary != "" {
			card.Summary = summary
		}
	}
	return rows.Err()
}

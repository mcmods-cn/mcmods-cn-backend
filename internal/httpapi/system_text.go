package httpapi

import (
	"net/http"
	"strings"
)

// Fixed order for short system labels. Unlike user content these are shipped
// together, so a missing translation in a literal is a compile-time error.
type systemText struct{ zhCN, zhTW, enUS, jaJP, frFR, deDE, esES, ruRU string }

func (s systemText) forLocale(locale string) string {
	switch locale {
	case "zh-CN":
		return s.zhCN
	case "zh-TW":
		return s.zhTW
	case "ja-JP":
		return s.jaJP
	case "fr-FR":
		return s.frFR
	case "de-DE":
		return s.deDE
	case "es-ES":
		return s.esES
	case "ru-RU":
		return s.ruRU
	default:
		return s.enUS
	}
}

// Mail follows the UI's eight languages. Content locales such as zh-HK
// remain distinct elsewhere, including the translation editor.
func normalizeMailLocale(raw string) string {
	if !validContentLocaleTag(raw) {
		return ""
	}
	tag := normalizeContentLocale(raw)
	language, _, _ := strings.Cut(tag, "-")
	switch language {
	case "zh":
		for _, part := range strings.Split(tag, "-")[1:] {
			switch part {
			case "Hant", "TW", "HK", "MO":
				return "zh-TW"
			case "Hans", "CN", "SG":
				return "zh-CN"
			}
		}
		return "zh-CN"
	case "en", "ja", "fr", "de", "es", "ru":
		return normalizeContentLocale(language)
	}
	return ""
}

// Never read a recipient's profile for an anonymous code request. A valid
// explicit selection takes precedence over the browser's language list.
func mailLocale(r *http.Request, payloadLocale ...string) string {
	for _, value := range append([]string{r.Header.Get("X-MCMods-Locale")}, payloadLocale...) {
		if locale := normalizeMailLocale(value); locale != "" {
			return locale
		}
	}
	if r.URL != nil {
		if locale := normalizeMailLocale(r.URL.Query().Get("locale")); locale != "" {
			return locale
		}
	}
	return defaultString(bestAcceptedLocale(strings.Join(r.Header.Values("Accept-Language"), ","), normalizeMailLocale), "zh-CN")
}

// Existing outbox payloads carry both original stage labels. Retain the
// placeholders and localize only known system values, never user input.
var importStages = map[string]systemText{
	"Awaiting review":    {"待审核", "待審核", "Awaiting review", "審査待ち", "En attente d’examen", "Prüfung ausstehend", "Pendiente de revisión", "Ожидает проверки"},
	"Published":          {"已发布", "已發佈", "Published", "公開済み", "Publié", "Veröffentlicht", "Publicado", "Опубликовано"},
	"Partially approved": {"部分通过", "部分通過", "Partially approved", "一部承認", "Approbation partielle", "Teilweise freigegeben", "Aprobado parcialmente", "Частично одобрено"},
	"Rejected":           {"未通过", "未通過", "Rejected", "却下", "Refusé", "Abgelehnt", "Rechazado", "Отклонено"},
	"Processed":          {"已处理", "已處理", "Processed", "処理済み", "Traité", "Verarbeitet", "Procesado", "Обработано"},
}

func localizeNotificationValues(code, locale string, values map[string]string) {
	switch code {
	case "mod_import_success", "mod_import_partial", "mod_import_review":
		if text, ok := importStages[values["stageEn"]]; ok {
			if locale == "zh-TW" && values["stage"] == text.zhCN {
				values["stage"] = text.zhTW
			}
			if locale != "zh-CN" && locale != "zh-TW" {
				values["stageEn"] = text.forLocale(locale)
			}
		}
	case "mod_import_failure":
		if text, ok := importFailureReasons[values["error"]]; ok {
			values["error"] = text.forLocale(locale)
		}
	case "blueprint_conversion_failure":
		if text, ok := blueprintFailureReasons[values["error"]]; ok {
			values["error"] = text.forLocale(locale)
		}
	case "modpack_export_failed":
		if text, ok := exportFailureReasons[values["reason"]]; ok {
			values["reason"] = text.forLocale(locale)
		}
		if values["stage"] == "processing" {
			values["stage"] = systemText{"处理", "處理", "processing", "処理", "traitement", "Verarbeitung", "procesamiento", "обработка"}.forLocale(locale)
		}
	}
}

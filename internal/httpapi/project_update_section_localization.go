package httpapi

import (
	"strings"
	"sync/atomic"
)

type projectUpdateNotificationMetrics struct {
	UnknownSectionFallbacks uint64 `json:"unknownSectionFallbacks"`
}

type projectUpdateNotificationCounters struct {
	unknownSectionFallbacks atomic.Uint64
}

var projectUpdateNotificationObservability projectUpdateNotificationCounters

var projectUpdateSectionAliases = map[string]string{
	"published_content":   "project_details",
	"description":         "description",
	"bodyMarkdown":        "description",
	"summary":             "summary",
	"download_files":      "downloads",
	"downloads":           "downloads",
	"minecraft_versions":  "minecraft_versions",
	"minecraftVersions":   "minecraft_versions",
	"project_version":     "project_version",
	"projectVersion":      "project_version",
	"changelog":           "changelog",
	"eventAt":             "release_date",
	"primaryName":         "project_name",
	"secondaryName":       "project_name",
	"abbreviation":        "project_name",
	"siteId":              "project_identity",
	"publicId":            "project_identity",
	"defaultLocale":       "localizations",
	"localizations":       "localizations",
	"modIds":              "identifiers",
	"environment":         "environment",
	"primaryCategory":     "categories",
	"categories":          "categories",
	"tags":                "categories",
	"compatibilities":     "compatibility",
	"loaders":             "compatibility",
	"searchKeywords":      "search_keywords",
	"authors":             "authors",
	"officialStatus":      "project_status",
	"sourceStatus":        "project_status",
	"license":             "license",
	"curseforgeProjectId": "external_sources",
	"modrinthProjectId":   "external_sources",
	"githubProjectPath":   "external_sources",
	"iconUrl":             "icon",
	"submissionMethod":    "submission",
	"links":               "links",
	"relationshipGroups":  "relationships",
	"parentProjects":      "relationships",
	"mods":                "relationships",
	"galleryImages":       "gallery",
	"packType":            "pack_configuration",
	"packagingMethod":     "pack_configuration",
	"features":            "features",
	"performance":         "performance",
	"resolution":          "resolution",
	"mapSize":             "map_size",
	"projectType":         "project_type",
	"categoryId":          "changelog_category",
	"newCategory":         "changelog_category",
	"kind":                "project_content",
	"operation":           "project_content",
	"modId":               "project_content",
	"modSiteId":           "project_content",
	"createdIdentity":     "project_content",
	"version":             "content_version",
	"template":            "content_template",
	"section":             "content_section",
	"layout":              "content_layout",
	"resource":            "content_resource",
}

var projectUpdateSectionTranslations = map[string]systemText{
	"project_details":    {"项目资料", "專案資料", "project details", "プロジェクトの詳細", "détails du projet", "Projektdetails", "detalles del proyecto", "сведения о проекте"},
	"description":        {"详情介绍", "詳細介紹", "description", "説明", "description", "Beschreibung", "descripción", "описание"},
	"summary":            {"项目简介", "專案簡介", "summary", "概要", "résumé", "Kurzbeschreibung", "resumen", "краткое описание"},
	"downloads":          {"下载文件", "下載檔案", "download files", "ダウンロードファイル", "fichiers à télécharger", "Download-Dateien", "archivos de descarga", "файлы для скачивания"},
	"minecraft_versions": {"Minecraft 版本", "Minecraft 版本", "Minecraft versions", "Minecraft のバージョン", "versions de Minecraft", "Minecraft-Versionen", "versiones de Minecraft", "версии Minecraft"},
	"project_version":    {"项目版本", "專案版本", "project version", "プロジェクトのバージョン", "version du projet", "Projektversion", "versión del proyecto", "версия проекта"},
	"changelog":          {"更新日志", "更新日誌", "changelog", "変更履歴", "journal des modifications", "Änderungsprotokoll", "registro de cambios", "список изменений"},
	"release_date":       {"发布日期", "發佈日期", "release date", "公開日", "date de publication", "Veröffentlichungsdatum", "fecha de publicación", "дата публикации"},
	"project_name":       {"项目名称", "專案名稱", "project name", "プロジェクト名", "nom du projet", "Projektname", "nombre del proyecto", "название проекта"},
	"project_identity":   {"项目标识", "專案識別碼", "project identity", "プロジェクト識別子", "identifiant du projet", "Projektkennung", "identificador del proyecto", "идентификатор проекта"},
	"localizations":      {"本地化内容", "本地化內容", "translations", "翻訳", "traductions", "Übersetzungen", "traducciones", "переводы"},
	"identifiers":        {"模组标识", "模組識別碼", "mod identifiers", "Mod の識別子", "identifiants du mod", "Mod-Kennungen", "identificadores del mod", "идентификаторы мода"},
	"environment":        {"运行环境", "執行環境", "environment", "動作環境", "environnement d’exécution", "Laufzeitumgebung", "entorno de ejecución", "среда выполнения"},
	"categories":         {"分类与标签", "分類與標籤", "categories and tags", "カテゴリーとタグ", "catégories et étiquettes", "Kategorien und Tags", "categorías y etiquetas", "категории и теги"},
	"compatibility":      {"兼容版本", "相容版本", "compatibility", "対応バージョン", "compatibilité", "Kompatibilität", "compatibilidad", "совместимость"},
	"search_keywords":    {"搜索关键词", "搜尋關鍵字", "search keywords", "検索キーワード", "mots-clés de recherche", "Suchbegriffe", "palabras clave de búsqueda", "ключевые слова для поиска"},
	"authors":            {"作者信息", "作者資訊", "authors", "作者情報", "auteurs", "Autoren", "autores", "авторы"},
	"project_status":     {"项目状态", "專案狀態", "project status", "プロジェクトの状態", "état du projet", "Projektstatus", "estado del proyecto", "статус проекта"},
	"license":            {"许可证", "授權條款", "license", "ライセンス", "licence", "Lizenz", "licencia", "лицензия"},
	"external_sources":   {"外部来源", "外部來源", "external sources", "外部ソース", "sources externes", "Externe Quellen", "fuentes externas", "внешние источники"},
	"icon":               {"项目图标", "專案圖示", "project icon", "プロジェクトのアイコン", "icône du projet", "Projektsymbol", "icono del proyecto", "значок проекта"},
	"submission":         {"提交信息", "提交資訊", "submission information", "申請内容", "informations de soumission", "Einreichungsdetails", "datos del envío", "сведения о заявке"},
	"links":              {"相关链接", "相關連結", "links", "関連リンク", "liens", "Links", "enlaces", "ссылки"},
	"relationships":      {"关联项目", "關聯專案", "related projects", "関連プロジェクト", "projets associés", "Verknüpfte Projekte", "proyectos relacionados", "связанные проекты"},
	"gallery":            {"项目图库", "專案圖庫", "gallery", "ギャラリー", "galerie", "Galerie", "galería", "галерея"},
	"pack_configuration": {"整合包配置", "整合包設定", "modpack configuration", "Mod パックの設定", "configuration du modpack", "Modpack-Einstellungen", "configuración del modpack", "настройки сборки"},
	"features":           {"项目特性", "專案功能", "features", "機能", "fonctionnalités", "Funktionen", "características", "возможности"},
	"performance":        {"性能信息", "效能資訊", "performance", "パフォーマンス", "performances", "Leistung", "rendimiento", "производительность"},
	"resolution":         {"分辨率", "解析度", "resolution", "解像度", "résolution", "Auflösung", "resolución", "разрешение"},
	"map_size":           {"地图大小", "地圖大小", "map size", "マップのサイズ", "taille de la carte", "Kartengröße", "tamaño del mapa", "размер карты"},
	"project_type":       {"项目类型", "專案類型", "project type", "プロジェクトの種類", "type de projet", "Projekttyp", "tipo de proyecto", "тип проекта"},
	"changelog_category": {"日志分类", "日誌分類", "changelog category", "変更履歴のカテゴリー", "catégorie du journal des modifications", "Kategorie des Änderungsprotokolls", "categoría del registro de cambios", "категория изменений"},
	"project_content":    {"项目内容", "專案內容", "project content", "プロジェクトの内容", "contenu du projet", "Projektinhalte", "contenido del proyecto", "содержимое проекта"},
	"content_version":    {"内容版本", "內容版本", "content version", "コンテンツのバージョン", "version du contenu", "Inhaltsversion", "versión del contenido", "версия материала"},
	"content_template":   {"内容模板", "內容範本", "content template", "コンテンツテンプレート", "modèle de contenu", "Inhaltsvorlage", "plantilla de contenido", "шаблон материала"},
	"content_section":    {"内容章节", "內容章節", "content section", "コンテンツのセクション", "section du contenu", "Inhaltsabschnitt", "sección de contenido", "раздел материала"},
	"content_layout":     {"内容布局", "內容版面", "content layout", "コンテンツのレイアウト", "mise en page du contenu", "Inhaltslayout", "distribución del contenido", "оформление материала"},
	"content_resource":   {"内容资源", "內容資源", "content resource", "コンテンツのリソース", "ressource du contenu", "Inhaltsressource", "recurso del contenido", "ресурс материала"},
}

func localizedProjectUpdateSectionText(locale string, sections []string) string {
	locale = normalizeContentLocale(locale)
	separator := ", "
	if locale == "zh-CN" || locale == "zh-TW" || locale == "ja-JP" {
		separator = "、"
	}
	fallback := projectUpdateSectionTranslations["project_details"]
	labels := make([]string, 0, len(sections))
	seen := make(map[string]struct{}, len(sections))
	for _, section := range uniqueProjectUpdateSections(sections) {
		translation := fallback
		if alias, known := projectUpdateSectionAliases[section]; known {
			translation = projectUpdateSectionTranslations[alias]
		}
		label := translation.forLocale(locale)
		if _, duplicate := seen[label]; duplicate {
			continue
		}
		seen[label] = struct{}{}
		labels = append(labels, label)
	}
	return strings.Join(labels, separator)
}

func unknownProjectUpdateSections(sections []string) []string {
	unknown := make([]string, 0)
	for _, section := range uniqueProjectUpdateSections(sections) {
		if _, known := projectUpdateSectionAliases[section]; !known {
			unknown = append(unknown, section)
		}
	}
	return unknown
}

func (c *projectUpdateNotificationCounters) snapshot() projectUpdateNotificationMetrics {
	if c == nil {
		return projectUpdateNotificationMetrics{}
	}
	return projectUpdateNotificationMetrics{UnknownSectionFallbacks: c.unknownSectionFallbacks.Load()}
}

package httpapi

// The activity dictionary stores one canonical name alongside each ID. Keep
// its stable identifiers and translate only the names sent to the UI.
var activityActions = map[string]systemText{
	"edit":     {"编辑", "編輯", "Edit", "編集", "Modifier", "Bearbeiten", "Editar", "Изменение"},
	"create":   {"创建", "建立", "Create", "作成", "Créer", "Erstellen", "Crear", "Создание"},
	"view":     {"查看", "檢視", "View", "閲覧", "Consulter", "Ansehen", "Ver", "Просмотр"},
	"delete":   {"删除", "刪除", "Delete", "削除", "Supprimer", "Löschen", "Eliminar", "Удаление"},
	"claim":    {"认领", "認領", "Claim", "申請", "Revendiquer", "Beanspruchen", "Reclamar", "Получение"},
	"download": {"下载", "下載", "Download", "ダウンロード", "Télécharger", "Herunterladen", "Descargar", "Скачивание"},
	"upload":   {"上传", "上傳", "Upload", "アップロード", "Téléverser", "Hochladen", "Subir", "Загрузка"},
	"purchase": {"购买", "購買", "Purchase", "購入", "Acheter", "Kaufen", "Comprar", "Покупка"},
	"transfer": {"转账", "轉帳", "Transfer", "送金", "Transférer", "Überweisen", "Transferir", "Перевод"},
	"checkin":  {"签到", "簽到", "Check in", "チェックイン", "Valider sa présence", "Einchecken", "Registrar visita", "Ежедневная отметка"},
	"use":      {"使用", "使用", "Use", "使用", "Utiliser", "Verwenden", "Usar", "Использование"},
}

var activityObjects = map[string]systemText{
	"recipe":         {"配方", "配方", "Recipe", "レシピ", "Recette", "Rezept", "Receta", "Рецепт"},
	"mod":            {"模组", "模組", "Mod", "Mod", "Mod", "Mod", "Mod", "Мод"},
	"blueprint":      {"蓝图", "藍圖", "Blueprint", "設計図", "Schéma", "Bauplan", "Plano", "Чертёж"},
	"plugin":         {"插件", "外掛", "Plugin", "プラグイン", "Plugin", "Plugin", "Plugin", "Плагин"},
	"author":         {"作者", "作者", "Author", "作者", "Auteur", "Autor", "Autor", "Автор"},
	"team":           {"团队", "團隊", "Team", "チーム", "Équipe", "Team", "Equipo", "Команда"},
	"user":           {"用户", "使用者", "User", "ユーザー", "Utilisateur", "Nutzer", "Usuario", "Пользователь"},
	"comment":        {"评论", "留言", "Comment", "コメント", "Commentaire", "Kommentar", "Comentario", "Комментарий"},
	"tag":            {"标签", "標籤", "Tag", "タグ", "Étiquette", "Tag", "Etiqueta", "Тег"},
	"file":           {"文件", "檔案", "File", "ファイル", "Fichier", "Datei", "Archivo", "Файл"},
	"economy":        {"经济系统", "經濟系統", "Economy", "経済システム", "Économie", "Wirtschaft", "Economía", "Экономика"},
	"task":           {"任务", "任務", "Task", "タスク", "Tâche", "Aufgabe", "Tarea", "Задание"},
	"shop_item":      {"商店商品", "商店商品", "Shop item", "ショップ商品", "Article de la boutique", "Shopartikel", "Artículo de la tienda", "Товар магазина"},
	"resource":       {"资源", "資源", "Resource", "リソース", "Ressource", "Ressource", "Recurso", "Ресурс"},
	"modpack":        {"整合包", "模組包", "Modpack", "Mod パック", "Modpack", "Modpack", "Modpack", "Сборка модов"},
	"server":         {"服务器", "伺服器", "Server", "サーバー", "Serveur", "Server", "Servidor", "Сервер"},
	"map":            {"地图", "地圖", "Map", "マップ", "Carte", "Karte", "Mapa", "Карта"},
	"resource_pack":  {"资源包", "資源包", "Resource pack", "リソースパック", "Pack de ressources", "Ressourcenpaket", "Paquete de recursos", "Набор ресурсов"},
	"shader_pack":    {"光影包", "光影包", "Shader pack", "シェーダーパック", "Pack de shaders", "Shaderpaket", "Paquete de shaders", "Набор шейдеров"},
	"datapack":       {"数据包", "資料包", "Data pack", "データパック", "Pack de données", "Datenpaket", "Paquete de datos", "Набор данных"},
	"addon":          {"附加资源", "附加資源", "Addon", "アドオン", "Extension", "Add-on", "Complemento", "Дополнение"},
	"community_post": {"社区帖子", "社群貼文", "Community post", "コミュニティ投稿", "Publication communautaire", "Community-Beitrag", "Publicación de la comunidad", "Запись в сообществе"},
	"review":         {"审核", "審核", "Review", "審査", "Examen", "Prüfung", "Revisión", "Проверка"},
	"skin":           {"皮肤", "造型", "Skin", "スキン", "Skin", "Skin", "Aspecto", "Скин"},
	"player_profile": {"玩家档案", "玩家設定檔", "Player profile", "プレイヤープロフィール", "Profil de joueur", "Spielerprofil", "Perfil de jugador", "Профиль игрока"},
	"changelog":      {"更新日志", "更新日誌", "Changelog", "変更履歴", "Journal des modifications", "Änderungsprotokoll", "Registro de cambios", "Список изменений"},
	"rating":         {"评分", "評分", "Rating", "評価", "Note", "Bewertung", "Valoración", "Оценка"},
}

func activityLabel(labels map[string]systemText, code, name, locale string) string {
	if label, ok := labels[code]; ok && label.enUS == name {
		return label.forLocale(locale)
	}
	return name
}

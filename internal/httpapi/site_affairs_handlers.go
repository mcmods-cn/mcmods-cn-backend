package httpapi

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

func logSiteChangelogReadFailure(stage, identity string, err error) {
	slog.Error("site changelog read failed",
		"module", "site_affairs",
		"stage", stage,
		"identity", identity,
		"error", err,
	)
}

func normalizedSiteAffairsLocale(value string) string {
	value = normalizeContentLocale(value)
	if isEditableContentLocale(value) {
		return value
	}
	return "zh-CN"
}

func normalizedSiteAffairsAdminLocale(value string) (string, bool) {
	value = normalizeContentLocale(value)
	return value, isEditableContentLocale(value)
}

// All public site-affairs views choose one published translation using the requested locale in $1.
const siteAffairsTranslationOrder = `case value.locale when $1 then 0 when 'zh-CN' then 1 when 'en-US' then 2 else 3 end,value.locale`

func (s *Server) publicAboutPage(w http.ResponseWriter, r *http.Request) {
	s.publicSitePage(w, r, "about")
}

func (s *Server) publicSitePage(w http.ResponseWriter, r *http.Request, code string) {
	locale := normalizedSiteAffairsLocale(r.URL.Query().Get("locale"))
	var title, body, resolvedLocale string
	err := s.db.QueryRow(r.Context(), `select value.published_title,value.published_body,value.locale
		from site_pages page join site_page_translations value on value.page_id=page.id
		where page.code=$2 and page.status='published' and value.published_revision>0
		order by `+siteAffairsTranslationOrder+` limit 1`, locale, code).
		Scan(&title, &body, &resolvedLocale)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "站务页面尚未发布")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取站务页面失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"code": code, "locale": resolvedLocale, "title": title, "bodyMarkdown": body})
}

type updateSitePageRequest struct {
	Withdraw     bool   `json:"withdraw,omitempty"`
	Title        string `json:"title"`
	BodyMarkdown string `json:"bodyMarkdown"`
	Publish      bool   `json:"publish"`
	BaseRevision *int64 `json:"baseRevision"`
}

func validSiteTranslation(w http.ResponseWriter, title, body string, publish, withdraw bool) bool {
	if withdraw {
		if publish {
			writeError(w, 400, "不能同时发布和撤回")
			return false
		}
		return true
	}
	if title == "" {
		writeAPIError(w, 400, "SITE_TITLE_REQUIRED", "标题不能为空", 0, map[string]any{"field": "title"})
		return false
	}
	if body == "" {
		writeAPIError(w, 400, "SITE_BODY_REQUIRED", "正文不能为空", 0, map[string]any{"field": "bodyMarkdown"})
		return false
	}
	if len(body) > 200000 {
		writeAPIError(w, 400, "SITE_BODY_TOO_LONG", "正文超过 200000 字节", 0, map[string]any{"field": "bodyMarkdown", "maxBytes": 200000, "actualBytes": len(body)})
		return false
	}
	return true
}

func (s *Server) adminAboutPage(w http.ResponseWriter, r *http.Request) {
	s.adminSitePage(w, r, "about")
}

func (s *Server) adminSitePage(w http.ResponseWriter, r *http.Request, code string) {
	locale, validLocale := normalizedSiteAffairsAdminLocale(r.PathValue("locale"))
	if !validLocale {
		writeError(w, http.StatusBadRequest, "站务页面语言不正确")
		return
	}
	if isHTTPRead(r) {
		var title, body, pageStatus, translationStatus string
		var revision, publishedRevision int64
		err := s.db.QueryRow(r.Context(), `select coalesce(translation.title,''),coalesce(translation.body_markdown,''),page.status,coalesce(translation.status,'draft'),coalesce(translation.revision,0),coalesce(translation.published_revision,0)
			from site_pages page left join site_page_translations translation on translation.page_id=page.id and translation.locale=$1
			where page.code=$2`, locale, code).Scan(&title, &body, &pageStatus, &translationStatus, &revision, &publishedRevision)
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, http.StatusOK, map[string]any{"locale": locale, "title": "", "bodyMarkdown": "", "status": "draft", "translationStatus": "draft", "pageStatus": "draft", "revision": 0, "publishedRevision": 0})
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "读取站务页面失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"locale": locale, "title": title, "bodyMarkdown": body, "status": translationStatus, "pageStatus": pageStatus, "translationStatus": translationStatus, "revision": revision, "publishedRevision": publishedRevision})
		return
	}
	var request updateSitePageRequest
	if decodeJSON(r, &request) != nil {
		writeError(w, http.StatusBadRequest, "页面内容格式不正确")
		return
	}
	request.Title = strings.TrimSpace(request.Title)
	request.BodyMarkdown = strings.TrimSpace(request.BodyMarkdown)
	if !validSiteTranslation(w, request.Title, request.BodyMarkdown, request.Publish, request.Withdraw) {
		return
	}
	if request.BaseRevision == nil || *request.BaseRevision < 0 {
		writeError(w, http.StatusBadRequest, "站务页面版本不正确")
		return
	}
	status := "draft"
	if request.Publish {
		status = "published"
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, 500, "创建站务页面事务失败")
		return
	}
	defer tx.Rollback(r.Context())
	var pageID int64
	err = tx.QueryRow(r.Context(), `insert into site_pages(code,status,updated_by,published_revision) values($3,'draft',$1,case when $2::boolean then 1 else 0 end)
		on conflict(code) do update set updated_by=excluded.updated_by,updated_at=now(),published_revision=site_pages.published_revision+case when $2::boolean then 1 else 0 end returning id`, currentClaims(r).Subject, request.Publish || request.Withdraw, code).Scan(&pageID)
	var revision, publishedRevision int64
	if err == nil && request.Withdraw {
		err = tx.QueryRow(r.Context(), `update site_page_translations set status='draft',published_revision=0,revision=revision+1,updated_by=$4,updated_at=clock_timestamp()
 where page_id=$1 and locale=$2 and revision=$3 and published_revision>0 returning revision,published_revision`, pageID, locale, *request.BaseRevision, currentClaims(r).Subject).Scan(&revision, &publishedRevision)
	} else if err == nil && *request.BaseRevision == 0 {
		err = tx.QueryRow(r.Context(), `insert into site_page_translations(page_id,locale,title,body_markdown,status,revision,updated_by)
			values($1,$2,$3,$4,$5,1,$6) on conflict(page_id,locale) do nothing returning revision,published_revision`,
			pageID, locale, request.Title, request.BodyMarkdown, status, currentClaims(r).Subject).Scan(&revision, &publishedRevision)
	} else if err == nil {
		err = tx.QueryRow(r.Context(), `update site_page_translations
			set title=$3,body_markdown=$4,status=$5,revision=revision+1,updated_by=$6,
				updated_at=greatest(clock_timestamp(),updated_at+interval '1 microsecond')
			where page_id=$1 and locale=$2 and revision=$7 returning revision,published_revision`,
			pageID, locale, request.Title, request.BodyMarkdown, status, currentClaims(r).Subject, *request.BaseRevision).Scan(&revision, &publishedRevision)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		var currentTitle, currentBody, currentStatus string
		var currentRevision, currentPublishedRevision int64
		currentErr := tx.QueryRow(r.Context(), `select title,body_markdown,status,revision,published_revision
			from site_page_translations where page_id=$1 and locale=$2`, pageID, locale).
			Scan(&currentTitle, &currentBody, &currentStatus, &currentRevision, &currentPublishedRevision)
		if errors.Is(currentErr, pgx.ErrNoRows) {
			currentTitle, currentBody, currentStatus, currentRevision = "", "", "draft", 0
		} else if currentErr != nil {
			writeError(w, http.StatusInternalServerError, "读取站务页面当前版本失败")
			return
		}
		if rollbackErr := tx.Rollback(r.Context()); rollbackErr != nil {
			writeError(w, http.StatusInternalServerError, "回滚站务页面事务失败")
			return
		}
		writeAPIError(w, http.StatusConflict, "SITE_PAGE_EDIT_CONFLICT", "站务页面已被其他管理员更新", 0, map[string]any{
			"locale": locale, "title": currentTitle, "bodyMarkdown": currentBody, "status": currentStatus, "revision": currentRevision, "publishedRevision": currentPublishedRevision,
		})
		return
	}
	var pageStatus string
	if err == nil {
		err = tx.QueryRow(r.Context(), `update site_pages set status=case when exists(select 1 from site_page_translations where page_id=$1 and published_revision>0) then 'published' else 'draft' end where id=$1 returning status`, pageID).Scan(&pageStatus)
	}
	if err == nil {
		if err = enqueueRequestActivityTx(r, tx); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to persist site affairs activity")
			return
		}
		if err = recordAdminOperation(r, tx, "site_affairs."+code+".update", locale, 200, map[string]any{
			"published": request.Publish, "baseRevision": *request.BaseRevision, "revision": revision,
		}); err == nil {
			err = tx.Commit(r.Context())
		}
	}
	if err != nil {
		writeError(w, 500, "保存站务页面失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"locale": locale, "status": status, "translationStatus": status, "pageStatus": pageStatus, "revision": revision, "publishedRevision": publishedRevision})
}

func (s *Server) publicSiteChangelogs(w http.ResponseWriter, r *http.Request) {
	request, err := parseSiteChangelogPageRequest(r.URL.Query(), false)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	page, err := s.queryPublicSiteChangelogPage(r.Context(), request)
	if err != nil {
		logSiteChangelogReadFailure("public_page", request.Scope, err)
		writeError(w, 500, "读取站点更新记录失败")
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) publicSiteChangelogDetail(w http.ResponseWriter, r *http.Request) {
	locale := normalizedSiteAffairsLocale(r.URL.Query().Get("locale"))
	var id, resolvedLocale, title, body string
	var changeDate time.Time
	err := s.db.QueryRow(r.Context(), `select changelog.public_id,changelog.change_date,translation.locale,translation.title,translation.body_markdown
		from site_changelogs changelog join lateral (
			select value.locale,value.published_title title,value.published_body body_markdown from site_changelog_translations value
			where value.changelog_id=changelog.id and value.published_revision>0
			order by `+siteAffairsTranslationOrder+` limit 1
		) translation on true where changelog.public_id=$2 and changelog.status='published'`, locale, r.PathValue("id")).
		Scan(&id, &changeDate, &resolvedLocale, &title, &body)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "站点更新记录不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取站点更新记录失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "changeDate": changeDate, "locale": resolvedLocale, "title": title, "bodyMarkdown": body})
}

type saveSiteChangelogRequest struct {
	BaseRevision  *int64     `json:"baseRevision,omitempty"`
	Withdraw      bool       `json:"withdraw,omitempty"`
	Reschedule    bool       `json:"reschedule,omitempty"`
	ChangeDate    string     `json:"changeDate"`
	Locale        string     `json:"locale"`
	Title         string     `json:"title"`
	BodyMarkdown  string     `json:"bodyMarkdown"`
	Publish       bool       `json:"publish"`
	BaseUpdatedAt *time.Time `json:"baseUpdatedAt"`
}

func (s *Server) adminSiteChangelogs(w http.ResponseWriter, r *http.Request) {
	if isHTTPRead(r) {
		s.adminSiteChangelogList(w, r)
		return
	}
	var request saveSiteChangelogRequest
	if decodeJSON(r, &request) != nil {
		writeError(w, 400, "更新记录格式不正确")
		return
	}
	locale, validLocale := normalizedSiteAffairsAdminLocale(request.Locale)
	if !validLocale {
		writeError(w, http.StatusBadRequest, "更新记录语言不正确")
		return
	}
	request.Locale = locale
	date, err := time.Parse("2006-01-02", request.ChangeDate)
	request.Title = strings.TrimSpace(request.Title)
	request.BodyMarkdown = strings.TrimSpace(request.BodyMarkdown)
	if !validSiteTranslation(w, request.Title, request.BodyMarkdown, request.Publish, request.Withdraw) {
		return
	}
	if err != nil || request.Withdraw || request.Reschedule {
		writeError(w, 400, "日期、标题或正文不正确")
		return
	}
	status := "draft"
	if request.Publish {
		status = "published"
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, 500, "创建更新记录事务失败")
		return
	}
	defer tx.Rollback(r.Context())
	var id int64
	var publicID string
	var updatedAt time.Time
	var revision, publishedRevision int64
	err = tx.QueryRow(r.Context(), `insert into site_changelogs(change_date,status,created_by) values($1,$2,$3) returning id,public_id,updated_at`, date, status, currentClaims(r).Subject).Scan(&id, &publicID, &updatedAt)
	if err == nil {
		revision, publishedRevision, err = saveChangelogTranslation(r, tx, id, request, 0)
	}
	if err == nil {
		if err = enqueueRequestActivityTx(r, tx); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to persist site affairs activity")
			return
		}
		if err = recordAdminOperation(r, tx, "site_affairs.changelog.create", publicID, 201, nil); err == nil {
			err = tx.Commit(r.Context())
		}
	}
	if err != nil {
		writeError(w, 500, "保存站点更新记录失败")
		return
	}
	writeJSON(w, http.StatusCreated, changelogReceipt(publicID, status, status, updatedAt, revision, publishedRevision))
}

func (s *Server) adminSiteChangelogList(w http.ResponseWriter, r *http.Request) {
	request, err := parseSiteChangelogPageRequest(r.URL.Query(), true)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	page, err := s.queryAdminSiteChangelogPage(r.Context(), request)
	if err != nil {
		logSiteChangelogReadFailure("admin_page", request.Scope, err)
		writeError(w, 500, "读取更新记录失败")
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) adminSiteChangelogDetail(w http.ResponseWriter, r *http.Request) {
	id := strings.ToLower(strings.TrimSpace(r.PathValue("id")))
	if isHTTPRead(r) {
		detail, err := loadAdminSiteChangelogDetail(r.Context(), s.db, id)
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "更新记录不存在")
			return
		}
		if err != nil {
			logSiteChangelogReadFailure("admin_detail", id, err)
			writeError(w, http.StatusInternalServerError, "读取更新记录失败")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id": id, "changeDate": detail.ChangeDate, "status": detail.Status, "translations": detail.Translations, "updatedAt": detail.UpdatedAt,
		})
		return
	}
	var request saveSiteChangelogRequest
	if decodeJSON(r, &request) != nil {
		writeError(w, http.StatusBadRequest, "更新记录格式不正确")
		return
	}
	if request.Reschedule {
		if request.BaseUpdatedAt == nil || request.BaseUpdatedAt.IsZero() || request.Publish || request.Withdraw || request.Title != "" || request.BodyMarkdown != "" {
			writeError(w, 400, "改期需要全局版本，不能同时修改译文")
			return
		}
		if _, err := time.Parse("2006-01-02", request.ChangeDate); err != nil {
			writeError(w, 400, "日期不正确")
			return
		}
	} else {
		locale, valid := normalizedSiteAffairsAdminLocale(request.Locale)
		if !valid || request.BaseRevision == nil || *request.BaseRevision < 0 {
			writeError(w, 400, "更新记录语言或译文版本不正确")
			return
		}
		request.Locale = locale
		request.Title = strings.TrimSpace(request.Title)
		request.BodyMarkdown = strings.TrimSpace(request.BodyMarkdown)
		if !validSiteTranslation(w, request.Title, request.BodyMarkdown, request.Publish, request.Withdraw) {
			return
		}
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, 500, "创建更新记录事务失败")
		return
	}
	defer tx.Rollback(r.Context())
	var internalID, revision, publishedRevision int64
	var updatedAt time.Time
	var overall, status string
	if request.Reschedule {
		err = tx.QueryRow(r.Context(), `update site_changelogs set change_date=$2::text::date,updated_at=greatest(clock_timestamp(),updated_at+interval '1 microsecond') where public_id=$1 and updated_at=$3 returning id,updated_at,status`, id, request.ChangeDate, *request.BaseUpdatedAt).Scan(&internalID, &updatedAt, &overall)
	} else {
		// Publications serialize parent visibility; locale CAS is independent of
		// both the global date version and the other translators' working copies.
		lock := " for key share"
		if request.Publish || request.Withdraw {
			lock = " for no key update"
		}
		err = tx.QueryRow(r.Context(), `select id,updated_at,status from site_changelogs where public_id=$1`+lock, id).Scan(&internalID, &updatedAt, &overall)
		if err == nil {
			revision, publishedRevision, err = saveChangelogTranslation(r, tx, internalID, request, *request.BaseRevision)
		}
		status = "draft"
		if request.Publish {
			status = "published"
		}
		if err == nil && (request.Publish || request.Withdraw) {
			err = tx.QueryRow(r.Context(), `update site_changelogs set status=case when exists(select from site_changelog_translations where changelog_id=$1 and published_revision>0) then 'published' else 'draft' end where id=$1 returning status,updated_at`, internalID).Scan(&overall, &updatedAt)
		}
	}
	if errors.Is(err, pgx.ErrNoRows) {
		current, e := loadAdminSiteChangelogDetail(r.Context(), tx, id)
		if errors.Is(e, pgx.ErrNoRows) {
			writeError(w, 404, "更新记录不存在")
			return
		}
		if e != nil {
			writeError(w, 500, "读取更新记录当前版本失败")
			return
		}
		writeAPIError(w, 409, "SITE_CHANGELOG_EDIT_CONFLICT", "更新记录已被其他管理员更新", 0, map[string]any{"changeDate": current.ChangeDate, "status": current.Status, "translations": current.Translations, "updatedAt": current.UpdatedAt})
		return
	}
	if err != nil {
		writeError(w, 500, "保存更新记录失败")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, 500, "failed to persist site affairs activity")
		return
	}
	if err = recordAdminOperation(r, tx, "site_affairs.changelog.update", id, 200, map[string]any{"locale": request.Locale, "published": request.Publish, "withdraw": request.Withdraw, "reschedule": request.Reschedule, "updatedAt": updatedAt}); err != nil {
		writeError(w, 500, "failed to record admin operation")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, 500, "保存更新记录失败")
		return
	}
	if request.Reschedule {
		writeJSON(w, 200, map[string]any{"id": id, "changeDate": request.ChangeDate, "status": overall, "updatedAt": updatedAt})
		return
	}
	writeJSON(w, 200, changelogReceipt(id, overall, status, updatedAt, revision, publishedRevision))
}

func changelogReceipt(id, overall, status string, updatedAt time.Time, revision, published int64) map[string]any {
	return map[string]any{"id": id, "status": overall, "translationStatus": status, "updatedAt": updatedAt, "revision": revision, "publishedRevision": published}
}

func saveChangelogTranslation(r *http.Request, tx pgx.Tx, id int64, req saveSiteChangelogRequest, base int64) (int64, int64, error) {
	var revision, published int64
	actor := currentClaims(r).Subject
	status, summary := "draft", ""
	if req.Publish {
		status = "published"
		summary = markdownSummary(req.BodyMarkdown)
	}
	var row pgx.Row
	switch {
	case req.Withdraw:
		row = tx.QueryRow(r.Context(), `update site_changelog_translations set published_revision=0,published_summary='',status='draft',revision=revision+1,updated_by=$4,updated_at=clock_timestamp() where changelog_id=$1 and locale=$2 and revision=$3 and published_revision>0 returning revision,published_revision`, id, req.Locale, base, actor)
	case base == 0:
		row = tx.QueryRow(r.Context(), `insert into site_changelog_translations(changelog_id,locale,title,body_markdown,status,updated_by,published_summary)
 values($1,$2,$3,$4,$5,$6,$7) on conflict(changelog_id,locale) do nothing returning revision,published_revision`, id, req.Locale, req.Title, req.BodyMarkdown, status, actor, summary)
	default:
		row = tx.QueryRow(r.Context(), `update site_changelog_translations set title=$3,body_markdown=$4,status=$5,updated_by=$6,revision=revision+1,
 published_summary=case when $5='published' then $7 else published_summary end,updated_at=clock_timestamp()
 where changelog_id=$1 and locale=$2 and revision=$8 returning revision,published_revision`, id, req.Locale, req.Title, req.BodyMarkdown, status, actor, summary, base)
	}
	err := row.Scan(&revision, &published)
	return revision, published, err
}

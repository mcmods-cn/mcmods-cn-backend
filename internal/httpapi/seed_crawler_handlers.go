package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

var seedCrawlerProjectTypes = stringSet("mod", "plugin", "shader_pack", "resource_pack")

type seedCrawlerConfigRequest struct {
	Revision           int64    `json:"revision"`
	TargetLocales      []string `json:"targetLocales"`
	Enabled            bool     `json:"enabled"`
	ProjectTypes       []string `json:"projectTypes"`
	BatchSize          int      `json:"batchSize"`
	DailyLimit         int      `json:"dailyLimit"`
	MinimumDownloads   int64    `json:"minimumDownloads"`
	IntervalSeconds    int      `json:"intervalSeconds"`
	MaxConcurrency     int      `json:"maxConcurrency"`
	AIDailyTokenBudget int64    `json:"aiDailyTokenBudget"`
	AutoSubmitReview   bool     `json:"autoSubmitReview"`
}

func normalizeSeedCrawlerTypes(values []string) ([]string, bool) {

	result := make([]string, 0, len(values))
	seen := map[string]bool{}
	for _, raw := range values {
		projectType := strings.ToLower(strings.TrimSpace(raw))
		if projectType != "mod" {
			projectType = normalizeSimpleProjectType(projectType)
		}
		if !seedCrawlerProjectTypes[projectType] {
			return nil, false
		}
		if !seen[projectType] {
			seen[projectType] = true
			result = append(result, projectType)
		}
	}
	return result, len(result) > 0 && len(result) <= len(seedCrawlerProjectTypes)
}

type seedConfigView struct {
	Config    seedCrawlerConfigRequest `json:"config"`
	UpdatedBy *int64                   `json:"updatedBy"`
	UpdatedAt time.Time                `json:"updatedAt"`
	LastRunAt *time.Time               `json:"lastRunAt"`
	NextRunAt *time.Time               `json:"nextRunAt"`
}

func loadSeedConfig(ctx context.Context, db databaseQuery, lock string) (seedConfigView, error) {
	var v seedConfigView
	c := &v.Config
	err := db.QueryRow(ctx, `select revision,enabled,project_types,batch_size,daily_limit,minimum_downloads,interval_seconds,max_concurrency,ai_daily_token_budget,auto_submit_review,target_locales,last_run_at,next_run_at,updated_by,updated_at from seed_crawler_configs where id`+lock).Scan(&c.Revision, &c.Enabled, &c.ProjectTypes, &c.BatchSize, &c.DailyLimit, &c.MinimumDownloads, &c.IntervalSeconds, &c.MaxConcurrency, &c.AIDailyTokenBudget, &c.AutoSubmitReview, &c.TargetLocales, &v.LastRunAt, &v.NextRunAt, &v.UpdatedBy, &v.UpdatedAt)
	return v, err
}
func (s *Server) adminSeedCrawler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if r.Method != http.MethodPut {
		v, err := loadSeedConfig(ctx, s.db, "")
		if err != nil {
			writeError(w, 500, "读取爬虫配置失败")
			return
		}
		writeJSON(w, 200, v)
		return
	}
	var q seedCrawlerConfigRequest
	if decodeJSON(r, &q) != nil {
		writeError(w, 400, "爬虫配置格式不正确")
		return
	}
	if q.Revision < 1 {
		writeAPIError(w, 428, "SEED_REVISION_REQUIRED", "请先读取爬虫配置", 0, nil)
		return
	}
	types, valid := normalizeSeedCrawlerTypes(q.ProjectTypes)
	if !valid {
		writeAPIError(w, 400, "SEED_PROJECT_TYPES_INVALID", "无效项目类型", 0, map[string]string{"field": "projectTypes"})
		return
	}
	q.ProjectTypes = types
	if q.BatchSize < 1 || q.BatchSize > 50 || q.DailyLimit < 1 || q.DailyLimit > 1000 || q.MinimumDownloads < 0 || q.IntervalSeconds < 60 || int64(q.IntervalSeconds) > 2147483647 || q.MaxConcurrency < 1 || q.MaxConcurrency > 16 || q.AIDailyTokenBudget < 0 {
		writeError(w, 400, "爬虫配置超出安全范围")
		return
	}
	if q.TargetLocales == nil {
		q.TargetLocales = supportedContentLocaleList()
	}
	for i, raw := range q.TargetLocales {
		tag := normalizeContentLocale(raw)
		if _, ok := supportedEditableContentLocales[tag]; !ok {
			writeError(w, 400, "invalid targetLocales")
			return
		}
		q.TargetLocales[i] = tag
	}
	slices.Sort(q.TargetLocales)
	q.TargetLocales = slices.Compact(q.TargetLocales)
	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeError(w, 500, "保存爬虫配置失败")
		return
	}
	defer tx.Rollback(ctx)
	actor, ok := requireCurrentWriteActor(w, r, tx)
	if !ok {
		return
	}
	if !claimsAllow(actor, "seed_crawler.configure") {
		writeError(w, 403, "permission denied")
		return
	}
	prior, err := loadSeedConfig(ctx, tx, " for update")
	if err != nil {
		writeError(w, 500, "读取爬虫配置失败")
		return
	}
	if q.Revision != prior.Config.Revision {
		writeAPIError(w, 409, "SEED_CONFIG_CONFLICT", "爬虫配置已更新", 0, prior)
		return
	}
	tag, err := tx.Exec(ctx, `update seed_crawler_configs set revision=revision+1,enabled=$1,project_types=$2,batch_size=$3,daily_limit=$4,minimum_downloads=$5,interval_seconds=$6,max_concurrency=$7,ai_daily_token_budget=$8,auto_submit_review=$9,updated_by=$10,target_locales=$11,
 next_run_at=case when not $1 then null when not enabled then now() when interval_seconds<>$6 then greatest(now(),coalesce(last_run_at,now())+make_interval(secs=>$6::int)) else coalesce(next_run_at,now()) end,updated_at=now() where id and revision=$12`, q.Enabled, q.ProjectTypes, q.BatchSize, q.DailyLimit, q.MinimumDownloads, q.IntervalSeconds, q.MaxConcurrency, q.AIDailyTokenBudget, q.AutoSubmitReview, actor.Subject, q.TargetLocales, q.Revision)
	if err != nil || tag.RowsAffected() != 1 {
		writeError(w, 500, "保存爬虫配置失败")
		return
	}
	if !slices.Equal(q.TargetLocales, prior.Config.TargetLocales) {
		// Re-evaluate pinned drafts. Per-language payment confirmations remain
		// untouched and still gate every attempted paid retry.
		if _, err = tx.Exec(ctx, `update seed_crawler_candidates set translation_retry_at=now()
 where translation_source is not null and drafted_at is null and status in ('candidate','failed')
 and translation_retry_at='infinity'`); err != nil {
			writeError(w, 503, "could not reschedule translations")
			return
		}
	}
	after, err := loadSeedConfig(ctx, tx, "")
	if err == nil {
		err = recordAdminOperation(r, tx, "seed_crawler.config.update", "seed_crawler", 200, map[string]any{"before": prior.Config, "after": after.Config})
	}
	if err != nil || tx.Commit(ctx) != nil {
		writeError(w, 500, "保存爬虫配置失败")
		return
	}
	writeJSON(w, 200, after)
}

func (s *Server) queueSeedRun(w http.ResponseWriter, r *http.Request) {
	var q struct {
		DryRun bool `json:"dryRun"`
	}
	if decodeJSON(r, &q) != nil {
		writeError(w, 400, "运行参数不正确")
		return
	}
	key, ok := requiredRequestKey(w, r, "")
	if !ok {
		return
	}
	ctx := r.Context()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeError(w, 500, "创建爬虫任务失败")
		return
	}
	defer tx.Rollback(ctx)
	actor, ok := requireCurrentWriteActor(w, r, tx)
	if !ok {
		return
	}
	if !claimsAllow(actor, "seed_crawler.run") {
		writeError(w, 403, "permission denied")
		return
	}
	digest := sha256Hex([]byte(fmt.Sprint(q.DryRun)))
	if _, err = tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended('seed-run:'||$1,0))`, fmt.Sprintf("%d:%s", actor.Subject, key)); err != nil {
		writeError(w, 503, "生成回执失败")
		return
	}
	var existing string
	var receipt map[string]any
	err = tx.QueryRow(ctx, `select request_digest,request_receipt from seed_crawler_runs where requested_by=$1 and request_key=$2`, actor.Subject, key).Scan(&existing, &receipt)
	if err == nil {
		if digest != existing {
			writeAPIError(w, 409, "SEED_RUN_CONFLICT", "幂等键已用于其他参数", 0, nil)
			return
		}
		skipRequestActivity(r)
		writeJSON(w, 202, receipt)
		return
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 503, "读取回执失败")
		return
	}
	cfg, err := loadSeedConfig(ctx, tx, " for share")
	if err != nil {
		writeError(w, 500, "读取爬虫配置失败")
		return
	}
	ai, err := readAIConfigFromSettings(ctx, tx, s.cfg.SettingsEncryptionKey, s.cfg.SettingsEncryptionKeyPrevious)
	if err != nil {
		writeAIConfigUnavailable(w)
		return
	}
	binding, bound := findAITaskModel(ai.TaskModels, aiTaskContentTranslation)
	paid := cfg.Config.AIDailyTokenBudget > 0 && bound && binding.ModelKey != "" && len(cfg.Config.TargetLocales) > 0
	if paid && !cfg.Config.Enabled && !q.DryRun {
		writeAPIError(w, 409, "SEED_PAID_DISABLED", "停用爬虫时仅允许试运行或无付费翻译的手动任务", 0, nil)
		return
	}
	var id string
	err = tx.QueryRow(ctx, `insert into seed_crawler_runs(dry_run,requested_by,request_key,request_digest) values($1,$2,$3,$4) returning public_id`, q.DryRun, actor.Subject, key, digest).Scan(&id)
	receipt = map[string]any{"id": id, "status": "pending", "dryRun": q.DryRun, "configRevision": cfg.Config.Revision, "scheduled": cfg.Config.Enabled, "paidAllowed": paid && cfg.Config.Enabled && !q.DryRun}
	if err == nil {
		_, err = tx.Exec(ctx, `update seed_crawler_runs set request_receipt=$2 where public_id=$1`, id, receipt)
	}
	if err == nil {
		err = recordAdminOperation(r, tx, "seed_crawler.run", id, 202, maps.Clone(receipt))
	}
	if err != nil || tx.Commit(ctx) != nil {
		writeError(w, 500, "创建爬虫任务失败")
		return
	}
	writeJSON(w, 202, receipt)
}

func (s *Server) adminSeedCrawlerRuns(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		s.queueSeedRun(w, r)
		return
	}
	request, err := parseSeedCrawlerRunPageRequest(r.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, "爬虫任务分页参数不正确")
		return
	}
	query, args := seedCrawlerRunPageSQL(request)
	rows, err := s.db.Query(r.Context(), query, args...)
	if err != nil {
		writeError(w, 500, "读取爬虫任务失败")
		return
	}
	defer rows.Close()
	items := make([]seedCrawlerRunSummary, 0, request.Limit+1)
	for rows.Next() {
		var item seedCrawlerRunSummary
		if err = rows.Scan(&item.InternalID, &item.ID, &item.Status, &item.DryRun, &item.Attempts, &item.Stats, &item.LastError,
			&item.CreatedAt, &item.StartedAt, &item.FinishedAt); err != nil {
			writeError(w, 500, "解析爬虫任务失败")
			return
		}
		var summary struct{ Drafts, Submitted, Failed, Discovered, ProviderFailed int }
		if err = json.Unmarshal(item.Stats, &summary); err != nil {
			writeError(w, 500, "解析爬虫统计失败")
			return
		}
		item.Drafted, item.Submitted, item.Failed, item.Discovered, item.Partial = summary.Drafts, summary.Submitted, summary.Failed, summary.Discovered, summary.ProviderFailed > 0 && item.Status == "completed"
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		writeError(w, 500, "读取爬虫任务失败")
		return
	}
	hasMore := len(items) > request.Limit
	if hasMore {
		items = items[:request.Limit]
	}
	nextCursor := ""
	if hasMore {
		last := items[len(items)-1]
		nextCursor = encodeSeedCrawlerRunPageCursor(seedCrawlerRunPageCursor{
			Version: seedCrawlerCursorVersion, Scope: request.Scope, CreatedAt: last.CreatedAt, ID: last.InternalID,
		})
	}
	writeBoundedCatalogJSON(w, map[string]any{
		"items": items, "limit": request.Limit, "hasMore": hasMore, "nextCursor": nextCursor,
		"summaryFields": []string{"status", "dryRun", "discovered", "drafted", "submitted", "failed", "createdAt"},
		"labels":        map[string]string{"status": "状态", "dryRun": "试运行", "discovered": "发现", "drafted": "草稿", "submitted": "已送审", "failed": "失败", "createdAt": "创建时间"},
	})
}

func (s *Server) seedCrawlerCandidateDetail(w http.ResponseWriter, r *http.Request) {
	externalProjectID := strings.TrimSpace(r.PathValue("id"))
	if externalProjectID == "" || len(externalProjectID) > 200 {
		writeError(w, http.StatusBadRequest, "爬虫候选 ID 不正确")
		return
	}
	if q := r.URL.Query(); q.Has("includePayload") && q.Get("includePayload") != "true" && q.Get("includePayload") != "false" || q.Has("reviewLocale") && !slices.Contains(supportedContentLocaleList(), q.Get("reviewLocale")) {
		writeError(w, 400, "候选详情参数不正确")
		return
	}
	var item seedCrawlerCandidateDetailResponse
	err := s.db.QueryRow(r.Context(), seedCrawlerCandidateDetailSQL, externalProjectID).Scan(
		&item.ExternalProjectID, &item.ProjectType, &item.Downloads, &item.Status, &item.FirstSeenRunID, &item.LastSeenRunID,
		&item.Payload, &item.LastError,
		&item.CreatedAt, &item.UpdatedAt, &item.DraftID, &item.DraftState,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "爬虫候选不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取爬虫候选详情失败")
		return
	}
	if r.URL.Query().Get("includePayload") != "true" {
		item.Payload = nil
	}
	rows, err := s.db.Query(r.Context(), `select task.locale,task.status,task.attempts,
		task.paid_attempt=task.attempts and task.paid_attempt>0 and (task.status='failed' or (task.status='running' and task.retry_at<=now())),case when task.status='running' and task.retry_at<=now() and task.paid_attempt=task.attempts then 'usage_unknown' else task.failure_kind end,task.estimated_tokens,
 case when task.failure_kind='quota' then (current_date+1)::timestamptz when isfinite(task.retry_at) and task.status<>'completed' then task.retry_at end,
 c.translation_source is not null and c.review_state='' and exists(select from seed_crawler_configs where id and enabled and ai_daily_token_budget>0 and task.locale=any(target_locales) and c.project_type=any(project_types))
		from seed_crawler_translation_tasks task join seed_crawler_candidates c on c.id=task.candidate_id
		where c.external_project_id=$1 and task.locale=any($2::text[]) order by task.locale`, externalProjectID, supportedContentLocaleList())
	if err == nil {
		item.Translations, err = pgx.CollectRows(rows, pgx.RowToStructByPos[seedTranslationProgress])
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取翻译进度失败")
		return
	}
	for i := range item.Translations {
		t := &item.Translations[i]
		t.CanRetry = t.CanRetry && t.RetryRequired && claimsAllow(currentClaims(r), "seed_crawler.run")
	}
	if err = s.loadSeedReview(r, &item); err != nil {
		writeError(w, 500, "读取翻译复核状态失败")
		return
	}
	writeBoundedCatalogJSON(w, item)
}

func (s *Server) retrySeedTranslation(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, locale := r.PathValue("id"), r.PathValue("locale")
	var q struct {
		Attempt int  `json:"attempt"`
		Confirm bool `json:"confirmPaidRetry"`
	}
	if decodeJSON(r, &q) != nil || !q.Confirm || q.Attempt <= 0 || !slices.Contains(supportedContentLocaleList(), locale) {
		writeAPIError(w, 400, "SEED_RETRY_CONFIRMATION_REQUIRED", "请确认该语言的新增付费尝试", 0, nil)
		return
	}
	var actorErr error
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		actor, err := resolveCurrentWriteActorTx(ctx, tx, currentClaims(r))
		if err != nil {
			actorErr = err
			return err
		}
		if !claimsAllow(actor, "seed_crawler.run") {
			return errAIExecutionPolicy
		}
		var candidate int64
		if err = tx.QueryRow(ctx, `select id from seed_crawler_candidates where external_project_id=$1 for update`, id).Scan(&candidate); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `update seed_crawler_translation_tasks set status='pending',retry_at=now(),updated_at=now(),failure_kind='',attempt_reserved_tokens=0
			where candidate_id=$1 and locale=$2 and attempts=$3 and paid_attempt=attempts and paid_attempt>0
 and exists(select from seed_crawler_candidates c join seed_crawler_configs cfg on cfg.id where c.id=$1 and c.translation_source is not null and c.review_state='' and cfg.enabled and cfg.ai_daily_token_budget>0 and $2=any(cfg.target_locales) and c.project_type=any(cfg.project_types))
			and (status='failed' or (status='running' and retry_at<=now()))`, candidate, locale, q.Attempt)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errAITaskDeliveryRetryUnavailable
		}
		if _, err = tx.Exec(ctx, `update seed_crawler_candidates set translation_retry_at=now() where id=$1`, candidate); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `insert into app_logs(category,level,actor_id,action,target,payload) values('security','warn',$1,'seed_translation_retry',$2,jsonb_build_object('locale',$3::text,'attempt',$4::int))`, actor.Subject, id, locale, q.Attempt)
		return err
	})
	switch {
	case actorErr != nil:
		writeCurrentWriteActorFailure(w, actorErr)
	case errors.Is(err, errAIExecutionPolicy):
		writeError(w, 403, "缺少爬虫运行权限")
	case errors.Is(err, pgx.ErrNoRows):
		writeError(w, 404, "候选不存在")
	case errors.Is(err, errAITaskDeliveryRetryUnavailable):
		writeError(w, 409, "该语言尚无可重试的付费尝试")
	case err != nil:
		writeError(w, 500, "恢复候选翻译失败")
	default:
		writeJSON(w, 202, map[string]string{"externalProjectId": id, "locale": locale, "status": "pending"})
	}
}

func (s *Server) adminSeedCrawlerCandidates(w http.ResponseWriter, r *http.Request) {
	request, err := parseSeedCrawlerCandidatePageRequest(r.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, "爬虫候选分页参数不正确")
		return
	}
	query, args := seedCrawlerCandidatePageSQL(request)
	rows, err := s.db.Query(r.Context(), query, args...)
	if err != nil {
		writeError(w, 500, "读取爬虫候选失败")
		return
	}
	defer rows.Close()
	items := make([]seedCrawlerCandidateSummary, 0, request.Limit+1)
	for rows.Next() {
		var item seedCrawlerCandidateSummary
		if err = rows.Scan(&item.InternalID, &item.ExternalProjectID, &item.ProjectType, &item.Downloads, &item.Status,
			&item.FirstSeenRunID, &item.LastSeenRunID, &item.LastError, &item.CreatedAt, &item.UpdatedAt, &item.DraftID, &item.DraftState); err != nil {
			writeError(w, 500, "解析爬虫候选失败")
			return
		}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		writeError(w, 500, "读取爬虫候选失败")
		return
	}
	hasMore := len(items) > request.Limit
	if hasMore {
		items = items[:request.Limit]
	}
	nextCursor := ""
	if hasMore {
		last := items[len(items)-1]
		nextCursor = encodeSeedCrawlerCandidatePageCursor(seedCrawlerCandidatePageCursor{
			Version: seedCrawlerCursorVersion, Scope: request.Scope, Downloads: last.Downloads, ID: last.InternalID,
		})
	}
	writeBoundedCatalogJSON(w, map[string]any{
		"summaryFields": []string{"externalProjectId", "projectType", "status", "draftState", "downloads", "updatedAt"},
		"labels":        map[string]string{"externalProjectId": "来源项目", "projectType": "项目类型", "status": "状态", "draftState": "草稿状态", "downloads": "下载量", "updatedAt": "更新时间"},
		"items":         items, "limit": request.Limit, "hasMore": hasMore, "nextCursor": nextCursor,
	})
}

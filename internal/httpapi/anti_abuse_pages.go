package httpapi

import (
	"maps"
	"math"
	"mcmods-cn-backend/internal/antiabuse"
	"net/http"
	"slices"
	"time"
)

const activeRestrictionSQL = `lifted_at is null and starts_at<=now() and (ends_at is null or ends_at>now())`

type restrictionMode struct {
	RequiresActions bool     `json:"requiresActions"`
	Global          bool     `json:"global"`
	DefaultActions  []string `json:"defaultActions"`
}

var restrictionModes = map[string]restrictionMode{
	"cooldown": {RequiresActions: true}, "moderation": {RequiresActions: true}, "challenge": {RequiresActions: true},
	"no_comment": {DefaultActions: []string{"comment.create", "comment.reply", "comment.edit"}},
	"no_review":  {DefaultActions: []string{"review.submit", "community.submit"}}, "no_upload": {DefaultActions: []string{"upload.create"}},
	"read_only": {Global: true}, "temporary_ban": {Global: true}, "permanent_ban": {Global: true},
}
var restrictionActions = append(slices.Sorted(maps.Keys(antiabuse.DefaultSettings().Policies)), "*")

type riskPage struct {
	limit    int
	scope    string
	from, at time.Time
	id       int64
}

func riskPageRequest(w http.ResponseWriter, r *http.Request, extra ...string) (riskPage, bool) {
	q := r.URL.Query()
	keys := append(extra, "userId", "from", "to", "cursor", "limit")
	for k, v := range q {
		if !slices.Contains(keys, k) || len(v) != 1 || len(v[0]) > 768 {
			writeError(w, 400, "invalid risk filter")
			return riskPage{}, false
		}
	}
	limit, ok := parsePageLimit(q.Get("limit"), 100, 500)
	from, e1 := parseCleanupBoundary(q.Get("from"))
	to, e2 := parseCleanupBoundary(q.Get("to"))
	if !ok || e1 != nil || e2 != nil || from != nil && to != nil && !from.Before(*to) {
		writeError(w, 400, "invalid risk page")
		return riskPage{}, false
	}
	raw := q.Get("cursor")
	q.Del("cursor")
	q.Del("limit")
	p := riskPage{limit: limit, scope: r.URL.Path + "?" + q.Encode(), at: time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC), id: math.MaxInt64}
	if from != nil {
		p.from = *from
	}
	if to != nil {
		p.at = *to
		p.id = 0
	}
	if raw != "" {
		cursor, err := parseUserCursor(raw, p.scope)
		if err != nil || cursor.ID <= 0 || cursor.At.Before(p.from) || !cursor.At.Before(p.at) {
			writeError(w, 400, "invalid risk cursor")
			return riskPage{}, false
		}
		p.id, p.at = cursor.ID, cursor.At
	}
	return p, true
}
func (p riskPage) write(w http.ResponseWriter, items []map[string]any, at string, out map[string]any) {
	more := len(items) > p.limit
	next := ""
	if more {
		items = items[:p.limit]
		last := items[len(items)-1]
		next = userPageCursor{At: last[at].(time.Time), ID: last["row_id"].(int64)}.encode(p.scope)
	}
	for _, item := range items {
		delete(item, "row_id")
	}
	out["items"], out["hasMore"], out["nextCursor"] = items, more, next
	writeJSON(w, 200, out)
}

// Keep codes as stable identifiers. Clients can override these Chinese labels.
var riskLabels = func() map[string]string {
	labels := map[string]string{
		"new_account": "新账户", "email_unverified": "邮箱未验证", "account_risk_state": "账户风险", "emergency_mode": "应急模式", "honeypot_filled": "诱捕字段命中", "suspicious_client": "可疑客户端", "automated_write_client": "自动化写入", "challenge_required_state": "需完成验证", "moderation_required_state": "需人工审核", "administrator_challenge_required": "管理员要求验证", "administrator_moderation_required": "管理员要求审核", "exact_duplicate_network_or_object": "同网络或对象内容重复", "near_duplicate_content": "内容相似",
		"comment.create": "发表评论", "comment.reply": "回复评论", "comment.edit": "编辑评论", "message.send": "发送私信", "report.create": "举报", "upload.create": "上传文件", "review.submit": "提交审核", "community.submit": "社区投稿", "reaction.write": "评价或互动", "favorite.write": "收藏", "follow.write": "关注", "write.generic": "其他写入", "*": "所有动作",
		"allow": "允许", "allow_with_log": "允许并记录", "challenge": "要求验证", "delay": "延迟", "moderation": "人工审核", "temp_block": "临时拦截", "deny": "拒绝", "account_review": "账户复核",
		"human": "普通用户", "verified_search_engine": "认证搜索引擎", "allowed_bot": "许可机器人", "monitoring_bot": "监控机器人", "unknown_crawler": "未知爬虫", "suspicious_bot": "可疑机器人", "blocked_bot": "已阻止机器人",
		"unreviewed": "待复核", "acknowledged": "已确认", "false_positive": "误报", "confirmed_malicious": "确认恶意",
		"cooldown": "冷却", "no_comment": "禁止评论", "no_review": "禁止送审", "no_upload": "禁止上传", "read_only": "只读", "temporary_ban": "临时封禁", "permanent_ban": "永久封禁",
		"account_status": "账户状态异常", "active_restriction": "已有生效限制", "crawler_write_forbidden": "机器人写入受限", "pending_review_quota": "待审数超限", "invalid_form_token": "表单凭证无效", "form_submitted_too_fast": "提交过快", "missing_form_token": "缺少表单凭证", "challenge_passed": "验证通过", "challenge_failed": "验证失败", "challenge_provider_unavailable": "验证服务不可用", "challenge_issue_failed": "签发验证失败", "fingerprint_degraded": "内容比对降级", "exact_duplicate_user": "重复内容", "concurrent_exact_duplicate": "并发重复提交", "rate_object_user": "同一对象操作过频",
	}
	for period, window := range map[string]string{"burst": "短时", "hour": "小时", "day": "每日"} {
		for dim, who := range map[string]string{"user": "用户", "session": "会话", "ip": "IP", "subnet": "网段", "device": "设备"} {
			labels["rate_"+period+"_"+dim] = who + window + "限流"
		}
	}
	return labels
}()

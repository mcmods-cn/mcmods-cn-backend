package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/antiabuse"
)

var antiAbuseFormActions = stringSet("comment.create", "comment.reply", "comment.edit", "message.send", "report.create", "upload.create", "review.submit", "community.submit")

func (s *Server) antiAbuseFormToken(w http.ResponseWriter, r *http.Request) {
	action := strings.TrimSpace(r.URL.Query().Get("action"))
	objectKey := strings.TrimSpace(r.URL.Query().Get("object"))
	if !antiAbuseFormActions[action] || objectKey == "" || len(objectKey) > 160 || !strings.HasPrefix(objectKey, "/api/v1/") {
		writeError(w, http.StatusBadRequest, "invalid anti-abuse form scope")
		return
	}
	claims := currentClaims(r)
	token, err := s.antiAbuse.IssueFormToken(r.Context(), claims.Subject, claims.SessionID, s.requestClientLocation(r).IP, action, objectKey)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "failed to issue form token")
		return
	}
	writeJSON(w, http.StatusOK, token)
}

func (s *Server) adminAntiAbuseConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		settings, err := s.antiAbuse.Settings(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to load anti-abuse configuration")
			return
		}
		writeJSON(w, http.StatusOK, settings)
		return
	}
	var input struct {
		antiabuse.Settings
		ExpectedRevision *int64 `json:"expectedRevision"`
	}
	if decodeJSON(r, &input) != nil || input.ExpectedRevision == nil || *input.ExpectedRevision < 0 {
		writeError(w, 400, "expectedRevision required")
		return
	}
	if err := antiabuse.ValidateSettings(input.Settings); err != nil {
		writeAPIError(w, 400, "invalid_anti_abuse_config", err.Error(), 0, nil)
		return
	}
	input.Settings.Revision = *input.ExpectedRevision
	s.saveRiskSettings(w, r, input.Settings, false)
}
func (s *Server) adminResetAntiAbuseConfig(w http.ResponseWriter, r *http.Request) {
	defaults := antiabuse.DefaultSettings()
	if r.Method == http.MethodGet {
		writeJSON(w, 200, defaults)
		return
	}
	var input struct {
		ExpectedRevision *int64 `json:"expectedRevision"`
	}
	if decodeJSON(r, &input) != nil || input.ExpectedRevision == nil || *input.ExpectedRevision < 0 {
		writeError(w, 400, "expectedRevision required")
		return
	}
	defaults.Revision = *input.ExpectedRevision
	s.saveRiskSettings(w, r, defaults, true)
}
func (s *Server) saveRiskSettings(w http.ResponseWriter, r *http.Request, settings antiabuse.Settings, reset bool) {
	saved, err := s.antiAbuse.SaveSettings(r.Context(), settings, currentClaims(r).Subject, reset)
	if errors.Is(err, antiabuse.ErrSettingsConflict) {
		writeAPIError(w, 409, "ANTI_ABUSE_CONFIG_CHANGED", "settings changed", 0, map[string]any{"current": saved})
		return
	}
	if err != nil {
		writeError(w, 500, "failed to save anti-abuse configuration")
		return
	}
	writeJSON(w, 200, saved)
}

func (s *Server) adminAntiAbuseOverview(w http.ResponseWriter, r *http.Request) {
	rows, err := s.db.Query(r.Context(), `select outcome,count(*) filter(where created_at>now()-interval '1 hour'),
 count(*) filter(where created_at>now()-interval '24 hours'),count(*),
 count(*) filter(where created_at>now()-interval '24 hours' and rule_codes@>array['challenge_passed']),
 count(*) filter(where created_at>now()-interval '24 hours' and rule_codes@>array['challenge_failed']),
 count(*) filter(where created_at>now()-interval '24 hours' and rule_codes&&array['exact_duplicate_user','concurrent_exact_duplicate']),
 count(*) filter(where created_at>now()-interval '24 hours' and crawler_class in ('verified_search_engine','allowed_bot','monitoring_bot')),
 count(*) filter(where created_at>now()-interval '24 hours' and crawler_class in ('unknown_crawler','suspicious_bot'))
 from anti_abuse_events where created_at>now()-interval '7 days' group by outcome`)
	if err != nil {
		writeError(w, 500, "failed to load anti-abuse overview")
		return
	}
	defer rows.Close()
	counts := map[string]map[string]int64{"1h": {}, "24h": {}, "7d": {}}
	var challengePassed, challengeFailed, duplicateBlocked, verifiedCrawlerReads, unknownCrawlerReads int64
	for rows.Next() {
		var outcome string
		var hour, day, week, passed, failed, duplicates, verified, unknown int64
		if err = rows.Scan(&outcome, &hour, &day, &week, &passed, &failed, &duplicates, &verified, &unknown); err != nil {
			writeError(w, 500, "failed to decode counts")
			return
		}
		counts["1h"][outcome], counts["24h"][outcome], counts["7d"][outcome] = hour, day, week
		challengePassed += passed
		challengeFailed += failed
		duplicateBlocked += duplicates
		verifiedCrawlerReads += verified
		unknownCrawlerReads += unknown
	}
	if rows.Err() != nil {
		writeError(w, 500, "failed to read counts")
		return
	}
	var restricted, highRisk int64
	if err = s.db.QueryRow(r.Context(), `select (select count(*) from anti_abuse_restrictions where `+activeRestrictionSQL+`),
 (select count(*) from anti_abuse_user_states where trust_level in ('high_risk','restricted'))`).Scan(&restricted, &highRisk); err != nil {
		writeError(w, 500, "failed to load anti-abuse overview")
		return
	}
	trend, err := s.querySimpleRows(r, `select stat_date,action,outcome,crawler_class,event_count from anti_abuse_daily_stats where stat_date>=current_date-30 order by stat_date,action,outcome`)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load anti-abuse overview")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"counts": counts, "activeRestrictions": restricted, "highRiskUsers": highRisk, "trend": trend,
		"challengePassed24h": challengePassed, "challengeFailed24h": challengeFailed, "duplicateBlocked24h": duplicateBlocked,
		"verifiedCrawlerReads24h": verifiedCrawlerReads, "unknownCrawlerReads24h": unknownCrawlerReads})
}

func (s *Server) adminAntiAbuseEvents(w http.ResponseWriter, r *http.Request) {
	page, ok := riskPageRequest(w, r, "action", "outcome", "disposition", "sensitive")
	if !ok {
		return
	}
	q := r.URL.Query()
	if !stringSet("", "true", "false")[q.Get("sensitive")] || !stringSet("", "unreviewed", "acknowledged", "false_positive", "confirmed_malicious")[q.Get("disposition")] {
		writeError(w, 400, "invalid event filter")
		return
	}
	sensitive := q.Get("sensitive") == "true" && claimsAllow(currentClaims(r), "security.anti-abuse.sensitive")
	rows, err := s.db.Query(r.Context(), `select event.public_id,coalesce(account.public_id,''),coalesce(account.username,''),event.action,event.object_type,event.object_key,
		event.outcome,event.risk_score,event.rule_codes,event.ip_hash,event.subnet_hash,event.device_hash,event.crawler_class,event.content_hash,event.similarity,
		event.disposition,event.review_note,event.created_at,event.id,event.revision,coalesce(link.public_id,'')
		from anti_abuse_events event left join users account on account.id=event.user_id
		left join anti_abuse_restrictions link on link.decision_source=event.decision_source
 where ($1='' or event.action=$1) and ($2='' or event.outcome=$2) and ($3='' or event.disposition=$3)
 and ($4='' or account.public_id=$4) and event.created_at>=$5 and (event.created_at,event.id)<($6,$7)
 order by event.created_at desc,event.id desc limit $8`, q.Get("action"), q.Get("outcome"), q.Get("disposition"), q.Get("userId"), page.from, page.at, page.id, page.limit+1)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load anti-abuse events")
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var id, userID, username, actionValue, objectType, objectKey, outcomeValue, ipHash, subnetHash, deviceHash, crawlerClass, contentHash, disposition, reviewNote string
		var score, similarity int
		var rowID, revision int64
		var link string
		var rules []string
		var createdAt time.Time
		if err = rows.Scan(&id, &userID, &username, &actionValue, &objectType, &objectKey, &outcomeValue, &score, &rules, &ipHash, &subnetHash, &deviceHash, &crawlerClass, &contentHash, &similarity, &disposition, &reviewNote, &createdAt, &rowID, &revision, &link); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to load anti-abuse events")
			return
		}
		if !sensitive {
			ipHash, subnetHash, deviceHash = redactHash(ipHash), redactHash(subnetHash), redactHash(deviceHash)
		}
		items = append(items, map[string]any{"id": id, "userId": userID, "username": username, "action": actionValue, "objectType": objectType,
			"objectKey": objectKey, "outcome": outcomeValue, "riskScore": score, "rules": rules, "ipHash": ipHash, "subnetHash": subnetHash,
			"deviceHash": deviceHash, "crawlerClass": crawlerClass, "contentHash": redactHash(contentHash), "similarity": similarity,
			"disposition": disposition, "reviewNote": reviewNote, "createdAt": createdAt, "row_id": rowID, "revision": revision, "restrictionId": link})
	}
	if err = rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load anti-abuse events")
		return
	}
	page.write(w, items, "createdAt", map[string]any{"labels": riskLabels})
}

func (s *Server) adminReviewAntiAbuseEvent(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Expected    *int64 `json:"expectedRevision"`
		Disposition string `json:"disposition"`
		Note        string `json:"note"`
	}
	if decodeJSON(r, &request) != nil || request.Expected == nil || *request.Expected <= 0 || !stringSet("acknowledged", "false_positive", "confirmed_malicious")[request.Disposition] || len(request.Note) > 2000 {
		writeError(w, http.StatusBadRequest, "invalid event disposition")
		return
	}
	id := strings.ToLower(r.PathValue("id"))
	var revision int64
	err := s.db.QueryRow(r.Context(), `with updated as (
 update anti_abuse_events set disposition=$2,review_note=$3,reviewed_by=$4,reviewed_at=clock_timestamp() where public_id=$1 and revision=$5
 returning public_id,revision,reviewed_by,disposition,review_note,reviewed_at)
 insert into anti_abuse_review_history select * from updated returning revision`, id, request.Disposition, strings.TrimSpace(request.Note), currentClaims(r).Subject, *request.Expected).Scan(&revision)
	if errors.Is(err, pgx.ErrNoRows) {
		var disposition, note string
		err = s.db.QueryRow(r.Context(), `select revision,disposition,review_note from anti_abuse_events where public_id=$1`, id).Scan(&revision, &disposition, &note)
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, 404, "event not found")
			return
		}
		if err == nil {
			writeAPIError(w, 409, "EVENT_REVIEW_CHANGED", "event review changed", 0, map[string]any{"revision": revision, "disposition": disposition, "reviewNote": note})
			return
		}
	}
	if err != nil {
		writeError(w, 500, "failed to review event")
		return
	}
	writeJSON(w, 200, map[string]any{"updated": true, "revision": revision})
}

type riskState struct {
	TrustLevel      string `json:"trustLevel"`
	RiskScore       int    `json:"riskScore"`
	ManuallyTrusted bool   `json:"manuallyTrusted"`
	Revision        int64  `json:"revision"`
}

func (s *Server) adminUpdateAntiAbuseUserState(w http.ResponseWriter, r *http.Request) {
	id := strings.ToLower(r.PathValue("id"))
	var request struct {
		Expected        *int64  `json:"expectedRevision"`
		TrustLevel      *string `json:"trustLevel"`
		RiskScore       *int    `json:"riskScore"`
		ManuallyTrusted *bool   `json:"manuallyTrusted"`
	}
	read := r.Method == http.MethodGet
	if !read && (decodeJSON(r, &request) != nil || request.Expected == nil || *request.Expected < 0 ||
		request.TrustLevel == nil && request.RiskScore == nil && request.ManuallyTrusted == nil ||
		request.TrustLevel != nil && !stringSet("new", "normal", "trusted", "high_risk", "restricted")[*request.TrustLevel] ||
		request.RiskScore != nil && (*request.RiskScore < 0 || *request.RiskScore > 1000)) {
		writeError(w, 400, "invalid user risk state")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, 500, "cannot open risk transaction")
		return
	}
	defer tx.Rollback(r.Context())
	var uid int64
	var state riskState
	sql := `select id from users where public_id=$1`
	if !read {
		sql += " for update"
	}
	err = tx.QueryRow(r.Context(), sql, id).Scan(&uid)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 404, "user was not found")
		return
	}
	if err != nil {
		writeError(w, 500, "failed to find user")
		return
	}
	sql = `select trust_level,risk_score,manually_trusted,revision from anti_abuse_user_states where user_id=$1`
	if !read {
		sql += " for update"
	}
	err = tx.QueryRow(r.Context(), sql, uid).Scan(&state.TrustLevel, &state.RiskScore, &state.ManuallyTrusted, &state.Revision)
	if errors.Is(err, pgx.ErrNoRows) {
		state.TrustLevel = "normal"
	} else if err != nil {
		writeError(w, 500, "failed to read risk state")
		return
	}
	if read {
		writeJSON(w, 200, state)
		return
	}
	if state.Revision != *request.Expected {
		writeAPIError(w, 409, "RISK_STATE_CHANGED", "risk state changed", 0, map[string]any{"current": state})
		return
	}
	if _, allowed := requireCurrentWritePermission(w, r, tx, "security.anti-abuse.write"); !allowed {
		return
	}
	before := state
	err = tx.QueryRow(r.Context(), `insert into anti_abuse_user_states as risk(user_id,trust_level,risk_score,manually_trusted)
 values($1,coalesce($2,'normal'),coalesce($3,0),coalesce($4,false))
 on conflict(user_id) do update set trust_level=coalesce($2,risk.trust_level),risk_score=coalesce($3,risk.risk_score),
 manually_trusted=coalesce($4,risk.manually_trusted),updated_at=now() where risk.revision=$5
 returning trust_level,risk_score,manually_trusted,revision`, uid, request.TrustLevel, request.RiskScore, request.ManuallyTrusted, before.Revision).Scan(&state.TrustLevel, &state.RiskScore, &state.ManuallyTrusted, &state.Revision)
	if err != nil {
		writeError(w, 500, "failed to update user risk state")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, 500, "failed to persist anti-abuse user state activity")
		return
	}
	if err = recordAdminOperation(r, tx, "update_anti_abuse_user_state", id, http.StatusOK, map[string]any{"before": before, "after": state}); err != nil || tx.Commit(r.Context()) != nil {
		writeError(w, 500, "failed to audit risk state")
		return
	}
	writeJSON(w, 200, map[string]any{"updated": true, "current": state, "revision": state.Revision})
}

type antiAbuseRestrictionRequest struct {
	UserID          string   `json:"userId"`
	Actions         []string `json:"actions"`
	Mode            string   `json:"mode"`
	DurationMinutes int      `json:"durationMinutes"`
	Reason          string   `json:"reason"`
	AppealAllowed   bool     `json:"appealAllowed"`
}

func (s *Server) adminAntiAbuseRestrictions(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		page, ok := riskPageRequest(w, r, "status", "mode", "id")
		if !ok {
			return
		}
		q := r.URL.Query()
		if !stringSet("", "active", "expired", "lifted", "scheduled")[q.Get("status")] || q.Get("mode") != "" && !antiAbuseRestrictionModeAllowed(q.Get("mode")) {
			writeError(w, 400, "invalid restriction filter")
			return
		}
		items, err := s.querySimpleRows(r, `select * from (
 select restriction.public_id,account.public_id user_id,account.username,actions,mode,source,rule_code,risk_score,reason,automatic,appeal_allowed,
 starts_at,ends_at,lifted_at,lift_reason,restriction.id row_id,restriction.created_at,now() as "asOf",
 case when `+activeRestrictionSQL+` then 'active' when lifted_at is not null then 'lifted' when starts_at>now() then 'scheduled' else 'expired' end as state
 from anti_abuse_restrictions restriction left join users account on account.id=restriction.user_id
 where ($1='' or account.public_id=$1) and restriction.created_at>=$2 and (restriction.created_at,restriction.id)<($3,$4)
 and ($5='' or mode=$5) and ($6='' or restriction.public_id=$6)) page
 where ($7='' or state=$7) order by created_at desc,row_id desc limit $8`, q.Get("userId"), page.from, page.at, page.id, q.Get("mode"), q.Get("id"), q.Get("status"), page.limit+1)
		if err != nil {
			writeError(w, 500, "failed to load anti-abuse restrictions")
			return
		}
		page.write(w, items, "created_at", map[string]any{"modes": restrictionModes, "actions": restrictionActions, "labels": riskLabels})
		return
	}
	var request antiAbuseRestrictionRequest
	if decodeJSON(r, &request) != nil || !antiAbuseRestrictionModeAllowed(request.Mode) || len(request.Actions) > 20 || len(strings.TrimSpace(request.Reason)) < 3 {
		writeError(w, http.StatusBadRequest, "invalid anti-abuse restriction")
		return
	}
	var userID int64
	if err := s.db.QueryRow(r.Context(), `select id from users where public_id=$1`, strings.ToLower(strings.TrimSpace(request.UserID))).Scan(&userID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "user was not found")
		} else {
			writeError(w, http.StatusInternalServerError, "failed to load restriction user")
		}
		return
	}
	for _, action := range request.Actions {
		if !antiAbuseActionAllowed(action) {
			writeError(w, http.StatusBadRequest, "invalid restriction action")
			return
		}
	}
	mode := restrictionModes[request.Mode]
	if len(request.Actions) == 0 {
		request.Actions = mode.DefaultActions
	}
	if mode.RequiresActions && len(request.Actions) == 0 {
		writeError(w, 400, "at least one restriction action is required")
		return
	}
	if mode.Global {
		request.Actions = []string{"*"}
	}
	request.Actions = compactAntiAbuseActions(request.Actions)
	var minutes *int
	if request.Mode == "permanent_ban" && request.DurationMinutes != 0 {
		writeAPIError(w, 400, "RESTRICTION_DURATION_INVALID", "permanent restrictions have no duration", 0, map[string]any{"field": "durationMinutes", "max": 0})
		return
	}
	if request.Mode != "permanent_ban" {
		if request.DurationMinutes < 1 || request.DurationMinutes > 43200 {
			writeAPIError(w, 400, "RESTRICTION_DURATION_INVALID", "duration must be between 1 and 43200 minutes", 0, map[string]any{"field": "durationMinutes", "min": 1, "max": 43200})
			return
		}
		minutes = &request.DurationMinutes
	}
	var publicID string
	var startsAt time.Time
	var endsAt *time.Time
	err := s.db.QueryRow(r.Context(), `insert into anti_abuse_restrictions(user_id,actions,mode,source,reason,automatic,appeal_allowed,ends_at,created_by)
 values($1,$2,$3,'administrator',$4,false,$5,now()+make_interval(mins=>$6),$7) returning public_id,starts_at,ends_at`, userID, request.Actions, request.Mode,
		strings.TrimSpace(request.Reason), request.AppealAllowed, minutes, currentClaims(r).Subject).Scan(&publicID, &startsAt, &endsAt)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create restriction")
		return
	}
	s.writeAppLog(r.Context(), "admin_operation", "warn", "create_anti_abuse_restriction", publicID, currentClaims(r).Subject, r, http.StatusCreated, 0, request)
	writeJSON(w, http.StatusCreated, map[string]any{"id": publicID, "startsAt": startsAt, "endsAt": endsAt, "actions": request.Actions, "mode": request.Mode, "userId": request.UserID})
}

func (s *Server) adminLiftAntiAbuseRestriction(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Reason string `json:"reason"`
	}
	if decodeJSON(r, &request) != nil || len(strings.TrimSpace(request.Reason)) < 3 {
		writeError(w, http.StatusBadRequest, "a lift reason is required")
		return
	}
	result, err := s.db.Exec(r.Context(), `update anti_abuse_restrictions set lifted_at=now(),lifted_by=$2,lift_reason=$3
		where public_id=$1 and `+activeRestrictionSQL,
		strings.ToLower(r.PathValue("id")), currentClaims(r).Subject, strings.TrimSpace(request.Reason))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to lift anti-abuse restriction")
		return
	}
	if result.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "active restriction was not found")
		return
	}
	s.writeAppLog(r.Context(), "admin_operation", "warn", "lift_anti_abuse_restriction", r.PathValue("id"), currentClaims(r).Subject, r, http.StatusOK, 0, request)
	writeJSON(w, http.StatusOK, map[string]bool{"lifted": true})
}

type antiAbuseBotRuleRequest struct {
	Kind    string `json:"kind"`
	Label   string `json:"label"`
	Matcher string `json:"matcher"`
	Token   string `json:"token"`
}

func (s *Server) adminAntiAbuseBotRules(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		items, err := s.querySimpleRows(r, `select public_id,kind,label,matcher,read_only,enabled,expires_at,created_at,updated_at from anti_abuse_bot_rules order by updated_at desc`)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to load anti-abuse bot rules")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items})
		return
	}
	var request antiAbuseBotRuleRequest
	if decodeJSON(r, &request) != nil || !antiAbuseBotRuleKindAllowed(request.Kind) || len(strings.TrimSpace(request.Label)) < 2 || len(request.Matcher) > 255 {
		writeError(w, http.StatusBadRequest, "invalid bot rule")
		return
	}
	if (request.Kind == "allowed_bot" || request.Kind == "monitoring_bot") && len(request.Token) < 16 {
		writeError(w, http.StatusBadRequest, "allowed bot tokens must contain at least 16 characters")
		return
	}
	if (request.Kind == "ip_allow" || request.Kind == "ip_block") && !validIPMatcher(request.Matcher) {
		writeError(w, http.StatusBadRequest, "invalid bot IP matcher")
		return
	}
	var publicID string
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, 500, "cannot start bot rule creation")
		return
	}
	defer tx.Rollback(r.Context())
	if _, allowed := requireCurrentWritePermission(w, r, tx, "security.anti-abuse.write"); !allowed {
		return
	}
	err = tx.QueryRow(r.Context(), `insert into anti_abuse_bot_rules(kind,label,matcher,secret_hash,read_only,created_by)
		values($1,$2,$3,$4,true,$5) returning public_id`, request.Kind, strings.TrimSpace(request.Label), strings.TrimSpace(request.Matcher),
		hashSecret(request.Token), currentClaims(r).Subject).Scan(&publicID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create bot rule")
		return
	}
	if err = recordAdminOperation(r, tx, "create_anti_abuse_bot_rule", publicID, http.StatusCreated, map[string]any{"kind": request.Kind, "label": strings.TrimSpace(request.Label)}); err != nil || tx.Commit(r.Context()) != nil {
		writeError(w, 500, "failed to audit bot rule")
		return
	}
	s.antiAbuse.InvalidateBotRules(r.Context())
	writeJSON(w, http.StatusCreated, map[string]string{"id": publicID})
}

func (s *Server) adminDeleteAntiAbuseBotRule(w http.ResponseWriter, r *http.Request) {
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, 500, "cannot start bot rule removal")
		return
	}
	defer tx.Rollback(r.Context())
	id := strings.ToLower(r.PathValue("id"))
	var kind, label string
	if _, allowed := requireCurrentWritePermission(w, r, tx, "security.anti-abuse.write"); !allowed {
		return
	}
	err = tx.QueryRow(r.Context(), `delete from anti_abuse_bot_rules where public_id=$1 returning kind,label`, id).Scan(&kind, &label)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 404, "bot rule was not found")
		return
	}
	if err != nil || recordAdminOperation(r, tx, "delete_anti_abuse_bot_rule", id, http.StatusOK, map[string]any{"kind": kind, "label": label}) != nil || tx.Commit(r.Context()) != nil {
		writeError(w, 500, "failed to delete bot rule")
		return
	}
	s.antiAbuse.InvalidateBotRules(r.Context())
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func antiAbuseRestrictionModeAllowed(value string) bool {
	_, ok := restrictionModes[value]
	return ok
}
func compactAntiAbuseActions(values []string) []string {
	seen := map[string]bool{}
	result := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" && !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	return result
}
func antiAbuseActionAllowed(value string) bool {
	return slices.Contains(restrictionActions, value)
}
func antiAbuseBotRuleKindAllowed(value string) bool {
	return stringSet("allowed_bot", "monitoring_bot", "blocked_bot", "ip_allow", "ip_block")[value]
}
func validIPMatcher(value string) bool {
	if net.ParseIP(strings.TrimSpace(value)) != nil {
		return true
	}
	_, _, err := net.ParseCIDR(strings.TrimSpace(value))
	return err == nil
}
func hashSecret(value string) string {
	if value == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}
func redactHash(value string) string {
	if len(value) <= 12 {
		return value
	}
	return value[:12] + "…"
}

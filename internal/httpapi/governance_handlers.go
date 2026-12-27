package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const reportReasonVersion = 1

const minimumTemporaryBanDuration = time.Minute

const (
	reportTargetActorSubmitter = "submitter"
	reportTargetActorAuthor    = "author"
	reportTargetActorOwner     = "owner"
	reportTargetActorSubject   = "subject"
)

type reportTargetActor struct {
	ID   *int64
	Role string
}

func identifiedReportTargetActor(id int64, role string) reportTargetActor {
	return reportTargetActor{ID: &id, Role: role}
}

func logGovernanceReadFailure(stage, identity string, err error) {
	slog.Error("governance read failed",
		"module", "governance",
		"stage", stage,
		"identity", identity,
		"error", err,
	)
}

var reportTargetReasons = map[string][]string{
	"mod":           {"copyright_theft", "impersonation", "malware", "misleading_content", "false_version_loader", "broken_download", "false_license", "duplicate_spam", "advertising"},
	"modpack":       {"copyright_theft", "impersonation", "malware", "misleading_content", "false_version_loader", "broken_download", "false_license", "duplicate_spam", "advertising"},
	"plugin":        {"copyright_theft", "impersonation", "malware", "misleading_content", "false_version_loader", "broken_download", "false_license", "duplicate_spam", "advertising"},
	"map":           {"copyright_theft", "misleading_content", "broken_content", "dangerous_commands", "false_minecraft_version", "prohibited_media", "broken_download"},
	"shader":        {"copyright_theft", "impersonation", "misleading_media", "prohibited_media", "malware", "false_minecraft_version", "missing_dependencies"},
	"resource_pack": {"copyright_theft", "impersonation", "misleading_media", "prohibited_media", "malware", "false_minecraft_version", "missing_dependencies"},
	"datapack":      {"copyright_theft", "dangerous_commands", "undisclosed_destructive_behavior", "misleading_content", "false_minecraft_version", "impersonation", "malware"},
	"addon":         {"copyright_theft", "impersonation", "incompatible_parent", "false_dependencies", "misleading_content", "malware"},
	"discussion":    {"spam", "duplicate", "off_topic", "harassment", "misinformation", "privacy", "advertising", "malicious_link"},
	"bug":           {"fabricated_bug", "duplicate", "off_topic", "missing_information_spam", "privacy", "dangerous_exploit", "harassment", "malicious_link"},
	"news":          {"fake_news", "misleading_title", "out_of_context", "missing_source", "copyright_theft", "disguised_advertising", "known_falsehood", "privacy"},
	"tutorial":      {"copyright_theft", "incorrect_steps", "unsafe_without_warning", "obsolete", "dangerous_commands", "disguised_advertising", "misleading_content"},
	"skin":          {"prohibited_media", "extremist_symbol", "copyright_theft", "impersonation", "misleading_media", "malware"},
	"blueprint":     {"copyright_theft", "broken_content", "false_dependencies", "misleading_content", "dangerous_commands", "prohibited_media"},
	"server":        {"commercial_as_public", "server_impersonation", "false_identity", "fake_online_count", "false_advertising", "payment_fraud", "malware", "credential_phishing", "closed_server", "undisclosed_charges", "illegal_operation"},
	"user":          {"avatar_violation", "username_violation", "profile_violation", "impersonation", "advertising_account", "fraud_account", "mass_alt_account", "harassment", "malicious_link"},
	"comment":       {"comment_spam", "spam", "harassment", "misinformation", "off_topic", "privacy", "malicious_link", "impersonation", "prohibited_content"},
}

func supportedReportTarget(target string) bool { _, ok := reportTargetReasons[target]; return ok }

func reportReasons(w http.ResponseWriter, r *http.Request) {
	target := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("targetType")))
	reasons, ok := reportTargetReasons[target]
	if !ok {
		writeError(w, http.StatusBadRequest, "举报目标类型不正确")
		return
	}
	items := make([]map[string]any, 0, len(reasons)+1)
	for _, code := range append(append([]string(nil), reasons...), "other") {
		items = append(items, map[string]any{"code": code, "i18nKey": "reports.reasons." + code, "requiresCustomText": code == "other"})
	}
	writeJSON(w, http.StatusOK, map[string]any{"targetType": target, "version": reportReasonVersion, "items": items})
}

type createUnifiedReportRequest struct {
	TargetType   string   `json:"targetType"`
	TargetID     string   `json:"targetId"`
	ReasonCode   string   `json:"reasonCode"`
	CustomReason string   `json:"customReason"`
	Detail       string   `json:"detail"`
	EvidenceIDs  []string `json:"evidenceIds"`
}

func (s *Server) createUnifiedReport(w http.ResponseWriter, r *http.Request) {
	claims := currentClaims(r)
	if !claimsAllow(claims, "report.create") {
		writeError(w, http.StatusForbidden, "无权提交举报")
		return
	}
	var request createUnifiedReportRequest
	if decodeJSON(r, &request) != nil {
		writeError(w, http.StatusBadRequest, "举报请求格式不正确")
		return
	}
	request.TargetType = strings.ToLower(strings.TrimSpace(request.TargetType))
	request.TargetID = strings.ToLower(strings.TrimSpace(request.TargetID))
	request.ReasonCode = strings.ToLower(strings.TrimSpace(request.ReasonCode))
	request.CustomReason = strings.TrimSpace(request.CustomReason)
	request.Detail = strings.TrimSpace(request.Detail)
	if !supportedReportTarget(request.TargetType) || !validCatalogPublicID(request.TargetID) ||
		!validReportReason(request.TargetType, request.ReasonCode) || len(request.EvidenceIDs) > 5 ||
		(request.ReasonCode == "other" && request.CustomReason == "") || utf8.RuneCountInString(request.CustomReason) > 500 || utf8.RuneCountInString(request.Detail) > 4000 {
		writeError(w, http.StatusBadRequest, "举报内容不正确")
		return
	}
	s.submitUnifiedReport(w, r, request)
}

func (s *Server) createReportEvidenceUpload(w http.ResponseWriter, r *http.Request) {
	if !claimsAllow(currentClaims(r), "report.create") {
		writeError(w, http.StatusForbidden, "无权上传举报附件")
		return
	}
	s.createOSSDirectUploadWithScope(w, r, ossReportEvidenceScope)
}

func (s *Server) completeReportEvidenceUpload(w http.ResponseWriter, r *http.Request) {
	if !claimsAllow(currentClaims(r), "report.create") {
		writeError(w, http.StatusForbidden, "无权上传举报附件")
		return
	}
	s.completeOSSDirectUploadWithScope(w, r, ossReportEvidenceScope)
}

func (s *Server) reportEvidenceAccess(w http.ResponseWriter, r *http.Request) {
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("id")))
	claims := currentClaims(r)
	var objectKey, status, scanStatus string
	var uploaderID int64
	var reporterID *int64
	err := s.db.QueryRow(r.Context(), `select evidence.object_key,evidence.status,evidence.scan_status,evidence.uploader_id,report.reporter_id
		from report_evidence evidence left join reports report on report.id=evidence.report_id where evidence.public_id=$1`, publicID).
		Scan(&objectKey, &status, &scanStatus, &uploaderID, &reporterID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "举报附件不存在或尚不可用")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取举报附件失败")
		return
	}
	if status == "deleted" || scanStatus != "clean" {
		writeError(w, http.StatusNotFound, "举报附件不存在或尚不可用")
		return
	}
	isOwner := uploaderID == claims.Subject || reporterID != nil && *reporterID == claims.Subject
	if !isOwner && !claimsAllow(claims, "report.evidence.view") {
		writeError(w, http.StatusForbidden, "无权查看举报附件")
		return
	}
	s.presignOSSFileWithRequest(w, r, ossPresignRequest{ObjectKey: objectKey, ExpiresMinutes: 10}, func(ctx context.Context, tx pgx.Tx) error {
		actor, e := resolveCurrentWriteActorTx(ctx, tx, claims)
		if e != nil {
			return e
		}
		var ok bool
		return tx.QueryRow(ctx, `select true from report_evidence ev where ev.public_id=$1 and ev.object_key=$2 and ev.scan_status='clean' and ev.status in ('temporary','bound')
 and (ev.uploader_id=$3 or $4 or exists(select from reports where id=ev.report_id and reporter_id=$3)) for share`, publicID, objectKey, actor.Subject, claimsAllow(actor, "report.evidence.view")).Scan(&ok)
	})
}

// submitUnifiedReport is the single persistence path for the current report endpoint.
func (s *Server) submitUnifiedReport(w http.ResponseWriter, r *http.Request, request createUnifiedReportRequest) {
	claims := currentClaims(r)
	tx, err := s.db.BeginTx(r.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		writeError(w, 500, "创建举报事务失败")
		return
	}
	defer tx.Rollback(r.Context())
	snapshot, targetActor, err := s.reportTargetSnapshot(r.Context(), tx, request.TargetType, request.TargetID, claims)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "举报目标不存在或不可见")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取举报目标失败")
		return
	}
	snapshotRaw, _ := json.Marshal(snapshot)
	digest := sha256.Sum256(snapshotRaw)
	var reportID int64
	var publicID string
	err = tx.QueryRow(r.Context(), `insert into reports(target_type,target_public_id,target_actor_id,target_actor_role,reporter_id,reason_code,reason_version,reason_text_snapshot,custom_reason,detail)
		values($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) returning id,public_id`, request.TargetType, request.TargetID, targetActor.ID, targetActor.Role, claims.Subject,
		request.ReasonCode, reportReasonVersion, "reports.reasons."+request.ReasonCode, request.CustomReason, request.Detail).Scan(&reportID, &publicID)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "uq_reports_open_reporter_target") {
			writeError(w, http.StatusConflict, "你已经提交过该目标的待处理举报")
			return
		}
		writeError(w, 500, "保存举报失败")
		return
	}
	if _, err = tx.Exec(r.Context(), `insert into report_snapshots(report_id,schema_version,payload,content_sha256) values($1,1,$2,$3)`, reportID, snapshotRaw, hex.EncodeToString(digest[:])); err != nil {
		writeError(w, 500, "保存举报快照失败")
		return
	}
	if len(request.EvidenceIDs) > 0 {
		tag, bindErr := tx.Exec(r.Context(), `update report_evidence set report_id=$1,status='bound',cleanup_after='infinity'
			where public_id=any($2) and uploader_id=$3 and report_id is null and status='temporary' and scan_status in ('pending','clean')`, reportID, request.EvidenceIDs, claims.Subject)
		if bindErr != nil {
			writeError(w, http.StatusInternalServerError, "绑定举报附件失败")
			return
		}
		if tag.RowsAffected() != int64(len(request.EvidenceIDs)) {
			writeError(w, http.StatusBadRequest, "举报附件无效或尚未通过安全检查")
			return
		}
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, 500, "提交举报失败")
		return
	}
	s.writeAppLog(context.Background(), "user_interaction", "info", "report.create", publicID, claims.Subject, r, http.StatusCreated, 0, map[string]any{"targetType": request.TargetType})
	writeJSON(w, http.StatusCreated, map[string]any{"id": publicID, "status": "pending"})
}

func validReportReason(target, reason string) bool {
	if reason == "other" {
		return true
	}
	for _, candidate := range reportTargetReasons[target] {
		if candidate == reason {
			return true
		}
	}
	return false
}

func (s *Server) ownReports(w http.ResponseWriter, r *http.Request) {
	claims := currentClaims(r)
	request, err := parseOwnReportPageRequest(r.URL.Query(), claims.Subject)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	page, err := s.queryOwnReportPage(r.Context(), claims.Subject, request)
	if err != nil {
		logGovernanceReadFailure("own_reports", request.Scope, err)
		writeError(w, http.StatusInternalServerError, "读取举报失败")
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) adminReports(w http.ResponseWriter, r *http.Request) {
	request, err := parseAdminReportPageRequest(r.URL.Query(), currentClaims(r).Subject)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	page, err := s.queryAdminReportPage(r.Context(), request)
	if err != nil {
		logGovernanceReadFailure("admin_reports", request.Scope, err)
		writeError(w, http.StatusInternalServerError, "读取举报队列失败")
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) adminReportDetail(w http.ResponseWriter, r *http.Request) {
	id := strings.ToLower(strings.TrimSpace(r.PathValue("id")))
	var result map[string]any
	var raw []byte
	var tt, tid, reason, custom, detail, status, reporterID, reporterName string
	var targetActorID, targetActorName, claimedByID, claimedByName *string
	var targetActorRole string
	var claimedByCurrentUser bool
	var version int
	var lockVersion int64
	var created time.Time
	tx, err := s.db.BeginTx(r.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		writeError(w, 500, "读取举报失败")
		return
	}
	defer tx.Rollback(r.Context())
	snapshotAllowed := claimsAllow(currentClaims(r), "report.snapshot.view")
	err = tx.QueryRow(r.Context(), `select report.target_type,report.target_public_id,report.reason_code,report.reason_version,report.custom_reason,report.detail,report.status,
		reporter.public_id,reporter.username,target_actor.public_id,target_actor.username,report.target_actor_role,
		claimant.public_id,claimant.username,coalesce(report.claimed_by=$2,false),report.created_at,case when $3 then snapshot.payload end,report.lock_version
		from reports report join users reporter on reporter.id=report.reporter_id left join users target_actor on target_actor.id=report.target_actor_id
		left join users claimant on claimant.id=report.claimed_by
		left join report_snapshots snapshot on $3 and snapshot.report_id=report.id where report.public_id=$1`, id, currentClaims(r).Subject, snapshotAllowed).
		Scan(&tt, &tid, &reason, &version, &custom, &detail, &status, &reporterID, &reporterName, &targetActorID, &targetActorName, &targetActorRole,
			&claimedByID, &claimedByName, &claimedByCurrentUser, &created, &raw, &lockVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 404, "举报不存在")
		return
	}
	if err != nil {
		logGovernanceReadFailure("admin_report_detail", id, err)
		writeError(w, 500, "读取举报失败")
		return
	}
	if claimsAllow(currentClaims(r), "report.snapshot.view") {
		result, err = decodeReportSnapshot(raw)
		if err != nil {
			logGovernanceReadFailure("admin_report_snapshot", id, err)
			writeError(w, http.StatusInternalServerError, "读取举报快照失败")
			return
		}
	}
	history, err := readReportHistory(r, tx, id)
	if errors.Is(err, errHistoryCursor) {
		writeError(w, 400, "invalid history cursor")
		return
	}
	if err != nil {
		logGovernanceReadFailure("admin_report_history", id, err)
		writeError(w, 500, "读取举报历史失败")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, 500, "读取举报失败")
		return
	}
	writeJSON(w, 200, map[string]any{"id": id, "targetType": tt, "targetId": tid, "reasonCode": reason, "reasonVersion": version,
		"customReason": custom, "detail": detail, "status": status, "reporterId": reporterID, "reporterName": reporterName,
		"targetActorId": targetActorID, "targetActorName": targetActorName, "targetActorRole": targetActorRole, "createdAt": created, "snapshot": result,
		"claimedById": claimedByID, "claimedByName": claimedByName, "claimedByCurrentUser": claimedByCurrentUser,
		"canTakeover": claimsAllow(currentClaims(r), "report.action.takeover"),
		"lockVersion": lockVersion, "evidence": history.evidence, "reviews": history.reviews, "actions": history.actions, "relatedReports": history.related, "relatedIncluded": history.relatedIncluded, "relatedNextCursor": history.relatedNext, "relatedHasMore": history.relatedNext != "", "history": history.timeline, "historyNextCursor": history.next})
}

func decodeReportSnapshot(raw []byte) (map[string]any, error) {
	return decodeStoredJSONObject(raw, "report snapshot")
}

func requireGovernancePermissions(w http.ResponseWriter, r *http.Request, tx pgx.Tx, codes ...string) bool {
	current, ok := requireCurrentWriteActor(w, r, tx)
	if !ok {
		return false
	}
	for _, code := range codes {
		if !claimsAllow(current, code) {
			writeError(w, http.StatusForbidden, "无权执行该治理操作")
			return false
		}
	}
	return true
}

func writeReportConflict(w http.ResponseWriter, r *http.Request, tx pgx.Tx, intent any, key string) {
	var status string
	var name, id *string
	var version int64
	var matched bool
	err := tx.QueryRow(r.Context(), `select r.status,r.lock_version,u.public_id,u.username,
 exists(select from report_reviews v where v.report_id=r.id and v.reviewer_id=$2 and v.idempotency_key=$3 and v.intent_digest=$4)
 from reports r left join users u on u.id=r.claimed_by where r.public_id=$1`, r.PathValue("id"), currentClaims(r).Subject, key, reportIntentDigest(intent)).Scan(&status, &version, &id, &name, &matched)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 404, "举报不存在")
		return
	}
	if err != nil {
		writeError(w, 500, "读取举报版本失败")
		return
	}
	writeAPIError(w, 409, "REPORT_CHANGED", "举报状态或责任人已改变", 0, map[string]any{"status": status, "lockVersion": version, "claimedById": id, "claimedByName": name, "alreadyProcessed": matched})
}

func reportIntentDigest(v any) string { raw, _ := json.Marshal(v); return proofDigest(string(raw)) }

func (s *Server) claimReport(w http.ResponseWriter, r *http.Request) {
	var request struct {
		ExpectedVersion int64 `json:"expectedVersion"`
	}
	if decodeJSON(r, &request) != nil || request.ExpectedVersion < 1 {
		writeError(w, 400, "expectedVersion required")
		return
	}
	claims := currentClaims(r)
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "创建领取事务失败")
		return
	}
	defer tx.Rollback(r.Context())
	var reportID int64
	err = tx.QueryRow(r.Context(), `update reports set status='in_review',claimed_by=$2,claimed_at=now(),updated_at=now(),lock_version=lock_version+1
		where public_id=$1 and status='pending' and lock_version=$3 returning id`, r.PathValue("id"), claims.Subject, request.ExpectedVersion).Scan(&reportID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeReportConflict(w, r, tx, nil, "")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "领取举报失败")
		return
	}
	if !requireGovernancePermissions(w, r, tx, "report.review") {
		return
	}
	if _, err = tx.Exec(r.Context(), `insert into report_assignment_events(report_id,action,actor_id,assignee_id)
		values($1,'claim',$2,$2)`, reportID, claims.Subject); err != nil {
		writeError(w, http.StatusInternalServerError, "记录举报领取失败")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist report activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "提交举报领取失败")
		return
	}
	writeJSON(w, 200, map[string]any{"status": "in_review", "lockVersion": request.ExpectedVersion + 1})
}

func (s *Server) takeoverReport(w http.ResponseWriter, r *http.Request) {
	claims := currentClaims(r)
	var request struct {
		ExpectedVersion int64  `json:"expectedVersion"`
		Reason          string `json:"reason"`
	}
	if decodeJSON(r, &request) != nil || request.ExpectedVersion < 1 {
		writeError(w, http.StatusBadRequest, "接管请求格式不正确")
		return
	}
	request.Reason = strings.TrimSpace(request.Reason)
	if request.Reason == "" || utf8.RuneCountInString(request.Reason) > 1000 {
		writeError(w, http.StatusBadRequest, "接管原因不能为空且不能超过 1000 个字符")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "创建接管事务失败")
		return
	}
	defer tx.Rollback(r.Context())
	var reportID int64
	var previousAssigneeID *int64
	err = tx.QueryRow(r.Context(), `select id,claimed_by from reports where public_id=$1 and status='in_review' and lock_version=$2 for update`, r.PathValue("id"), request.ExpectedVersion).
		Scan(&reportID, &previousAssigneeID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeReportConflict(w, r, tx, nil, "")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取举报责任人失败")
		return
	}
	if !requireGovernancePermissions(w, r, tx, "report.action.takeover") {
		return
	}
	if previousAssigneeID != nil && *previousAssigneeID == claims.Subject {
		writeError(w, http.StatusConflict, "你已经是该举报的处理人")
		return
	}
	if _, err = tx.Exec(r.Context(), `update reports set claimed_by=$2,claimed_at=now(),updated_at=now(),lock_version=lock_version+1 where id=$1`, reportID, claims.Subject); err != nil {
		writeError(w, http.StatusInternalServerError, "接管举报失败")
		return
	}
	if _, err = tx.Exec(r.Context(), `insert into report_assignment_events(report_id,action,actor_id,previous_assignee_id,assignee_id,reason)
		values($1,'takeover',$2,$3,$2,$4)`, reportID, claims.Subject, previousAssigneeID, request.Reason); err != nil {
		writeError(w, http.StatusInternalServerError, "记录举报接管失败")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist report activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "提交举报接管失败")
		return
	}
	s.writeAppLog(context.Background(), "admin_operation", "warn", "report.takeover", r.PathValue("id"), claims.Subject, r, http.StatusOK, 0,
		map[string]any{"previousAssigneeId": previousAssigneeID, "reason": request.Reason})
	writeJSON(w, http.StatusOK, map[string]any{"status": "in_review", "lockVersion": request.ExpectedVersion + 1})
}

type resolveUnifiedReportRequest struct {
	ExpectedVersion      int64      `json:"expectedVersion"`
	Conclusion           string     `json:"conclusion"`
	Note                 string     `json:"note"`
	DeleteTarget         bool       `json:"deleteTarget"`
	BanUserID            string     `json:"banUserId"`
	BanReasonCode        string     `json:"banReasonCode"`
	BanCustomReason      string     `json:"banCustomReason"`
	BanEndsAt            *time.Time `json:"banEndsAt"`
	PublicRecordMarkdown string     `json:"publicRecordMarkdown"`
	IdempotencyKey       string     `json:"idempotencyKey"`
}

func validateReportResolutionActions(request resolveUnifiedReportRequest) error {
	if request.Conclusion == "invalid" && (request.DeleteTarget || request.BanUserID != "") {
		return errors.New("举报不成立时不能执行隐藏或封禁处置")
	}
	return nil
}

func (s *Server) resolveUnifiedReport(w http.ResponseWriter, r *http.Request) {
	var request resolveUnifiedReportRequest
	if decodeJSON(r, &request) != nil {
		writeError(w, 400, "处理请求格式不正确")
		return
	}
	request.Conclusion = strings.TrimSpace(request.Conclusion)
	key, validKey := requiredRequestKey(w, r, request.IdempotencyKey)
	if !validKey {
		return
	}
	request.IdempotencyKey = key
	if request.Conclusion != "valid" && request.Conclusion != "invalid" {
		writeError(w, 400, "处理结论不正确")
		return
	}
	if err := validateReportResolutionActions(request); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if request.BanUserID != "" {
		if err := validateTemporaryBanEnd(request.BanEndsAt, time.Now()); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if request.ExpectedVersion < 1 {
		writeError(w, 400, "expectedVersion required")
		return
	}
	claims := currentClaims(r)
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, 500, "创建审核事务失败")
		return
	}
	defer tx.Rollback(r.Context())
	var reportID, reporterID int64
	var targetType, targetID string
	var targetActor reportTargetActor
	err = tx.QueryRow(r.Context(), `select id,target_type,target_public_id,reporter_id,target_actor_id,target_actor_role from reports
		where public_id=$1 and status='in_review' and claimed_by=$2 and lock_version=$3 for update`, r.PathValue("id"), claims.Subject, request.ExpectedVersion).
		Scan(&reportID, &targetType, &targetID, &reporterID, &targetActor.ID, &targetActor.Role)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 500, "读取举报失败")
		return
	}
	required := []string{"report.review"}
	if request.DeleteTarget {
		required = append(required, "report.action.delete")
	}
	if request.BanUserID != "" {
		required = append(required, "report.action.ban")
	}
	if errors.Is(err, pgx.ErrNoRows) {
		if requireGovernancePermissions(w, r, tx, required...) {
			writeReportConflict(w, r, tx, request, key)
		}
		return
	}
	var banTarget banSubject
	var targetErr error
	if request.BanUserID != "" {
		banTarget, targetErr = lockBanSubjectTx(r.Context(), tx, request.BanUserID, claims.Subject)
		if targetErr != nil && !errors.Is(targetErr, errBanSubjectMissing) {
			writeGovernanceActionError(w, targetErr)
			return
		}
	}
	if !requireGovernancePermissions(w, r, tx, required...) {
		return
	}
	if targetErr != nil {
		writeGovernanceActionError(w, targetErr)
		return
	}
	moderationRecipients, ok := s.applyReportDecision(w, r, tx, request, reportID, targetType, targetID, targetActor, required)
	if !ok {
		return
	}
	var bannedUserID int64
	if request.BanUserID != "" {
		var banPublicID string
		if bannedUserID, banPublicID, err = createBanTx(r.Context(), tx, banTarget, claims.Subject, reportID, request.BanReasonCode, request.BanCustomReason, request.PublicRecordMarkdown, "", request.BanEndsAt); err != nil {
			writeGovernanceActionError(w, err)
			return
		}
		if err = enqueueTemplatedNotificationTx(r.Context(), tx, "ban.created", bannedUserID, 0, "account_banned", nil,
			map[string]any{"banId": banPublicID, "url": "/site-affairs/blackroom/" + banPublicID}, r.Header.Get("X-Request-ID")); err != nil {
			writeError(w, http.StatusInternalServerError, "创建封禁通知失败")
			return
		}
	}
	state, ok := finishReportDecision(w, r, tx, request, reportID, reporterID, targetType, targetID, moderationRecipients)
	if !ok {
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist report activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, 500, "提交举报审核失败")
		return
	}
	s.writeAppLog(context.Background(), "admin_operation", "warn", "report.resolve", r.PathValue("id"), claims.Subject, r, 200, 0, map[string]any{"conclusion": request.Conclusion, "deleteTarget": request.DeleteTarget, "ban": request.BanUserID != ""})
	if bannedUserID > 0 {
		if !s.requireSecurityVersionRefresh(w, r, "resolve_report_with_ban", bannedUserID,
			s.refreshAuthVersionForIdentity(r.Context(), bannedUserID, request.BanUserID),
			s.refreshPermissionVersion(r.Context(), bannedUserID)) {
			return
		}
	}
	writeJSON(w, 200, map[string]any{"status": state, "lockVersion": request.ExpectedVersion + 1})
}

func (s *Server) reopenUnifiedReport(w http.ResponseWriter, r *http.Request) {
	var request struct {
		ExpectedVersion int64  `json:"expectedVersion"`
		Reason          string `json:"reason"`
		IdempotencyKey  string `json:"idempotencyKey"`
	}
	if decodeJSON(r, &request) != nil || strings.TrimSpace(request.Reason) == "" {
		writeError(w, http.StatusBadRequest, "重新打开原因不能为空")
		return
	}
	key, validKey := requiredRequestKey(w, r, request.IdempotencyKey)
	if !validKey {
		return
	}
	request.IdempotencyKey = key
	if request.ExpectedVersion < 1 {
		writeError(w, 400, "expectedVersion required")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "创建举报事务失败")
		return
	}
	defer tx.Rollback(r.Context())
	var reportID int64
	err = tx.QueryRow(r.Context(), `update reports set status='pending',claimed_by=null,claimed_at=null,resolved_at=null,updated_at=now(),lock_version=lock_version+1
		where public_id=$1 and status in ('resolved_valid','resolved_invalid','cancelled') and lock_version=$2 returning id`, r.PathValue("id"), request.ExpectedVersion).Scan(&reportID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeReportConflict(w, r, tx, request, key)
		return
	}
	var conflict *pgconn.PgError
	if errors.As(err, &conflict) && conflict.Code == "23505" && conflict.ConstraintName == "uq_reports_open_reporter_target" {
		writeError(w, http.StatusConflict, "同一目标已有待处理举报，无法重新打开")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "重新打开举报失败")
		return
	}
	if !requireGovernancePermissions(w, r, tx, "report.action.reopen") {
		return
	}
	reviewTag, err := tx.Exec(r.Context(), `insert into report_reviews(report_id,reviewer_id,conclusion,note,idempotency_key,intent_digest)
		values($1,$2,'reopened',$3,$4,$5) on conflict(report_id,idempotency_key) do nothing`, reportID, currentClaims(r).Subject, strings.TrimSpace(request.Reason), strings.TrimSpace(request.IdempotencyKey), reportIntentDigest(request))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "记录重新打开操作失败")
		return
	}
	if reviewTag.RowsAffected() != 1 {
		writeError(w, http.StatusConflict, "该幂等键已用于此前的审核操作")
		return
	}
	// Only cancel deletion that has not yet been claimed. Evidence already
	// deleted from OSS remains metadata-only and cannot be reconstructed.
	if _, err = tx.Exec(r.Context(), `update report_evidence set status='bound',cleanup_after='infinity'
		where report_id=$1 and status='pending_delete' and not scan_retired`, reportID); err != nil {
		writeError(w, http.StatusInternalServerError, "取消附件清理失败")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist report activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "提交举报状态失败")
		return
	}
	s.writeAppLog(context.Background(), "admin_operation", "warn", "report.reopen", r.PathValue("id"), currentClaims(r).Subject, r, http.StatusOK, 0, map[string]string{"reason": strings.TrimSpace(request.Reason)})
	writeJSON(w, http.StatusOK, map[string]any{"status": "pending", "lockVersion": request.ExpectedVersion + 1})
}

var errTargetAlreadyHidden = errors.New("举报目标不存在、已经隐藏或状态已变化")
var errBanReasonInactive = errors.New("封禁理由已停用或不存在")

const errBanSubjectMissing governanceActionInputError = "封禁用户不存在"

type governanceActionInputError string

func (e governanceActionInputError) Error() string { return string(e) }

func writeGovernanceActionError(w http.ResponseWriter, err error) {
	if errors.Is(err, errTargetAlreadyHidden) {
		writeAPIError(w, 409, "MODERATION_TARGET_CHANGED", err.Error(), 0, nil)
		return
	}
	if errors.Is(err, errBanReasonInactive) {
		writeAPIError(w, 409, "BAN_REASON_INACTIVE", err.Error(), 0, nil)
		return
	}
	var invalid governanceActionInputError
	if errors.As(err, &invalid) {
		writeError(w, http.StatusBadRequest, invalid.Error())
		return
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		slog.Error("governance action failed", "sqlstate", pgErr.Code)
	} else {
		slog.Error("governance action failed", "error_class", fmt.Sprintf("%T", err))
	}
	writeError(w, http.StatusInternalServerError, "治理操作未能保存，请稍后重试")
}

func (s *Server) moderationHideTarget(ctx context.Context, tx pgx.Tx, targetType, publicID string) error {
	switch targetType {
	case "comment":
		return expectModerationUpdate(tx.Exec(ctx, `update comments set status='hidden',updated_at=now() where public_id=$1 and status not in ('deleted','spam','hidden')`, publicID))
	case "user":
		return governanceActionInputError("用户主页不能作为内容删除；请使用封禁动作")
	case "mod":
		if err := expectModerationUpdate(tx.Exec(ctx, `update mods set review_status='rejected',updated_at=now() where project_code=$1 and review_status<>'rejected'`, publicID)); err != nil {
			return err
		}
		return bumpCatalogDatasetVersionTx(ctx, tx)
	case "modpack":
		return expectModerationUpdate(tx.Exec(ctx, `update modpacks set review_status='rejected',updated_at=now() where public_id=$1 and review_status<>'rejected'`, publicID))
	case "plugin", "map", "shader", "resource_pack", "datapack", "addon":
		routeType := targetType
		if routeType == "shader" {
			routeType = "shader_pack"
		}
		return expectModerationUpdate(tx.Exec(ctx, `update simple_projects set review_status='rejected',updated_at=now() where public_id=$1 and project_type=$2 and review_status<>'rejected'`, publicID, routeType))
	case "discussion", "bug", "news", "tutorial":
		kind := targetType
		if kind == "bug" {
			kind = "issue"
		}
		var postID int64
		err := tx.QueryRow(ctx, `update community_posts set status='deleted',updated_at=now() where public_id=$1 and kind=$2 and status='active' returning id`, publicID, kind).Scan(&postID)
		if errors.Is(err, pgx.ErrNoRows) {
			return errTargetAlreadyHidden
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `select register_deleted_bounty_refund($1)`, postID)
		return err
	case "skin":
		var assetID int64
		var blobHash string
		if err := tx.QueryRow(ctx, `select id,blob_hash from skin_assets
			where public_id=$1 and status='active' for update`, publicID).Scan(&assetID, &blobHash); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errTargetAlreadyHidden
			}
			return err
		}
		return s.softDeleteSkinAssetTx(ctx, tx, assetID, blobHash, "moderated_skin_asset_deleted")
	case "blueprint":
		return expectModerationUpdate(tx.Exec(ctx, `update blueprints set status='deleted',updated_at=now() where public_id=$1 and status<>'deleted'`, publicID))
	case "server":
		return expectModerationUpdate(tx.Exec(ctx, `update minecraft_servers set review_status='rejected',updated_at=now() where public_id=$1 and review_status<>'rejected'`, publicID))
	}
	return governanceActionInputError("不支持处置该举报目标")
}

func expectModerationUpdate(tag pgconn.CommandTag, err error) error {
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errTargetAlreadyHidden
	}
	return nil
}

type createBanRequest struct {
	UserID               string     `json:"userId"`
	ReasonCode           string     `json:"reasonCode"`
	CustomReason         string     `json:"customReason"`
	PublicRecordMarkdown string     `json:"publicRecordMarkdown"`
	InternalNote         string     `json:"internalNote"`
	EndsAt               *time.Time `json:"endsAt"`
}

func (s *Server) adminBanReasons(w http.ResponseWriter, r *http.Request) {
	claims := currentClaims(r)
	if !claimsAllow(claims, "ban.create") && !claimsAllow(claims, "report.action.ban") {
		writeError(w, http.StatusForbidden, "permission denied")
		return
	}
	locale := normalizedSiteAffairsLocale(r.URL.Query().Get("locale"))
	rows, err := s.db.Query(r.Context(), `select code,coalesce(translations->>$1,translations->>'zh-CN',code),sort_order
		from ban_reasons where active order by sort_order,code`, locale)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取常用封禁理由失败")
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var code, label string
		var sortOrder int
		if err = rows.Scan(&code, &label, &sortOrder); err != nil {
			writeError(w, http.StatusInternalServerError, "读取常用封禁理由失败")
			return
		}
		items = append(items, map[string]any{"code": code, "label": label, "sortOrder": sortOrder})
	}
	if err = rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "读取常用封禁理由失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "locale": locale})
}

func (s *Server) adminBans(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		var req createBanRequest
		if decodeJSON(r, &req) != nil {
			writeError(w, 400, "请求格式不正确")
			return
		}
		if err := validateTemporaryBanEnd(req.EndsAt, time.Now()); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		tx, e := s.db.Begin(r.Context())
		if e != nil {
			writeError(w, 500, "创建封禁事务失败")
			return
		}
		defer tx.Rollback(r.Context())
		target, lookupErr := lockBanSubjectTx(r.Context(), tx, req.UserID, currentClaims(r).Subject)
		if lookupErr != nil && !errors.Is(lookupErr, errBanSubjectMissing) {
			writeGovernanceActionError(w, lookupErr)
			return
		}
		if !requireGovernancePermissions(w, r, tx, "ban.create") {
			return
		}
		if lookupErr != nil {
			writeGovernanceActionError(w, lookupErr)
			return
		}
		bannedUserID, banPublicID, createErr := createBanTx(r.Context(), tx, target, currentClaims(r).Subject, 0, req.ReasonCode, req.CustomReason, req.PublicRecordMarkdown, req.InternalNote, req.EndsAt)
		if createErr != nil {
			writeGovernanceActionError(w, createErr)
			return
		}
		if e = enqueueTemplatedNotificationTx(r.Context(), tx, "ban.created", bannedUserID, 0, "account_banned", nil,
			map[string]any{"banId": banPublicID, "url": "/site-affairs/blackroom/" + banPublicID}, r.Header.Get("X-Request-ID")); e != nil {
			writeError(w, http.StatusInternalServerError, "创建封禁通知失败")
			return
		}
		if e = tx.Commit(r.Context()); e != nil {
			writeError(w, 500, "提交封禁失败")
			return
		}
		s.writeAppLog(context.Background(), "admin_operation", "warn", "ban.create", req.UserID, currentClaims(r).Subject, r, 201, 0, map[string]any{"reasonCode": req.ReasonCode, "endsAt": req.EndsAt})
		if !s.requireSecurityVersionRefresh(w, r, "create_ban", bannedUserID,
			s.refreshAuthVersionForIdentity(r.Context(), bannedUserID, req.UserID),
			s.refreshPermissionVersion(r.Context(), bannedUserID)) {
			return
		}
		// createBanTx already validated the duration against the database clock.
		status := "permanent"
		if req.EndsAt != nil {
			status = "temporary"
		}
		writeJSON(w, 201, map[string]any{"created": true, "publicId": banPublicID, "status": status, "endsAt": req.EndsAt, "url": "/site-affairs/blackroom/" + banPublicID})
		return
	}
	request, err := parseAdminBlackroomPageRequest(r.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	page, err := s.queryAdminBlackroomPage(r.Context(), request)
	if err != nil {
		logGovernanceReadFailure("blackroom", request.Scope, err)
		writeError(w, http.StatusInternalServerError, "读取小黑屋失败")
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, page)
}
func (s *Server) publicBlackroom(w http.ResponseWriter, r *http.Request) {
	request, err := parsePublicBlackroomPageRequest(r.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	page, err := s.queryPublicBlackroomPage(r.Context(), request)
	if err != nil {
		logGovernanceReadFailure("blackroom", request.Scope, err)
		writeError(w, http.StatusInternalServerError, "读取小黑屋失败")
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, page)
}
func (s *Server) blackroomDetail(w http.ResponseWriter, r *http.Request) {
	var uid, name, avatar, reason, custom, status, record string
	var starts, asOf time.Time
	var ends, revoked *time.Time
	e := s.db.QueryRow(r.Context(), `select u.public_id,ban.username_snapshot,ban.avatar_snapshot,ban.reason_code,ban.custom_reason,ban.status,ban.public_record_markdown,ban.starts_at,ban.ends_at,ban.revoked_at,statement_timestamp() from ban_records ban join users u on u.id=ban.user_id where ban.public_id=$1`, r.PathValue("id")).Scan(&uid, &name, &avatar, &reason, &custom, &status, &record, &starts, &ends, &revoked, &asOf)
	if errors.Is(e, pgx.ErrNoRows) {
		writeError(w, 404, "封禁记录不存在")
		return
	}
	if e != nil {
		writeError(w, 500, "读取封禁记录失败")
		return
	}
	if err := s.resolveBlackroomAvatars(r.Context(), []*string{&avatar}); err != nil {
		logGovernanceReadFailure("blackroom", "detail", err)
		writeError(w, http.StatusInternalServerError, "读取封禁记录失败")
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, 200, map[string]any{"id": r.PathValue("id"), "userId": uid, "username": name, "avatarUrl": avatar, "reasonCode": reason, "customReason": custom, "status": publicBanStatus(status, ends, revoked, asOf), "publicRecordMarkdown": record, "startsAt": starts, "endsAt": ends, "revokedAt": revoked})
}

func publicBanStatus(status string, endsAt, revokedAt *time.Time, now time.Time) string {
	if status == "revoked" || status == "expired" || revokedAt != nil || endsAt != nil && !endsAt.After(now) {
		return "released"
	}
	if endsAt != nil {
		return "temporary"
	}
	return "permanent"
}
func (s *Server) revokeBan(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Reason string `json:"reason"`
	}
	if decodeJSON(r, &req) != nil || strings.TrimSpace(req.Reason) == "" {
		writeError(w, 400, "解除原因不能为空")
		return
	}
	tx, e := s.db.Begin(r.Context())
	if e != nil {
		writeError(w, 500, "创建事务失败")
		return
	}
	defer tx.Rollback(r.Context())
	var banID, userID int64
	e = tx.QueryRow(r.Context(), `select id,user_id from ban_records where public_id=$1 and status='active' for update`, r.PathValue("id")).Scan(&banID, &userID)
	if errors.Is(e, pgx.ErrNoRows) {
		writeError(w, 409, "封禁已结束")
		return
	}
	if e != nil {
		writeError(w, 500, "解除封禁失败")
		return
	}
	if !requireGovernancePermissions(w, r, tx, "ban.revoke") {
		return
	}
	tag, e := tx.Exec(r.Context(), expireAccountBansSQL, userID)
	if e != nil {
		writeError(w, 500, "结转封禁失败")
		return
	}
	if tag.RowsAffected() > 0 {
		if e = tx.Commit(r.Context()); e != nil {
			writeError(w, 500, "结转封禁失败")
			return
		}
		if s.requireSecurityVersionRefresh(w, r, "expire_ban", userID, s.refreshPermissionVersion(r.Context(), userID)) {
			writeAPIError(w, 409, "BAN_EXPIRED", "封禁已到期", 0, nil)
		}
		return
	}
	if _, e = tx.Exec(r.Context(), `update ban_records set status='revoked',revoked_at=clock_timestamp(),revoked_by=$2,revoke_reason=$3 where id=$1`, banID, currentClaims(r).Subject, req.Reason); e != nil {
		writeError(w, 500, "解除封禁失败")
		return
	}
	_, e = tx.Exec(r.Context(), `delete from user_role_bindings
		where user_id=$1 and source=$2 and source_key=$3`,
		userID, authorizationSourceGovernanceBan, strconv.FormatInt(banID, 10))
	if e == nil {
		e = enqueueTemplatedNotificationTx(r.Context(), tx, "ban.revoked", userID, 0, "ban_released", nil,
			map[string]any{"banId": r.PathValue("id")}, r.Header.Get("X-Request-ID"))
	}
	if e == nil {
		e = tx.Commit(r.Context())
	}
	if e != nil {
		writeError(w, 500, "提交解除封禁失败")
		return
	}
	s.writeAppLog(context.Background(), "admin_operation", "warn", "ban.revoke", r.PathValue("id"), currentClaims(r).Subject, r, 200, 0, map[string]string{"reason": req.Reason})
	if !s.requireSecurityVersionRefresh(w, r, "revoke_ban", userID,
		s.refreshPermissionVersion(r.Context(), userID)) {
		return
	}
	writeJSON(w, 200, map[string]string{"status": "released"})
}

func (s *Server) applyReportDecision(w http.ResponseWriter, r *http.Request, tx pgx.Tx, request resolveUnifiedReportRequest, reportID int64, targetType, targetID string, targetActor reportTargetActor, required []string) ([]int64, bool) {
	var moderationRecipients []int64
	var err error
	claims := currentClaims(r)
	if request.Conclusion == "valid" && request.DeleteTarget {
		moderationRecipients, err = reportModerationRecipientIDs(r.Context(), tx, targetType, targetID, targetActor)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "读取内容治理联系人失败")
			return nil, false
		}
	}
	reviewTag, err := tx.Exec(r.Context(), `insert into report_reviews(report_id,reviewer_id,conclusion,note,idempotency_key,intent_digest) values($1,$2,$3,$4,$5,$6) on conflict(report_id,idempotency_key) do nothing`, reportID, claims.Subject, request.Conclusion, strings.TrimSpace(request.Note), request.IdempotencyKey, reportIntentDigest(request))
	if err != nil {
		writeError(w, 500, "保存审核结论失败")
		return nil, false
	}
	if reviewTag.RowsAffected() != 1 {
		writeError(w, http.StatusConflict, "该幂等键已用于此前的审核操作")
		return nil, false
	}
	if request.DeleteTarget {
		if err = s.moderationHideTarget(r.Context(), tx, targetType, targetID); err != nil {
			writeGovernanceActionError(w, err)
			return nil, false
		}
		if !requireGovernancePermissions(w, r, tx, required...) {
			return nil, false
		}
		actionTag, err := tx.Exec(r.Context(), `insert into moderation_actions(report_id,action_type,target_type,target_public_id,actor_id,before_summary,after_summary,reason,idempotency_key)
			select $1,'delete',$2,$3,$4,snapshot.payload,jsonb_build_object('visibility','hidden_by_moderation'),$5,$6
			from report_snapshots snapshot where snapshot.report_id=$1 on conflict(report_id,action_type,idempotency_key) do nothing`, reportID, targetType, targetID, claims.Subject, request.Note, request.IdempotencyKey)
		if err != nil || actionTag.RowsAffected() != 1 {
			writeError(w, 500, "记录删除动作失败")
			return nil, false
		}
	}
	return moderationRecipients, true
}

func finishReportDecision(w http.ResponseWriter, r *http.Request, tx pgx.Tx, request resolveUnifiedReportRequest, reportID, reporterID int64, targetType, targetID string, moderationRecipients []int64) (string, bool) {
	var err error
	state := "resolved_invalid"
	if request.Conclusion == "valid" {
		state = "resolved_valid"
	}
	if _, err = tx.Exec(r.Context(), `update reports set status=$2,resolved_at=now(),updated_at=now(),lock_version=lock_version+1 where id=$1`, reportID, state); err != nil {
		writeError(w, 500, "保存举报状态失败")
		return "", false
	}
	if _, err = tx.Exec(r.Context(), `update report_evidence set status='pending_delete',cleanup_after=now()+interval '14 days' where report_id=$1 and status='bound'`, reportID); err != nil {
		writeError(w, 500, "安排举报附件清理失败")
		return "", false
	}
	reportTemplate := "report_resolved_invalid"
	if request.Conclusion == "valid" {
		reportTemplate = "report_resolved_valid"
	}
	if err = enqueueTemplatedNotificationTx(r.Context(), tx, "report.resolved", reporterID, 0, reportTemplate, nil,
		map[string]any{"reportId": r.PathValue("id")}, r.Header.Get("X-Request-ID")); err != nil {
		writeError(w, http.StatusInternalServerError, "创建举报结果通知失败")
		return "", false
	}
	for _, recipientID := range moderationRecipients {
		if recipientID == reporterID {
			continue
		}
		if err = enqueueTemplatedNotificationTx(r.Context(), tx, "report.target_action", recipientID, 0, "moderation_action", nil,
			map[string]any{"targetType": targetType, "targetId": targetID}, r.Header.Get("X-Request-ID")); err != nil {
			writeError(w, http.StatusInternalServerError, "创建内容处置通知失败")
			return "", false
		}
	}
	return state, true
}

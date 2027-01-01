package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"time"

	"mcmods-cn-backend/internal/antiabuse"
	"mcmods-cn-backend/internal/querycache"
	"mcmods-cn-backend/internal/security"
)

type antiAbuseContextKey string

const (
	antiAbuseCrawlerContextKey    antiAbuseContextKey = "anti-abuse-crawler"
	antiAbuseModerationContextKey antiAbuseContextKey = "anti-abuse-moderation"
	antiAbuseCommentContextKey    antiAbuseContextKey = "anti-abuse-comment"
)

type antiAbuseResponseRecorder struct {
	http.ResponseWriter
	status    int
	onFailure func(int)
}

func (r *antiAbuseResponseRecorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
		if r.onFailure != nil && status >= 400 {
			r.onFailure(status)
		}
	}
	r.ResponseWriter.WriteHeader(status)
}

func (r *antiAbuseResponseRecorder) Write(body []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(body)
}

func (s *Server) serveProtectedMutation(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
	claims := currentClaims(r)
	if claims.Subject > 0 && claimsExplicitlyAllow(claims, "account.banned") && !bannedMutationAllowed(r) {
		writeAPIError(w, http.StatusForbidden, "account_banned", "当前账户处于封禁状态，只能执行登录、退出和必要的账户安全操作", 0, nil)
		return
	}
	r, ok := s.prepareProjectAttempt(w, r)
	if !ok {
		return
	}
	project := projectAttemptFor(r)
	replay := project != nil && project.replay != nil
	if replay {
		next = s.replayProject
	}
	if s.antiAbuse == nil || !s.antiAbuse.Enabled() {
		next.ServeHTTP(w, r)
		return
	}
	var comment *commentSubmission
	var body []byte
	var content, submissionKey string
	if r.Pattern == createCommentRoute {
		comment = &commentSubmission{}
		comment.err = decodeJSON(r, &comment.request)
		r = r.WithContext(context.WithValue(r.Context(), antiAbuseCommentContextKey, comment))
		if comment.err == nil {
			content = truncateRunes(comment.request.Body, 20000)
			if !comment.request.watchOnly() {
				submissionKey = comment.request.key(r.Header.Get("Idempotency-Key"))
			}
		}
		if submissionKey != "" && len(submissionKey) <= 128 && s.db != nil {
			err := s.db.QueryRow(r.Context(), `select exists(select 1 from comments where author_id=$1 and idempotency_key=$2)`,
				claims.Subject, submissionKey).Scan(&comment.replayOnly)
			if err == nil && comment.replayOnly {
				// The handler still checks current target access, scope and the row under its lock.
				next.ServeHTTP(w, r)
				return
			}
		}
	}
	policy := antiAbusePolicy(r, comment)
	action := policy.action
	if action == "" {
		next.ServeHTTP(w, r)
		return
	}
	if comment == nil {
		var readErr error
		body, content, readErr = readAntiAbuseContent(r)
		if readErr != nil {
			writeError(w, 400, "failed to read request body")
			return
		}
		if body != nil {
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
	}
	contentClass := antiabuse.ContentClassBody
	if creatorTeamRoleMetadataRequest(r, body) {
		contentClass = antiabuse.ContentClassCreatorTeamRoleMetadata
	} else if r.Pattern == modContentLayoutPatchRoute && layoutSettingsOnly(body) {
		contentClass = antiabuse.ContentClassLayoutSettings
	}
	input := antiabuse.Evaluation{
		UserID: claims.Subject, SessionID: claims.SessionID, IP: s.requestClientLocation(r).IP,
		DeviceID: r.Header.Get("X-Client-ID"), UserAgent: r.UserAgent(), RequestID: r.Header.Get("X-Request-ID"),
		Action: action, RateScope: policy.scope, RateLimitPercent: antiAbuseRateLimitPercent(claims, action),
		ObjectType: antiAbuseObjectType(r), ObjectKey: antiAbuseObjectKey(r), Content: content, ContentClass: contentClass,
		FormToken: r.Header.Get("X-Anti-Abuse-Form"), Honeypot: r.Header.Get("X-Anti-Abuse-Trap"),
		ChallengeProof: r.Header.Get("X-Anti-Abuse-Challenge"), IdempotencyKey: submissionKey, Administrator: claimsAllow(claims, "admin.*"),
		CrawlerClass: crawlerClassFromRequest(r), Now: time.Now(),
	}
	// Only these handlers can prove that the attempted mutation did not
	// commit. All rate budgets and previously recorded successes remain intact.
	if !replay {
		input.ConditionalContent = &antiabuse.ContentReservation{}
	}
	input.VerifiedReplay = replay
	decision, err := s.antiAbuse.Evaluate(r.Context(), input)
	if err != nil {
		if errors.Is(err, antiabuse.ErrFormTokenUnavailable) {
			writeFormTokenUnavailable(w)
			return
		}
		var rejection *querycache.RateLimitError
		if errors.As(err, &rejection) {
			writeRateLimitError(w, rejection.Result, "rate_limited", "请求过于频繁，请稍后重试")
			return
		}
		// Evaluate handles optional signals itself. An unknown account restriction
		// cannot authorize the pending write.
		s.writeAppLog(context.Background(), "system", "warn", "anti_abuse_degraded", action, claims.Subject, r,
			http.StatusServiceUnavailable, 0, map[string]any{"errorType": fmt.Sprintf("%T", err)})
		writeAPIError(w, http.StatusServiceUnavailable, "anti_abuse_state_unavailable",
			"安全状态暂时无法读取，请稍后重试", 1, nil)
		return
	}
	release := func(reservation *antiabuse.ContentReservation) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 3*time.Second)
		defer cancel()
		if err := reservation.Release(ctx); err != nil {
			s.writeAppLog(ctx, "system", "warn", "anti_abuse_claim_release_failed", action, claims.Subject, r,
				0, 0, map[string]any{"errorType": fmt.Sprintf("%T", err)})
		}
	}
	if antiAbuseDecisionBlocks(decision.Outcome) {
		// A challenge response never reaches a writer. The solved request must
		// reacquire its own lease, including on a retry with a new form token.
		if decision.Outcome == antiabuse.Challenge && input.ConditionalContent != nil {
			release(input.ConditionalContent)
		}
		status := http.StatusForbidden
		if project != nil && decision.Code == "duplicate_content" {
			status = http.StatusConflict
		}
		if decision.Outcome == antiabuse.Delay {
			status = http.StatusTooManyRequests
		}
		if decision.Outcome == antiabuse.Challenge {
			status = http.StatusPreconditionRequired
		}
		retry := antiAbuseRetryAfterSeconds(decision.RetryAfter)
		if persistErr := s.antiAbuse.RecordDecision(r.Context(), input, decision, input.CrawlerClass); persistErr != nil {
			s.writeAppLog(context.Background(), "system", "error", "anti_abuse_state_persist_failed", action, claims.Subject, r,
				http.StatusServiceUnavailable, 0, map[string]any{"error": persistErr.Error()})
			writeAPIError(w, http.StatusServiceUnavailable, "anti_abuse_state_unavailable",
				"安全状态暂时无法保存，请稍后重试", 1, nil)
			return
		}
		if decision.Code == "FORM_TOKEN_INVALID" {
			writeAPIError(w, http.StatusConflict, decision.Code, decision.Message, 0, map[string]any{"refreshFormToken": true, "accepted": false})
			return
		}
		writeAPIError(w, status, decision.Code, decision.Message, retry, map[string]any{"challenge": decision.Challenge})
		return
	}
	if decision.Moderation {
		r = r.WithContext(context.WithValue(r.Context(), antiAbuseModerationContextKey, true))
	}
	undo, err := s.antiAbuse.ReserveFingerprint(r.Context(), input, &decision)
	if err != nil {
		writeAPIError(w, 503, "anti_abuse_state_unavailable", "安全状态暂时不可用", 1, nil)
		return
	}
	recorder := &antiAbuseResponseRecorder{ResponseWriter: w}
	if reservation := input.ConditionalContent; reservation != nil {
		recorder.onFailure = func(status int) {
			if project != nil {
				if project.committing || r.Context().Err() != nil {
					return
				}
			} else if status != http.StatusConflict && status != http.StatusPreconditionRequired {
				return
			}
			release(reservation)
		}
		input.ConditionalContent = nil
	}
	next.ServeHTTP(recorder, r)
	if undo != nil && recorder.status >= 400 && (recorder.status < 500 || project != nil) && (project == nil || !project.committing) && r.Context().Err() == nil {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if undo(ctx) != nil {
			s.writeAppLog(ctx, "system", "warn", "anti_abuse_release_failed", action, claims.Subject, r, 0, 0, nil)
		}
	}
	if !replay && recorder.status >= 200 && recorder.status < 400 {
		s.antiAbuse.EnqueueSuccess(input, decision)
	}
}

func writeFormTokenUnavailable(w http.ResponseWriter) {
	writeAPIError(w, 503, "FORM_TOKEN_UNAVAILABLE", "暂时无法验证表单凭据，请稍后重试", 1, map[string]any{"refreshFormToken": true, "accepted": false})
}

func bannedMutationAllowed(r *http.Request) bool {
	path := strings.TrimSuffix(r.URL.Path, "/")
	if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
		return true
	}
	for _, allowed := range []string{
		"/api/v1/auth/login", "/api/v1/auth/logout", "/api/v1/auth/password/forgot",
		"/api/v1/auth/password/reset", "/api/v1/auth/security", "/api/v1/realtime",
	} {
		if strings.HasPrefix(path, allowed) {
			return true
		}
	}
	return false
}

func antiAbuseDecisionBlocks(outcome antiabuse.Outcome) bool {
	switch outcome {
	case antiabuse.Challenge, antiabuse.Delay, antiabuse.TempBlock, antiabuse.Deny, antiabuse.AccountReview:
		return true
	default:
		return false
	}
}

// Retry-After is an integer number of seconds, but the limiter's remaining
// window can be fractional. Rounding down invites a retry before admission is
// possible; subtracting before division also avoids duration-addition overflow.
func antiAbuseRetryAfterSeconds(remaining time.Duration) int {
	if remaining <= 0 {
		return 0
	}
	return int((remaining-1)/time.Second) + 1
}

func antiAbuseModerationRequired(r *http.Request) bool {
	value, _ := r.Context().Value(antiAbuseModerationContextKey).(bool)
	return value
}

type mutationPolicy struct{ action, scope string }

var versionPolicies = map[string]mutationPolicy{
	"POST /api/v1/mods/{siteId}/content-versions":               {"review.submit", "mod_content_version_create"},
	"PUT /api/v1/mods/{siteId}/content-versions/{versionId}":    {"review.submit", "mod_content_version_update"},
	"DELETE /api/v1/mods/{siteId}/content-versions/{versionId}": {"review.submit", "mod_content_version_delete"},
}
var mutationFamilies = map[string]string{
	"admin": "", "anti-abuse": "", "content-metrics": "", "review-locks": "",
	"ratings": "reaction.write", "reports": "report.create", "community": "community.submit",
	"mods": "review.submit", "modpacks": "review.submit", "content-projects": "review.submit", "servers": "review.submit", "blueprints": "review.submit", "skins": "review.submit", "creators": "review.submit", "catalog-editor": "review.submit", "mod-content": "review.submit",
}
var mutationSegments = map[string]string{
	"presence": "", "reaction": "reaction.write", "favorites": "favorite.write", "follow": "follow.write",
	"uploads": "upload.create", "files": "upload.create", "oss": "upload.create", "reports": "report.create", "change-requests": "review.submit", "submit": "review.submit",
}

func antiAbusePolicy(r *http.Request, comment *commentSubmission) mutationPolicy {
	if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
		return mutationPolicy{}
	}
	if r.Method == http.MethodPost && (r.Pattern == "POST /api/v1/users/me/favorites/summary" || r.Pattern == "" && r.URL.Path == "/api/v1/users/me/favorites/summary") {
		return mutationPolicy{action: "favorite.summary"}
	}
	if policy, ok := versionPolicies[r.Pattern]; ok {
		return policy
	}
	_, route, registered := strings.Cut(r.Pattern, " ")
	if !registered {
		route = r.URL.Path
	}
	parts := strings.Split(strings.Trim(strings.TrimPrefix(route, "/api/v1/"), "/"), "/")
	family := parts[0]
	action, ok := mutationFamilies[family]
	if ok && (action == "" || family == "reports") {
		return mutationPolicy{action: action}
	}
	if !ok {
		action = "write.generic"
	}
	if family == "auth" && len(parts) > 1 && parts[1] == "logout" || family == "users" && len(parts) > 2 && parts[1] == "me" && parts[2] == "drafts" {
		return mutationPolicy{}
	}
	// Dispatch through the registered pattern. Direct handler tests may not
	// pass through ServeMux, in which case match the same version templates.
	if !registered && family == "mods" && len(parts) >= 3 && parts[2] == "content-versions" {
		for pattern, policy := range versionPolicies {
			if strings.HasPrefix(pattern, r.Method+" ") && strings.Count(pattern, "/") == len(parts)+2 {
				return policy
			}
		}
	}
	switch {
	case r.Pattern == createCommentRoute || family == "comment-targets" && parts[len(parts)-1] == "comments":
		action = "comment.create"
		if comment != nil && comment.err == nil && strings.TrimSpace(comment.request.ParentID) != "" {
			action = "comment.reply"
		}
	case family == "comments" && r.Method == http.MethodPatch:
		action = "comment.edit"
	case family == "messages" && r.Method == http.MethodPost:
		action = "message.send"
	default:
		for _, segment := range parts[1:] {
			if match, exists := mutationSegments[segment]; exists {
				action = match
				break
			}
		}
	}
	return mutationPolicy{action: action}
}

func antiAbuseRateLimitPercent(claims security.Claims, action string) int {
	global := claimsNumericPermissionValue(claims, "security.anti-abuse.rate_multiplier")
	scoped := claimsNumericPermissionValue(claims, "security.anti-abuse.rate_multiplier."+antiAbusePermissionAction(action))
	value := max(global, scoped)
	if value <= 0 {
		return antiabuse.DefaultRateLimitPercent
	}
	return antiabuse.NormalizeRateLimitPercent(int(value))
}

func antiAbusePermissionAction(action string) string {
	return strings.Map(func(character rune) rune {
		if character >= 'a' && character <= 'z' || character >= '0' && character <= '9' || character == '_' || character == '-' {
			return character
		}
		return '_'
	}, strings.ToLower(strings.TrimSpace(action)))
}

func readAntiAbuseContent(r *http.Request) ([]byte, string, error) {
	if r.Body == nil || projectAttemptFor(r) == nil && !strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "json") {
		return nil, "", nil
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxJSONRequestBodyBytes+1))
	if err != nil {
		return body, "", err
	}
	if int64(len(body)) > maxJSONRequestBodyBytes || !json.Valid(body) {
		return body, "", nil
	}
	scan := contentProjection{data: body, creator: creatorMutation(r)}
	parts := scan.value("", 16, true)
	return body, strings.Join(parts, "\n"), nil
}

// A role title labels an existing relationship; restoring the same author and
// role after removal does not publish the title as new text. Recognize only
// this server route and its current DTO. The normal Content, action, risk,
// quota, challenge, authentication and handler validation paths stay intact.
func creatorTeamRoleMetadataRequest(r *http.Request, body []byte) bool {
	const prefix = "/api/v1/creators/"
	if r.Method != http.MethodPut || !strings.HasPrefix(r.URL.Path, prefix) {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, prefix), "/")
	if len(parts) != 2 || parts[1] != "members" || !validCatalogPublicID(strings.ToLower(parts[0])) {
		return false
	}
	// Keep an explicit wire shape: a future narrative field must not silently
	// inherit the relationship-metadata classification.
	var input struct {
		MembersVersion string `json:"membersVersion"`
		Members        []struct {
			CreatorID string `json:"creatorId"`
			RoleID    string `json:"roleId"`
			Title     string `json:"title"`
		} `json:"members"`
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || input.Members == nil || decoder.Decode(new(any)) != io.EOF {
		return false
	}
	if input.MembersVersion != "" && (len(input.MembersVersion) != 64 || strings.Trim(input.MembersVersion, "0123456789abcdef") != "") {
		return false
	}
	members := make([]creatorMemberPayload, len(input.Members))
	for index, member := range input.Members {
		members[index] = creatorMemberPayload{CreatorID: member.CreatorID, RoleID: member.RoleID, Title: member.Title}
	}
	_, err := normalizeCreatorTeamMembers(members)
	return err == nil
}

// Only this concrete DTO's top-level public avatar identity distinguishes a
// real creator image edit from duplicate text. Unknown/nested fields and other
// endpoints cannot use the same spelling as an anti-abuse nonce.
func creatorMutation(r *http.Request) bool {
	creatorWrite := r.Method == http.MethodPost && r.URL.Path == "/api/v1/creators"
	if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v1/creators/") {
		publicID := strings.TrimPrefix(r.URL.Path, "/api/v1/creators/")
		creatorWrite = validCatalogPublicID(strings.ToLower(publicID))
	}
	return creatorWrite
}

func antiAbuseObjectType(r *http.Request) string {
	segments := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(segments) >= 3 {
		return segments[2]
	}
	return "request"
}

func antiAbuseObjectKey(r *http.Request) string {
	return antiabuse.ObjectKey(path.Clean(r.URL.Path))
}

func (s *Server) botTraffic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.antiAbuse == nil || !s.antiAbuse.Enabled() {
			next.ServeHTTP(w, r)
			return
		}
		clientIP := s.requestClientLocation(r).IP
		class, classifyErr := s.antiAbuse.ClassifyCrawler(r.Context(), clientIP, r.UserAgent(), r.Header.Get("X-MCMods-Bot-Token"))
		if classifyErr != nil {
			s.writeAppLog(context.Background(), "system", "warn", "anti_abuse_bot_rules_degraded", r.URL.Path, 0, r,
				http.StatusServiceUnavailable, 0, map[string]any{"error": classifyErr.Error(), "fallbackClass": class})
		}
		r = r.WithContext(context.WithValue(r.Context(), antiAbuseCrawlerContextKey, class))
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			limit := s.antiAbuse.ReadLimit(r.Context(), class, clientIP, r.URL.Path)
			if !limit.Unavailable {
				if recordErr := s.antiAbuse.RecordCrawler(r.Context(), class, clientIP, r.UserAgent(), r.URL.Path, limit.Allowed); recordErr != nil {
					s.writeAppLog(context.Background(), "system", "warn", "anti_abuse_crawler_event_failed", r.URL.Path, 0, r,
						http.StatusServiceUnavailable, 0, map[string]any{"error": recordErr.Error(), "crawlerClass": class})
				}
			}
			if !limit.Allowed {
				writeRateLimitError(w, limit, "crawler_rate_limited", "读取请求过于频繁，请稍后重试")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func crawlerClassFromRequest(r *http.Request) antiabuse.CrawlerClass {
	value, _ := r.Context().Value(antiAbuseCrawlerContextKey).(antiabuse.CrawlerClass)
	return value
}

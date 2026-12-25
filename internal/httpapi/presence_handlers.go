package httpapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"mcmods-cn-backend/internal/querycache"
	"mcmods-cn-backend/internal/security"
)

const (
	publicPresenceWindow            = 5 * time.Minute
	defaultPresenceSnapshotInterval = 10 * time.Minute
	presenceRateWindow              = 5 * time.Minute
	presenceSharedRequestsPerWindow = 60
	presenceLocalRequestsPerWindow  = 12
)

type publicOnlineStatus string

const (
	publicOnlineStatusOnline  publicOnlineStatus = "online"
	publicOnlineStatusOffline publicOnlineStatus = "offline"
	publicOnlineStatusHidden  publicOnlineStatus = "hidden"
)

type presenceRequest struct {
	VisitorID string `json:"visitorId"`
}

var presenceAccepted, presenceRejected atomic.Uint64

func (s *Server) touchSitePresence(w http.ResponseWriter, r *http.Request) {
	location := s.requestClientLocation(r)
	claims := currentClaims(r)
	// Client visitor IDs do not participate in identity or admission. Reject
	// exhausted sources before spending the JSON body parsing budget.
	visitorToken, visitorID, source := s.presenceIdentity(claims.Subject, location.IP, r.UserAgent())
	limit := s.cache.ConsumeRateLimitPolicyWithKeys(r.Context(), source.WithPrefix("presence:"),
		presenceSharedRequestsPerWindow, presenceLocalRequestsPerWindow, presenceRateWindow)
	if !limit.Allowed {
		if !limit.Unavailable {
			presenceRejected.Add(1)
		}
		writeRateLimitError(w, limit, "PRESENCE_RATE_LIMIT", "presence heartbeat rate exceeded")
		return
	}
	presenceAccepted.Add(1)
	var request presenceRequest
	if err := decodeJSON(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "presence heartbeat request is invalid")
		return
	}
	if claims.Subject > 0 && claims.SessionID != "" {
		sessionHash := hex.EncodeToString(security.SessionFingerprint(claims.SessionID))
		s.cache.TouchUserPresence(r.Context(), claims.Subject, sessionHash, time.Now().UTC(), s.cache.Config().PresenceTTL)
		// PostgreSQL only receives a low-frequency activity snapshot. Redis
		// outages therefore cannot turn every heartbeat into a database write.
		snapshotInterval := s.cache.Config().PresenceSnapshotInterval
		if snapshotInterval <= 0 {
			snapshotInterval = defaultPresenceSnapshotInterval
		}
		key := "presence-snapshot:" + strconv.FormatInt(claims.Subject, 10) + ":" + sessionHash
		if s.cache.ClaimThrottle(r.Context(), "attempt:"+key, min(snapshotInterval, 10*time.Second)) {
			lease, claimed, claimErr := s.cache.ClaimThrottleLease(r.Context(), key, snapshotInterval)
			if claimErr != nil {
				presenceSnapshotFailures.Add(1)
			}
			if claimed {
				_, err := s.db.Exec(r.Context(), `insert into user_presence_sessions(session_hash,user_id,last_active_at,updated_at)
				values($1,$2,now(),now()) on conflict(session_hash) do update set
				last_active_at=now(),updated_at=now()`, security.SessionFingerprint(claims.SessionID), claims.Subject)
				if err != nil {
					presenceSnapshotFailures.Add(1)
					release, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), time.Second)
					if lease.Release(release) != nil {
						presenceSnapshotFailures.Add(1)
					}
					cancel()
				}
			}
		}
	}
	digest := sha256.Sum256([]byte(visitorID))
	s.cache.TouchPresence(r.Context(), hex.EncodeToString(digest[:]), time.Now().UTC())
	response := map[string]any{"online": true}
	if visitorToken != "" {
		response["visitorId"] = visitorToken
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) presenceIdentity(userID int64, ip, userAgent string) (token, visitor string, source querycache.QuotaKey) {
	if userID > 0 {
		visitor = "user:" + strconv.FormatInt(userID, 10)
		return "", visitor, querycache.QuotaKey{Current: visitor}.WithBucket(visitor)
	}
	token, visitor, source.Current = anonymousPresenceIdentity(s.cfg.AntiAbuse.HMACSecret, ip, userAgent, "")
	if previous := s.cfg.AntiAbuse.HMACSecretPrevious; previous != "" {
		_, _, source.Previous = anonymousPresenceIdentity(previous, ip, userAgent, "")
	}
	return token, visitor, source.WithBucket(strings.TrimSpace(ip))
}

func anonymousPresenceIdentity(secret, clientIP, userAgent, _ string) (token, fingerprint, source string) {
	secret = strings.TrimSpace(secret)
	clientIP = strings.TrimSpace(clientIP)
	userAgent = strings.ToLower(strings.Join(strings.Fields(userAgent), " "))
	if len(userAgent) > 256 {
		userAgent = userAgent[:256]
	}
	sign := func(message string) string {
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write([]byte(message))
		return hex.EncodeToString(mac.Sum(nil))
	}
	token = "p1." + sign("presence:v1\x00"+clientIP+"\x00"+userAgent)
	digest := sha256.Sum256([]byte(token))
	fingerprint = hex.EncodeToString(digest[:])
	source = sign("presence-source:v1\x00" + clientIP)
	return token, fingerprint, source
}

func mapPublicOnlineStatus(show bool, lastActiveAt *time.Time, now time.Time) publicOnlineStatus {
	return mapPublicOnlineVisibility(show, lastActiveAt != nil && !lastActiveAt.Before(now.Add(-publicPresenceWindow)))
}

func mapPublicOnlineVisibility(show bool, active bool) publicOnlineStatus {
	if !show {
		return publicOnlineStatusHidden
	}
	if active {
		return publicOnlineStatusOnline
	}
	return publicOnlineStatusOffline
}

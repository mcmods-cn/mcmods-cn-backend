package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/netip"
	"strings"
	"time"

	"mcmods-cn-backend/internal/querycache"
)

type authLimitDimension struct {
	name, value          string
	limit, degradedLimit int
	window               time.Duration
}

func authRateDigest(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

func authRateNetwork(ip string) string {
	address, err := netip.ParseAddr(normalizeIPAddress(ip))
	if err != nil {
		return ""
	}
	bits := 64
	if address.Is4() {
		bits = 24
	}
	return netip.PrefixFrom(address, bits).Masked().String()
}

func (s *Server) authenticationRateLimit(ctx context.Context, action string, dimensions ...authLimitDimension) querycache.RateLimitResult {
	result := querycache.RateLimitResult{Allowed: true, Backend: "disabled"}
	cacheConfig := s.cache.Config()
	for _, dimension := range dimensions {
		if dimension.value == "" || dimension.limit <= 0 || dimension.window <= 0 {
			continue
		}
		key := "auth:" + action + ":" + dimension.name + ":" + dimension.value
		if cacheConfig.AuthRateLimitEnabled || cacheConfig.RateLimitFailClosed {
			result = s.cache.ConsumeRateLimitPolicy(ctx, key, dimension.limit, dimension.degradedLimit, dimension.window)
		} else {
			result = s.cache.ConsumeLocalRateLimit(key, dimension.degradedLimit, dimension.window)
		}
		if !result.Allowed {
			return result
		}
	}
	return result
}

func (s *Server) authAttemptRateLimit(ctx context.Context, account, ip, clientID string) querycache.RateLimitResult {
	ip = normalizeIPAddress(ip)
	return s.authenticationRateLimit(ctx, "login",
		authLimitDimension{"account", authRateDigest(account), 12, 6, 15 * time.Minute},
		authLimitDimension{"ip", ip, 30, 12, 15 * time.Minute},
		authLimitDimension{"network", authRateNetwork(ip), 60, 20, 15 * time.Minute},
		authLimitDimension{"client", authRateDigest(clientID), 24, 8, 15 * time.Minute},
	)
}

func (s *Server) registrationRateLimit(ctx context.Context, ip, clientID string) querycache.RateLimitResult {
	ip = normalizeIPAddress(ip)
	return s.authenticationRateLimit(ctx, "register",
		authLimitDimension{"ip", ip, 10, 4, time.Hour},
		authLimitDimension{"network", authRateNetwork(ip), 20, 8, time.Hour},
		authLimitDimension{"client", authRateDigest(clientID), 6, 3, time.Hour},
	)
}

func (s *Server) emailCodeRateLimit(ctx context.Context, email, purpose, ip, clientID string) querycache.RateLimitResult {
	ip = normalizeIPAddress(ip)
	return s.authenticationRateLimit(ctx, "email-code:"+purpose,
		authLimitDimension{"cooldown", authRateDigest(email), 1, 1, 30 * time.Second},
		authLimitDimension{"email", authRateDigest(email), 3, 2, 10 * time.Minute},
		authLimitDimension{"ip", ip, 20, 8, 10 * time.Minute},
		authLimitDimension{"network", authRateNetwork(ip), 30, 12, 10 * time.Minute},
		authLimitDimension{"client", authRateDigest(clientID), 8, 4, 10 * time.Minute},
	)
}

func (s *Server) storeEmailVerificationCode(ctx context.Context, email, purpose, codeHash, ip string, expiresAt time.Time) (int64, error) {
	var codeID int64
	err := s.db.QueryRow(ctx, `insert into email_verification_codes(email,purpose,code_hash,request_ip,expires_at,delivery)
		values($1,$2,$3,$4,$5,'pending') returning id`, normalizeEmail(email), purpose, codeHash, normalizeIPAddress(ip), expiresAt).Scan(&codeID)
	return codeID, err
}

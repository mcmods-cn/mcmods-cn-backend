package antiabuse

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var ErrFormTokenUnavailable = errors.New("form token storage unavailable")

func (s *Service) IssueFormToken(ctx context.Context, userID int64, sessionID, ip, action, objectKey string) (FormToken, error) {
	action = strings.TrimSpace(action)
	objectKey = ObjectKey(objectKey)
	if userID <= 0 || sessionID == "" || action == "" || len(action) > 80 {
		return FormToken{}, fmt.Errorf("invalid form token scope")
	}
	token, err := randomToken(32)
	if err != nil {
		return FormToken{}, err
	}
	expiresAt := s.now().Add(s.cfg.FormTokenTTL)
	var publicID string
	err = s.db.QueryRow(ctx, `insert into anti_abuse_challenges(user_id,session_hash,action,object_key,kind,provider,token_hash,status,ip_hash,expires_at)
		values($1,$2,$3,$4,'form','signed',$5,'pending',$6,$7) returning public_id`, userID,
		s.privateHash("session", sessionID), action, objectKey, tokenHash(token), s.privateHash("ip", ip), expiresAt).Scan(&publicID)
	if err != nil {
		return FormToken{}, err
	}
	return FormToken{Token: publicID + "." + token, FieldName: "contact_" + publicID, ExpiresAt: expiresAt}, nil
}

func (s *Service) consumeFormToken(ctx context.Context, input Evaluation, sessionHash, ipHash string) (time.Duration, bool, error) {
	publicID, token, ok := strings.Cut(strings.TrimSpace(input.FormToken), ".")
	if !ok || publicID == "" || token == "" {
		return 0, false, nil
	}
	var issuedAt time.Time
	err := s.db.QueryRow(ctx, `update anti_abuse_challenges set status='consumed',consumed_at=now()
		where public_id=$1 and token_hash=$2 and kind='form' and status='pending' and user_id=$3 and session_hash=any($4::text[])
		  and action=$5 and object_key=$6 and expires_at>now() and (ip_hash='' or ip_hash=any($7::text[]))
		returning issued_at`, publicID, tokenHash(token), input.UserID, s.readHashes("session", input.SessionID, sessionHash),
		input.Action, ObjectKey(input.ObjectKey), s.readHashes("ip", input.IP, ipHash)).Scan(&issuedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return input.Now.Sub(issuedAt), true, nil
}

func (s *Service) createChallenge(ctx context.Context, input Evaluation, sessionHash, ipHash string) (ChallengeInfo, error) {
	provider := s.cfg.ChallengeProvider
	if provider == "" || provider == "disabled" {
		return ChallengeInfo{}, fmt.Errorf("challenge provider is disabled")
	}
	token, err := randomToken(24)
	if err != nil {
		return ChallengeInfo{}, err
	}
	expiresAt := s.now().Add(s.cfg.ChallengeTTL)
	answerHash, prompt := "", ""
	if provider == "proof" {
		left, err := rand.Int(rand.Reader, big.NewInt(8))
		if err != nil {
			return ChallengeInfo{}, err
		}
		right, err := rand.Int(rand.Reader, big.NewInt(8))
		if err != nil {
			return ChallengeInfo{}, err
		}
		leftValue, rightValue := int(left.Int64())+2, int(right.Int64())+2
		answer := fmt.Sprintf("%d", leftValue+rightValue)
		answerHash = s.challengeAnswerHash(token, answer)
		prompt = fmt.Sprintf("请输入 %d + %d 的结果", leftValue, rightValue)
	}
	var publicID string
	err = s.db.QueryRow(ctx, `insert into anti_abuse_challenges
		(user_id,session_hash,action,object_key,kind,provider,token_hash,answer_hash,status,ip_hash,expires_at,metadata)
		values($1,$2,$3,$4,'human',$5,$6,$7,'pending',$8,$9,jsonb_build_object('nonce',$10::text,'hostname',$11::text,'action',$12::text)) returning public_id`,
		input.UserID, sessionHash, input.Action, ObjectKey(input.ObjectKey), provider, tokenHash(token), answerHash,
		ipHash, expiresAt, token, s.cfg.TurnstileHostname, s.cfg.TurnstileAction).Scan(&publicID)
	if err != nil {
		return ChallengeInfo{}, err
	}
	return ChallengeInfo{ID: publicID, Provider: provider, Prompt: prompt, SiteKey: s.cfg.TurnstileSiteKey, ExpiresAt: expiresAt}, nil
}

func (s *Service) verifyChallenge(ctx context.Context, input Evaluation, sessionHash, ipHash string) (bool, bool, error) {
	publicID, answer, ok := strings.Cut(strings.TrimSpace(input.ChallengeProof), ":")
	if !ok || publicID == "" || answer == "" {
		return false, true, nil
	}
	var provider, answerHash string
	var metadata []byte
	err := s.db.QueryRow(ctx, `select provider,answer_hash,metadata from anti_abuse_challenges
		where public_id=$1 and kind='human' and status='pending' and user_id=$2 and session_hash=any($3::text[]) and action=$4 and object_key=$5
		  and expires_at>clock_timestamp() and (ip_hash='' or ip_hash=any($6::text[]))`, publicID, input.UserID,
		s.readHashes("session", input.SessionID, sessionHash), input.Action, ObjectKey(input.ObjectKey),
		s.readHashes("ip", input.IP, ipHash)).Scan(&provider, &answerHash, &metadata)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, true, nil
	}
	if err != nil {
		return false, true, err
	}
	passed := false
	available := true
	switch provider {
	case "proof":
		var values map[string]string
		// A malformed challenge is a failed proof. It must never take the
		// external-provider outage path or permit a second attempt.
		if err := json.Unmarshal(metadata, &values); err == nil && values["nonce"] != "" {
			passed = s.matchesChallengeAnswer(values["nonce"], answer, answerHash)
		}
	case "turnstile":
		var scope struct{ Hostname, Action string }
		if s.cfg.ChallengeProvider != "turnstile" || json.Unmarshal(metadata, &scope) != nil || scope.Hostname != s.cfg.TurnstileHostname || scope.Action != s.cfg.TurnstileAction {
			return false, true, nil
		}
		var verifyErr error
		passed, verifyErr = s.verifyTurnstile(ctx, answer, input.IP)
		if verifyErr != nil {
			return false, false, nil
		}
	}
	status := "failed"
	if passed {
		status = "consumed"
	}
	command, updateErr := s.db.Exec(ctx, `update anti_abuse_challenges set status=$2,failure_count=failure_count+case when $3 then 0 else 1 end,
		passed_at=case when $3 then now() else passed_at end,consumed_at=case when $3 then now() else consumed_at end
		where public_id=$1 and status='pending' and expires_at>clock_timestamp()`, publicID, status, passed)
	return updateErr == nil && command.RowsAffected() == 1 && passed, available, updateErr
}

func (s *Service) challengeAnswerHash(nonce, answer string) string {
	return challengeMAC(s.cfg.HMACSecret, nonce, answer)
}

func (s *Service) matchesChallengeAnswer(nonce, answer, stored string) bool {
	previous := s.cfg.HMACSecretPrevious
	return hmac.Equal([]byte(stored), []byte(s.challengeAnswerHash(nonce, answer))) ||
		(previous != "" && hmac.Equal([]byte(stored), []byte(challengeMAC(previous, nonce, answer))))
}

func challengeMAC(secret, nonce, answer string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(nonce + "\x00" + strings.TrimSpace(answer)))
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *Service) verifyTurnstile(ctx context.Context, token, remoteIP string) (bool, error) {
	if s.cfg.TurnstileSecretKey == "" {
		return false, fmt.Errorf("turnstile secret is unavailable")
	}
	values := url.Values{"secret": {s.cfg.TurnstileSecretKey}, "response": {token}}
	if remoteIP != "" {
		values.Set("remoteip", remoteIP)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.TurnstileVerifyURL, strings.NewReader(values.Encode()))
	if err != nil {
		return false, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := &http.Client{
		Timeout: 3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	response, err := client.Do(request)
	if err != nil {
		return false, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, (32<<10)+1))
	if err != nil || len(body) > 32<<10 || response.StatusCode != http.StatusOK {
		return false, fmt.Errorf("turnstile verification failed with status %d", response.StatusCode)
	}
	var result struct {
		Success          bool `json:"success"`
		Hostname, Action string
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return false, err
	}
	return result.Success && strings.EqualFold(result.Hostname, s.cfg.TurnstileHostname) && result.Action == s.cfg.TurnstileAction, nil
}

package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

func oauthAuthorizeURL(provider string, cfg oauthProviderConfig, state string) string {
	values := url.Values{}
	values.Set("state", state)
	values.Set("redirect_uri", cfg.RedirectURI)
	switch provider {
	case "github":
		values.Set("client_id", cfg.ClientID)
		values.Set("scope", "read:user user:email")
		return "https://github.com/login/oauth/authorize?" + values.Encode()
	case "google":
		values.Set("client_id", cfg.ClientID)
		values.Set("response_type", "code")
		values.Set("scope", "openid email profile")
		return "https://accounts.google.com/o/oauth2/v2/auth?" + values.Encode()
	case "qq":
		values.Set("response_type", "code")
		values.Set("client_id", cfg.ClientID)
		values.Set("scope", "get_user_info")
		return "https://graph.qq.com/oauth2.0/authorize?" + values.Encode()
	case "wechat":
		values.Set("appid", cfg.ClientID)
		values.Set("response_type", "code")
		values.Set("scope", "snsapi_login")
		return "https://open.weixin.qq.com/connect/qrconnect?" + values.Encode() + "#wechat_redirect"
	default:
		return ""
	}
}

func (s *Server) fetchOAuthProfile(ctx context.Context, provider string, cfg oauthProviderConfig, code string) (oauthProviderProfile, error) {
	switch provider {
	case "github":
		return fetchGitHubProfile(ctx, cfg, code)
	case "google":
		return fetchGoogleProfile(ctx, cfg, code)
	case "qq":
		return fetchQQProfile(ctx, cfg, code)
	case "wechat":
		return fetchWeChatProfile(ctx, cfg, code)
	default:
		return oauthProviderProfile{}, fmt.Errorf("不支持的第三方登录")
	}
}

func fetchGitHubProfile(ctx context.Context, cfg oauthProviderConfig, code string) (oauthProviderProfile, error) {
	values := url.Values{}
	values.Set("client_id", cfg.ClientID)
	values.Set("client_secret", cfg.ClientSecret)
	values.Set("code", code)
	values.Set("redirect_uri", cfg.RedirectURI)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://github.com/login/oauth/access_token", bytes.NewBufferString(values.Encode()))
	if err != nil {
		return oauthProviderProfile{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := oauthHTTPClient.Do(req)
	if err != nil {
		return oauthProviderProfile{}, err
	}
	defer resp.Body.Close()
	var tokenResp struct {
		AccessToken string  `json:"access_token"`
		Scope       *string `json:"scope"`
		Error       string  `json:"error"`
		Description string  `json:"error_description"`
	}
	if err := decodeOAuthJSONResponse(resp, &tokenResp); err != nil {
		return oauthProviderProfile{}, err
	}
	if tokenResp.Error != "" || tokenResp.AccessToken == "" {
		return oauthProviderProfile{}, oauthProviderError("GitHub", tokenResp.Error, tokenResp.Description)
	}
	userReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/user", nil)
	userReq.Header.Set("Authorization", "Bearer "+tokenResp.AccessToken)
	userReq.Header.Set("Accept", "application/vnd.github+json")
	userResp, err := oauthHTTPClient.Do(userReq)
	if err != nil {
		return oauthProviderProfile{}, err
	}
	defer userResp.Body.Close()

	raw, err := readOAuthResponseBody(userResp)
	if err != nil {
		return oauthProviderProfile{}, err
	}
	var user struct {
		ID        int64  `json:"id"`
		Login     string `json:"login"`
		AvatarURL string `json:"avatar_url"`
	}
	if err := json.Unmarshal(raw, &user); err != nil {
		return oauthProviderProfile{}, err
	}
	if user.ID <= 0 {
		return oauthProviderProfile{}, errors.New("GitHub profile has no valid account ID")
	}
	profile := oauthProviderProfile{
		Provider:       "github",
		ProviderUserID: fmt.Sprintf("%d", user.ID),
		Username:       user.Login,
		AvatarURL:      user.AvatarURL,
	}
	// Existing accounts are identified by GitHub ID. Only a new binding needs
	// a verified email, and the user may intentionally withhold the email scope.
	if tokenResp.Scope == nil || githubEmailScope(*tokenResp.Scope) {
		profile.loadVerifiedEmail = func(ctx context.Context) (string, error) {
			return fetchGitHubPrimaryEmail(ctx, tokenResp.AccessToken)
		}
	}
	return profile, nil
}

func githubEmailScope(scope string) bool {
	for _, grant := range strings.FieldsFunc(scope, func(r rune) bool { return r == ',' || r == ' ' }) {
		if grant == "user" || grant == "user:email" {
			return true
		}
	}
	return false
}

func fetchGitHubPrimaryEmail(ctx context.Context, accessToken string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/user/emails", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := oauthHTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var emails []struct {
		Email    string `json:"email"`
		Primary  bool   `json:"primary"`
		Verified bool   `json:"verified"`
	}
	if err := decodeOAuthJSONResponse(resp, &emails); err != nil {
		return "", err
	}
	if emails == nil {
		return "", errors.New("GitHub email response must be an array")
	}
	fallback := ""
	for _, candidate := range emails {
		if !candidate.Verified {
			continue
		}
		address := normalizeEmail(candidate.Email)
		if !validEmailAddress(address) {
			return "", errors.New("GitHub returned an invalid verified email")
		}
		if candidate.Primary {
			return address, nil
		}
		if fallback == "" {
			fallback = address
		}
	}
	return fallback, nil
}

func fetchGoogleProfile(ctx context.Context, cfg oauthProviderConfig, code string) (oauthProviderProfile, error) {
	values := url.Values{}
	values.Set("client_id", cfg.ClientID)
	values.Set("client_secret", cfg.ClientSecret)
	values.Set("code", code)
	values.Set("redirect_uri", cfg.RedirectURI)
	values.Set("grant_type", "authorization_code")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://oauth2.googleapis.com/token", bytes.NewBufferString(values.Encode()))
	if err != nil {
		return oauthProviderProfile{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := oauthHTTPClient.Do(req)
	if err != nil {
		return oauthProviderProfile{}, err
	}
	defer resp.Body.Close()
	var tokenResp struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	if err := decodeOAuthJSONResponse(resp, &tokenResp); err != nil {
		return oauthProviderProfile{}, err
	}
	if tokenResp.Error != "" || tokenResp.AccessToken == "" {
		return oauthProviderProfile{}, oauthProviderError("Google", tokenResp.Error, tokenResp.Description)
	}
	userReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://www.googleapis.com/oauth2/v3/userinfo", nil)
	userReq.Header.Set("Authorization", "Bearer "+tokenResp.AccessToken)
	userResp, err := oauthHTTPClient.Do(userReq)
	if err != nil {
		return oauthProviderProfile{}, err
	}
	defer userResp.Body.Close()

	var user struct {
		Sub           string `json:"sub"`
		Name          string `json:"name"`
		Email         string `json:"email"`
		EmailVerified bool   `json:"email_verified"`
		Picture       string `json:"picture"`
	}
	if err := decodeOAuthJSONResponse(userResp, &user); err != nil {
		return oauthProviderProfile{}, err
	}
	if user.Sub == "" {
		return oauthProviderProfile{}, fmt.Errorf("google 用户信息缺少 sub")
	}
	verifiedEmail := ""
	if user.EmailVerified {
		verifiedEmail = user.Email
	}
	return oauthProviderProfile{
		Provider:       "google",
		ProviderUserID: user.Sub,
		Username:       defaultString(user.Name, strings.Split(defaultString(user.Email, user.Sub), "@")[0]),
		Email:          verifiedEmail,
		EmailVerified:  user.EmailVerified && verifiedEmail != "",
		AvatarURL:      user.Picture,
	}, nil
}

func fetchQQProfile(ctx context.Context, cfg oauthProviderConfig, code string) (oauthProviderProfile, error) {
	values := url.Values{}
	values.Set("grant_type", "authorization_code")
	values.Set("client_id", cfg.ClientID)
	values.Set("client_secret", cfg.ClientSecret)
	values.Set("code", code)
	values.Set("redirect_uri", cfg.RedirectURI)
	tokenURL := "https://graph.qq.com/oauth2.0/token?" + values.Encode()
	tokenResp, err := httpGetText(ctx, tokenURL)
	if err != nil {
		return oauthProviderProfile{}, err
	}
	tokenValues, err := url.ParseQuery(tokenResp)
	if err != nil {
		return oauthProviderProfile{}, err
	}
	accessToken := tokenValues.Get("access_token")
	if accessToken == "" {
		return oauthProviderProfile{}, oauthProviderError("QQ", tokenValues.Get("error"), tokenValues.Get("error_description"))
	}
	openIDRaw, err := httpGetText(ctx, "https://graph.qq.com/oauth2.0/me?access_token="+url.QueryEscape(accessToken))
	if err != nil {
		return oauthProviderProfile{}, err
	}
	openIDRaw = trimJSONP(openIDRaw)
	var openIDResp struct {
		ClientID string `json:"client_id"`
		OpenID   string `json:"openid"`
		Error    int    `json:"error"`
		Msg      string `json:"error_description"`
	}
	if err := json.Unmarshal([]byte(openIDRaw), &openIDResp); err != nil {
		return oauthProviderProfile{}, err
	}
	if openIDResp.Error != 0 || openIDResp.OpenID == "" || openIDResp.ClientID != cfg.ClientID {
		return oauthProviderProfile{}, oauthProviderError("QQ", strconv.Itoa(openIDResp.Error), openIDResp.Msg)
	}
	userURL := "https://graph.qq.com/user/get_user_info?access_token=" + url.QueryEscape(accessToken) + "&oauth_consumer_key=" + url.QueryEscape(cfg.ClientID) + "&openid=" + url.QueryEscape(openIDResp.OpenID)
	var user struct {
		Nickname string `json:"nickname"`
		Figure   string `json:"figureurl_qq_2"`
		Ret      int    `json:"ret"`
		Msg      string `json:"msg"`
	}
	if err := httpGetJSON(ctx, userURL, &user); err != nil {
		return oauthProviderProfile{}, err
	}
	if user.Ret != 0 {
		return oauthProviderProfile{}, oauthProviderError("QQ", strconv.Itoa(user.Ret), user.Msg)
	}
	return oauthProviderProfile{
		Provider:       "qq",
		ProviderUserID: openIDResp.OpenID,
		Username:       user.Nickname,
		AvatarURL:      user.Figure,
	}, nil
}

func fetchWeChatProfile(ctx context.Context, cfg oauthProviderConfig, code string) (oauthProviderProfile, error) {
	values := url.Values{}
	values.Set("appid", cfg.ClientID)
	values.Set("secret", cfg.ClientSecret)
	values.Set("code", code)
	values.Set("grant_type", "authorization_code")
	var tokenResp struct {
		AccessToken string `json:"access_token"`
		OpenID      string `json:"openid"`
		UnionID     string `json:"unionid"`
		ErrCode     int    `json:"errcode"`
		ErrMsg      string `json:"errmsg"`
	}
	if err := httpGetJSON(ctx, "https://api.weixin.qq.com/sns/oauth2/access_token?"+values.Encode(), &tokenResp); err != nil {
		return oauthProviderProfile{}, err
	}
	if tokenResp.ErrCode != 0 || tokenResp.AccessToken == "" || tokenResp.OpenID == "" {
		return oauthProviderProfile{}, oauthProviderError("微信", strconv.Itoa(tokenResp.ErrCode), tokenResp.ErrMsg)
	}
	userURL := "https://api.weixin.qq.com/sns/userinfo?access_token=" + url.QueryEscape(tokenResp.AccessToken) + "&openid=" + url.QueryEscape(tokenResp.OpenID)
	var user struct {
		OpenID   string `json:"openid"`
		Nickname string `json:"nickname"`
		HeadImg  string `json:"headimgurl"`
		UnionID  string `json:"unionid"`
		ErrCode  int    `json:"errcode"`
		ErrMsg   string `json:"errmsg"`
	}
	if err := httpGetJSON(ctx, userURL, &user); err != nil {
		return oauthProviderProfile{}, err
	}
	if user.ErrCode != 0 {
		return oauthProviderProfile{}, oauthProviderError("微信", strconv.Itoa(user.ErrCode), user.ErrMsg)
	}
	if user.UnionID != "" && tokenResp.UnionID != "" && user.UnionID != tokenResp.UnionID {
		return oauthProviderProfile{}, errOAuthIdentityUnavailable
	}
	if user.OpenID != "" && user.OpenID != tokenResp.OpenID {
		return oauthProviderProfile{}, errOAuthIdentityUnavailable
	}
	providerID := proofDigest(cfg.ClientID) + ":" + tokenResp.OpenID
	return oauthProviderProfile{
		Provider:       "wechat",
		ProviderUserID: providerID,
		UnionID:        defaultString(user.UnionID, tokenResp.UnionID),
		Username:       user.Nickname,
		AvatarURL:      user.HeadImg,
	}, nil
}

func httpGetText(ctx context.Context, rawURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := oauthHTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := readOAuthResponseBody(resp)
	return string(raw), err
}

func httpGetJSON(ctx context.Context, rawURL string, target any) error {
	text, err := httpGetText(ctx, rawURL)
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(text), target)
}

func readOAuthResponseBody(resp *http.Response) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxOAuthResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxOAuthResponseBytes {
		return nil, fmt.Errorf("OAuth provider response exceeds %d bytes", maxOAuthResponseBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("OAuth provider request failed: HTTP %d", resp.StatusCode)
	}
	return raw, nil
}

func decodeOAuthJSONResponse(resp *http.Response, target any) error {
	raw, err := readOAuthResponseBody(resp)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, target); err != nil {
		return fmt.Errorf("decode OAuth provider response: %w", err)
	}
	return nil
}

func trimJSONP(value string) string {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "callback(") && strings.HasSuffix(value, ");") {
		value = strings.TrimPrefix(value, "callback(")
		value = strings.TrimSuffix(value, ");")
	}
	return strings.TrimSpace(value)
}

func oauthProviderError(provider string, code string, description string) error {
	code = strings.TrimSpace(code)
	description = strings.TrimSpace(description)
	if description == "" {
		description = "请检查 AppID/AppSecret、回调地址和平台应用状态"
	}
	if code == "" || code == "0" {
		return fmt.Errorf("%s 授权失败: %s", provider, description)
	}
	return fmt.Errorf("%s 授权失败 (%s): %s", provider, code, description)
}

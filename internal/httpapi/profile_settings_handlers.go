package httpapi

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5/pgconn"
	"io"
	"log"
	"mcmods-cn-backend/internal/database"
	"mcmods-cn-backend/internal/security"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/jackc/pgx/v5"
)

const profileConfigSettingKey = "profile.config"

type profileConfigPayload struct {
	SignatureMaxBytes int `json:"signatureMaxBytes"`
}

type userProfileSettingsRequest struct {
	Username            *string   `json:"username,omitempty"`
	Signature           *string   `json:"signature,omitempty"`
	Timezone            *string   `json:"timezone,omitempty"`
	MessageReceive      *bool     `json:"messageReceive,omitempty"`
	ShowOnlineStatus    *bool     `json:"showOnlineStatus,omitempty"`
	PublicCardStatSlots *[]string `json:"publicCardStatSlots,omitempty"`
	AvatarFileID        *string   `json:"avatarFileId,omitempty"`
	ClearAvatar         bool      `json:"clearAvatar,omitempty"`
}

type userProfileSettingsResponse struct {
	PublicID                 string             `json:"publicId"`
	Username                 string             `json:"username"`
	Signature                string             `json:"signature"`
	SignatureMaxBytes        int                `json:"signatureMaxBytes"`
	AvatarURL                string             `json:"avatarUrl"`
	ProfileBackgroundURL     string             `json:"profileBackgroundUrl"`
	Timezone                 string             `json:"timezone"`
	MessageReceivePreference *bool              `json:"messageReceivePreference"`
	CanChangeMessageReceive  bool               `json:"canChangeMessageReceive"`
	MessageReceive           bool               `json:"messageReceive"`
	ShowOnlineStatus         bool               `json:"showOnlineStatus"`
	OnlineStatus             publicOnlineStatus `json:"onlineStatus"`
	PublicCardStatSlots      []string           `json:"publicCardStatSlots"`
	CardStatisticOptions     []string           `json:"cardStatisticOptions"`
	CanUpdateAvatar          bool               `json:"canUpdateAvatar"`
	CanUseAnimatedAvatar     bool               `json:"canUseAnimatedAvatar"`
}

func (s *Server) adminProfileConfig(w http.ResponseWriter, r *http.Request) {
	payload := defaultProfileConfig()
	if err := s.readEditableSetting(r.Context(), profileConfigSettingKey, &payload); err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "PROFILE_SETTINGS_UNAVAILABLE", "profile settings are temporarily unavailable", 0, nil)
		return
	}
	writeJSON(w, http.StatusOK, normalizeProfileConfig(payload))
}

func (s *Server) updateProfileConfig(w http.ResponseWriter, r *http.Request) {
	var payload profileConfigPayload
	if err := decodeJSON(r, &payload); err != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	payload = normalizeProfileConfig(payload)
	raw, err := json.Marshal(payload)
	if err != nil {
		writeError(w, http.StatusBadRequest, "用户资料配置格式不正确")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "保存用户资料配置失败")
		return
	}
	defer tx.Rollback(r.Context())
	current := defaultProfileConfig()
	if err = checkEditableSettingTx(r.Context(), tx, profileConfigSettingKey, &current); err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "PROFILE_SETTINGS_UNAVAILABLE", "profile settings are temporarily unavailable", 0, nil)
		return
	}
	_, err = tx.Exec(
		r.Context(),
		`insert into system_settings (key, value, updated_by, updated_at)
		 values ($1, $2::jsonb, $3, now())
		 on conflict (key) do update
		 set value = excluded.value, updated_by = excluded.updated_by, updated_at = now()`,
		profileConfigSettingKey,
		string(raw),
		currentClaims(r).Subject,
	)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "保存用户资料配置失败")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist profile activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "保存用户资料配置失败")
		return
	}
	s.invalidateSettingsCache(r.Context())
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) getUserProfileSettings(w http.ResponseWriter, r *http.Request) {
	settings, err := s.loadUserProfileSettings(r.Context(), currentClaims(r).Subject)
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "PROFILE_SETTINGS_UNAVAILABLE", "暂时无法读取用户设置，请稍后重试", 0, nil)
		return
	}
	writeJSON(w, http.StatusOK, settings)
}

func (s *Server) updateUserProfileSettings(w http.ResponseWriter, r *http.Request) {
	var request userProfileSettingsRequest
	if err := decodeJSON(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	claims := currentClaims(r)
	if !s.validateProfileChange(w, r, &request, claims) {
		return
	}
	var animated bool
	var avatarDigest string
	var checkedAvatar trustedRasterOSSFile
	if request.AvatarFileID != nil {
		var err error
		checkedAvatar, err = resolveTrustedRasterOSSFilePublicID(r.Context(), s.db, *request.AvatarFileID, ossRasterBindingScope{UploaderID: claims.Subject})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, errOSSFileNotBindable) {
				writeError(w, http.StatusBadRequest, "avatar file does not exist")
			} else {
				writeError(w, http.StatusServiceUnavailable, "failed to load avatar file")
			}
			return
		}
		if !isSupportedAvatarImage(checkedAvatar.OriginalName, checkedAvatar.ContentType) {
			writeError(w, http.StatusBadRequest, "头像仅支持 PNG、JPEG、WebP、GIF 或 APNG 图片")
			return
		}
		// Remote animation detection happens before the user row/transaction is
		// locked. The binding is checked again inside the transaction below.
		animated, avatarDigest, err = s.avatarAnimation(r.Context(), checkedAvatar)
		if err != nil {
			writeError(w, http.StatusBadGateway, "无法验证头像文件是否为动态图")
			return
		}
		if animated && !claimsAllow(claims, "user.avatar.animated") {
			writeError(w, http.StatusForbidden, "没有使用动态头像权限")
			return
		}
	}

	ctx := r.Context()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeError(w, 503, "保存用户设置失败")
		return
	}
	defer tx.Rollback(ctx)
	var old profileValues
	var baseRevisionID *int64
	err = tx.QueryRow(ctx, `select profile_revision_id,username,signature,timezone,avatar_file_id,avatar_url,
 (select public_id from oss_files where id=users.avatar_file_id),message_receive_preference,show_online_status,public_card_stat_slots
 from users where id=$1 for update`, claims.Subject).Scan(&baseRevisionID, &old.Username, &old.Signature, &old.Timezone, &old.Avatar, &old.AvatarURL, &old.AvatarPublic, &old.Preference, &old.Show, &old.Slots)
	if err != nil {
		writeError(w, 503, "failed to lock user profile")
		return
	}
	actor, ok := requireCurrentWriteActor(w, r, tx)
	if !ok {
		return
	}
	next := old.apply(request)
	allowed := claimsAllow(actor, "user.message.receive")
	if request.MessageReceive != nil && *request.MessageReceive && !allowed {
		writeAPIError(w, 403, "MESSAGE_RECEIVE_DENIED", "当前权限不允许开启私聊", 0, nil)
		return
	}
	if request.ClearAvatar || request.AvatarFileID != nil {
		if !claimsAllow(actor, "user.avatar.update") || animated && !claimsAllow(actor, "user.avatar.animated") {
			writeError(w, 403, "没有更换该头像的权限")
			return
		}
		if request.AvatarFileID != nil {
			file, e := resolveTrustedRasterOSSFilePublicID(ctx, tx, *request.AvatarFileID, ossRasterBindingScope{UploaderID: claims.Subject})
			if e != nil && !errors.Is(e, pgx.ErrNoRows) && !errors.Is(e, errOSSFileNotBindable) {
				writeError(w, 503, "failed to load avatar")
				return
			}
			if e != nil || file != checkedAvatar {
				writeError(w, 409, "头像文件状态已变化，请重新提交")
				return
			}
			cfg, e := s.ossConfigFromSettingsStrictWithQueryer(ctx, tx)
			if e != nil {
				writeAPIError(w, 503, OSSFailureState(e), "file operations temporarily unavailable", 15, nil)
				return
			}
			if avatarDigest != "" {
				var valid bool
				if err = tx.QueryRow(ctx, `select coalesce(nullif(stored_sha256,''),sha256)=$2 from oss_files where id=$1`, file.ID, avatarDigest).Scan(&valid); err != nil || !valid {
					writeError(w, 409, "头像文件状态已变化")
					return
				}
			}
			next.Avatar = &file.ID
			next.AvatarPublic = &file.PublicID
			next.AvatarURL = ossStoredObjectURL(cfg, file.ObjectKey)
		}
	}
	if reflect.DeepEqual(next, old) {
		skipRequestActivity(r)
		tx.Rollback(ctx)
		s.writeProfileReceipt(w, r, claims.Subject, false)
		return
	}
	messageReceive := receivesMessages(allowed, next.Preference)
	snapshot, marshalErr := json.Marshal(map[string]any{
		"userId": claims.PublicSubject, "username": next.Username, "signature": next.Signature, "avatarUrl": next.AvatarURL,
		"avatarFileId": next.AvatarPublic, "timezone": next.Timezone, "messageReceive": messageReceive, "messageReceivePreference": next.Preference,
		"showOnlineStatus": next.Show, "publicCardStatSlots": next.Slots,
	})
	if marshalErr != nil {
		writeError(w, http.StatusInternalServerError, "failed to encode user profile revision")
		return
	}
	created, createErr := createContentRevisionTx(r.Context(), tx, createContentRevisionParams{
		EntityType: "user", EntityID: claims.Subject,
		AggregateType: "user_profile", AggregateKey: claims.PublicSubject,
		BaseRevision: baseRevisionID, Snapshot: snapshot, Reason: "Update user profile settings",
		ActorID: claims.Subject, Source: "user", Status: "approved",
		Metadata: map[string]any{"userId": claims.Subject}, Request: r,
	})
	if createErr != nil {
		writeError(w, http.StatusInternalServerError, "failed to create user profile revision")
		return
	}

	if !saveProfileValues(w, r, tx, claims.Subject, old, next, created.RevisionID) {
		return
	}
	if err = appendReviewResolutionTx(ctx, tx, created.ChangeRequestID, "approved", claims.Subject, "automatic profile approval", r); err != nil {
		writeError(w, 500, "failed to record user profile revision")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, 500, "failed to persist profile activity")
		return
	}
	if err = tx.Commit(ctx); err != nil {
		writeError(w, 503, "保存用户设置失败")
		return
	}
	s.cache.Delete(ctx, publicUserCardCacheKey(claims.Subject, baseRevisionID))
	s.writeProfileReceipt(w, r, claims.Subject, true)
}
func (s *Server) validateProfileChange(w http.ResponseWriter, r *http.Request, request *userProfileSettingsRequest, claims security.Claims) bool {
	if request.ClearAvatar && request.AvatarFileID != nil {
		writeAPIError(w, 400, "AVATAR_CONFLICT", "不能同时清除和设置头像", 0, nil)
		return false
	}
	if request.Username != nil {
		value := strings.TrimSpace(*request.Username)
		if err := validateUsername(value); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return false
		}
		request.Username = &value
	}
	if request.Signature != nil {
		config, err := s.profileConfigFromSettings(r.Context())
		if err != nil {
			writeAPIError(w, http.StatusServiceUnavailable, "PROFILE_SETTINGS_UNAVAILABLE", "profile settings are temporarily unavailable", 0, nil)
			return false
		}
		value := strings.TrimSpace(*request.Signature)
		if len([]byte(value)) > config.SignatureMaxBytes {
			writeError(w, http.StatusBadRequest, "签名超过最大字节数限制")
			return false
		}
		request.Signature = &value
	}
	if request.Timezone != nil {
		value, normalizeErr := normalizeTimezone(*request.Timezone)
		if normalizeErr != nil {
			writeError(w, http.StatusBadRequest, normalizeErr.Error())
			return false
		}
		request.Timezone = &value
	}
	if request.PublicCardStatSlots != nil {
		values, normalizeErr := normalizePublicCardSlots(*request.PublicCardStatSlots)
		if normalizeErr != nil {
			writeError(w, http.StatusBadRequest, normalizeErr.Error())
			return false
		}
		request.PublicCardStatSlots = &values
	}
	if (request.ClearAvatar || request.AvatarFileID != nil) && !claimsAllow(claims, "user.avatar.update") {
		writeError(w, http.StatusForbidden, "没有更换头像权限")
		return false
	}
	return true
}

type profileValues struct {
	Username, Signature, Timezone, AvatarURL string
	Avatar                                   *int64
	AvatarPublic                             *string
	Preference                               *bool
	Show                                     bool
	Slots                                    []string
}

func (v profileValues) apply(req userProfileSettingsRequest) profileValues {
	if req.Username != nil {
		v.Username = *req.Username
	}
	if req.Signature != nil {
		v.Signature = *req.Signature
	}
	if req.Timezone != nil {
		v.Timezone = *req.Timezone
	}
	if req.MessageReceive != nil {
		v.Preference = req.MessageReceive
	}
	if req.ShowOnlineStatus != nil {
		v.Show = *req.ShowOnlineStatus
	}
	if req.PublicCardStatSlots != nil {
		v.Slots = *req.PublicCardStatSlots
	}
	if req.ClearAvatar {
		v.Avatar = nil
		v.AvatarPublic = nil
		v.AvatarURL = ""
	}
	return v
}
func saveProfileValues(w http.ResponseWriter, r *http.Request, tx pgx.Tx, uid int64, old, v profileValues, revision int64) bool {
	_, err := tx.Exec(r.Context(), `update users set username=$2,signature=$3,timezone=$4,avatar_file_id=$5,avatar_url=$6,
 message_receive_preference=$7,show_online_status=$8,public_card_stat_slots=$9,profile_revision_id=$10,updated_at=now() where id=$1`,
		uid, v.Username, v.Signature, v.Timezone, v.Avatar, v.AvatarURL, v.Preference, v.Show, v.Slots, revision)
	if err != nil {
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == "23505" && (pe.ConstraintName == "uq_users_username_ci" || pe.ConstraintName == "users_username_key") {
			writeError(w, 409, "用户名已被占用")
			return false
		}
		log.Print(database.RedactedError("update user profile", err))
		writeError(w, 503, "保存用户设置失败")
		return false
	}
	if v.Timezone != old.Timezone {
		if _, err = tx.Exec(r.Context(), `insert into user_timezone_changes(user_id,old_timezone,new_timezone) values($1,$2,$3)`, uid, old.Timezone, v.Timezone); err != nil {
			writeError(w, 500, "failed to record user timezone change")
			return false
		}
	}
	return true
}
func receivesMessages(allowed bool, preference *bool) bool {
	return allowed && (preference == nil || *preference)
}
func (s *Server) writeProfileReceipt(w http.ResponseWriter, r *http.Request, uid int64, changed bool) {
	settings, err := s.loadUserProfileSettings(r.Context(), uid)
	if err != nil {
		writeAPIError(w, 503, "PROFILE_SETTINGS_REFRESH_FAILED", "请重新加载用户设置", 0, map[string]any{"committed": changed})
		return
	}
	writeJSON(w, 200, settings)
}
func (s *Server) avatarAnimation(ctx context.Context, file trustedRasterOSSFile) (bool, string, error) {
	if isAnimatedAvatar(file.OriginalName, file.ContentType) {
		return true, "", nil
	}
	if !strings.EqualFold(filepath.Ext(file.OriginalName), ".png") && !strings.HasPrefix(strings.ToLower(file.ContentType), "image/png") {
		return false, "", nil
	}
	var digest string
	var cached *bool
	err := s.db.QueryRow(ctx, `select coalesce(nullif(stored_sha256,''),sha256),case when png_checked_digest=coalesce(nullif(stored_sha256,''),sha256) then png_animated end from oss_files where id=$1 and object_key=$2 and status='active'`, file.ID, file.ObjectKey).Scan(&digest, &cached)
	if err != nil {
		return false, "", err
	}
	if digest == "" {
		return false, "", errOSSFileNotBindable
	}
	if cached != nil {
		return *cached, digest, nil
	}
	value, err := s.isAnimatedAvatarObject(ctx, file.ObjectKey, file.OriginalName, file.ContentType)
	if err != nil {
		return value, digest, err
	}
	tag, err := s.db.Exec(ctx, `update oss_files set png_checked_digest=$2,png_animated=$3 where id=$1 and coalesce(nullif(stored_sha256,''),sha256)=$2 and status='active'`, file.ID, digest, value)
	if err == nil && tag.RowsAffected() != 1 {
		err = errOSSFileNotBindable
	}
	return value, digest, err
}

func (s *Server) loadUserProfileSettings(ctx context.Context, userID int64) (userProfileSettingsResponse, error) {
	var response userProfileSettingsResponse
	if err := s.db.QueryRow(ctx, `select public_id,username,signature,avatar_url,profile_background_url,timezone,show_online_status,
		public_card_stat_slots,message_receive_preference from users where id=$1`, userID).
		Scan(&response.PublicID, &response.Username, &response.Signature, &response.AvatarURL, &response.ProfileBackgroundURL, &response.Timezone, &response.ShowOnlineStatus, &response.PublicCardStatSlots, &response.MessageReceivePreference); err != nil {
		return response, err
	}
	ossCfg := s.ossConfigFromSettings(ctx)
	images, err := s.resolveStoredOSSImageURLsWithConfig(ctx, ossCfg, []string{response.AvatarURL, response.ProfileBackgroundURL})
	if err != nil {
		return response, err
	}
	response.AvatarURL, response.ProfileBackgroundURL = images[0], images[1]
	config, err := s.profileConfigFromSettings(ctx)
	if err != nil {
		return response, err
	}
	response.SignatureMaxBytes = config.SignatureMaxBytes
	onlineActive := response.ShowOnlineStatus && s.cache.UsersOnline(ctx, []int64{userID}, time.Now(), s.cache.Config().PresenceTTL)[userID]
	response.OnlineStatus = mapPublicOnlineVisibility(response.ShowOnlineStatus, onlineActive)
	response.CardStatisticOptions = append([]string(nil), publicCardStatisticOptionKeys...)
	_, permissions, err := s.resolveUserRootPermissions(ctx, userID)
	if err != nil {
		return response, err
	}
	response.CanChangeMessageReceive = permissionRulesAllow(permissions, "user.message.receive")
	response.MessageReceive = receivesMessages(response.CanChangeMessageReceive, response.MessageReceivePreference)
	response.CanUpdateAvatar = permissionRulesAllow(permissions, "user.avatar.update")
	response.CanUseAnimatedAvatar = permissionRulesAllow(permissions, "user.avatar.animated")
	return response, nil
}

func (s *Server) profileConfigFromSettings(ctx context.Context) (profileConfigPayload, error) {
	payload := defaultProfileConfig()
	raw, err := s.loadCachedPublicSetting(ctx, profileConfigSettingKey)
	if err = decodeOptionalSetting(raw, err, profileConfigSettingKey, &payload); err != nil {
		return profileConfigPayload{}, err
	}
	return normalizeProfileConfig(payload), nil
}

func defaultProfileConfig() profileConfigPayload {
	return profileConfigPayload{SignatureMaxBytes: 256}
}

func normalizeProfileConfig(payload profileConfigPayload) profileConfigPayload {
	if payload.SignatureMaxBytes <= 0 {
		payload.SignatureMaxBytes = 256
	}
	if payload.SignatureMaxBytes > 4096 {
		payload.SignatureMaxBytes = 4096
	}
	return payload
}

func isSupportedAvatarImage(name string, contentType string) bool {
	extension := strings.ToLower(filepath.Ext(name))
	contentType = strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	switch extension {
	case ".png", ".jpg", ".jpeg", ".webp", ".gif", ".apng":
	default:
		return false
	}
	return strings.HasPrefix(contentType, "image/") && contentType != "image/svg+xml"
}

func isAnimatedAvatar(name string, contentType string) bool {
	extension := strings.ToLower(filepath.Ext(name))
	contentType = strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	return extension == ".gif" || extension == ".apng" || contentType == "image/gif" || contentType == "image/apng"
}

func (s *Server) isAnimatedAvatarObject(ctx context.Context, objectKey string, name string, contentType string) (bool, error) {
	if isAnimatedAvatar(name, contentType) {
		return true, nil
	}
	extension := strings.ToLower(filepath.Ext(name))
	contentType = strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	if extension != ".png" && contentType != "image/png" {
		return false, nil
	}
	client, cfg, err := s.ossClient(ctx)
	if err != nil {
		return false, err
	}
	result, err := client.GetObject(ctx, &aliyunoss.GetObjectRequest{
		Bucket: aliyunoss.Ptr(cfg.Bucket),
		Key:    aliyunoss.Ptr(objectKey),
	})
	if err != nil {
		return false, err
	}
	defer result.Body.Close()
	return readAPNGAnimationControl(io.LimitReader(result.Body, 1<<20))
}

func readAPNGAnimationControl(reader io.Reader) (bool, error) {
	signature := make([]byte, 8)
	if _, err := io.ReadFull(reader, signature); err != nil {
		return false, err
	}
	want := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}
	if string(signature) != string(want) {
		return false, fmt.Errorf("invalid PNG signature")
	}
	for {
		var length uint32
		if err := binary.Read(reader, binary.BigEndian, &length); err != nil {
			return false, err
		}
		chunkType := make([]byte, 4)
		if _, err := io.ReadFull(reader, chunkType); err != nil {
			return false, err
		}
		switch string(chunkType) {
		case "acTL":
			return true, nil
		case "IDAT", "IEND":
			return false, nil
		}
		if _, err := io.CopyN(io.Discard, reader, int64(length)+4); err != nil {
			return false, err
		}
	}
}

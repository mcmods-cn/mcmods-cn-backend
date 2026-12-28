package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/text/language"

	"mcmods-cn-backend/internal/activity"
	"mcmods-cn-backend/internal/catalogpolicy"
	"mcmods-cn-backend/internal/database"
	"mcmods-cn-backend/internal/security"
	"mcmods-cn-backend/internal/serverprobe"
)

const (
	serverSettingsKey          = "server_catalog"
	maxServerBodyMarkdownBytes = 100_000
	maxServerProofTextBytes    = 10_000
)

type serverCatalogSettings struct {
	MaxProofFiles      int   `json:"maxProofFiles"`
	MaxProofTotalBytes int64 `json:"maxProofTotalBytes"`
	NameMaxLength      int   `json:"nameMaxLength"`
	SummaryMaxLength   int   `json:"summaryMaxLength"`
	HistoryDays        int   `json:"historyDays"`
}

type serverSubmissionSettings struct {
	serverCatalogSettings
	ReviewRequired bool `json:"reviewRequired"`
}

type createServerLinkRequest struct {
	Kind  string `json:"kind"`
	Label string `json:"label"`
	URL   string `json:"url"`
}

type createServerModRequest struct {
	ID      string `json:"id"`
	Version string `json:"version"`
}

type trustedServerModEvidence struct {
	ID         string
	Version    string
	Source     string
	Confidence string
}

type serverProfile struct {
	Name              string                    `json:"name"`
	ShortDescription  string                    `json:"shortDescription"`
	BodyMarkdown      string                    `json:"bodyMarkdown"`
	MinecraftVersions []string                  `json:"minecraftVersions"`
	DedicatedClient   bool                      `json:"dedicatedClient"`
	Languages         []string                  `json:"languages"`
	PrimaryTag        string                    `json:"primaryTag"`
	HasWhitelist      bool                      `json:"hasWhitelist"`
	OnlineMode        bool                      `json:"onlineMode"`
	Links             []createServerLinkRequest `json:"links"`
	Mods              []createServerModRequest  `json:"declaredMods"`
}

type createMinecraftServerRequest struct {
	serverProfile
	Address      string   `json:"address"`
	ProofText    string   `json:"proofText"`
	ProofFileIDs []string `json:"proofFileIds"`
}

type minecraftServerProbeFunc func(context.Context, string) (serverprobe.Result, error)

func (s *Server) probeMinecraftServerForSubmission(ctx context.Context, address string) (serverprobe.Result, error) {
	if s.serverProbe != nil {
		return s.serverProbe(ctx, address)
	}
	return serverprobe.Probe(ctx, address)
}

type updateMinecraftServerRequest struct {
	serverProfile
	BaseProfileVersion int64 `json:"baseProfileVersion"`
}

type minecraftServerListItem struct {
	ID                string     `json:"id"`
	Name              string     `json:"name"`
	ShortDescription  string     `json:"shortDescription"`
	IconURL           string     `json:"iconUrl,omitempty"`
	Modded            bool       `json:"modded"`
	Loader            string     `json:"loader,omitempty"`
	Languages         []string   `json:"languages"`
	PrimaryTag        string     `json:"primaryTag"`
	MinecraftVersions []string   `json:"minecraftVersions"`
	Online            bool       `json:"online"`
	LatencyMS         *int       `json:"latencyMs,omitempty"`
	PlayersOnline     *int       `json:"playersOnline"`
	PlayersMax        *int       `json:"playersMax"`
	LastCheckedAt     *time.Time `json:"lastCheckedAt,omitempty"`
}

type minecraftServerLink struct {
	Kind  string `json:"kind"`
	Label string `json:"label"`
	URL   string `json:"url"`
}

type minecraftServerMod struct {
	ID          string `json:"id"`
	Version     string `json:"version,omitempty"`
	Source      string `json:"source"`
	Confidence  string `json:"confidence"`
	Resolved    bool   `json:"resolved"`
	ModPublicID string `json:"modPublicId,omitempty"`
	ModID       string `json:"modId,omitempty"`
	ModName     string `json:"modName,omitempty"`
	ModSlug     string `json:"modSlug,omitempty"`
	IconURL     string `json:"iconUrl,omitempty"`
}

type minecraftServerDetail struct {
	ModPage        collectionWindow         `json:"modPage"`
	DetectedMods   []minecraftServerMod     `json:"detectedMods"`
	ProfileVersion int64                    `json:"profileVersion"`
	LastCompleteAt *time.Time               `json:"lastCompleteAt,omitempty"`
	DeclaredMods   []createServerModRequest `json:"declaredMods"`
	minecraftServerListItem
	Address          string                `json:"address"`
	BodyMarkdown     string                `json:"bodyMarkdown"`
	DedicatedClient  bool                  `json:"dedicatedClient"`
	HasWhitelist     bool                  `json:"hasWhitelist"`
	OnlineMode       bool                  `json:"onlineMode"`
	MOTD             string                `json:"motd"`
	MinecraftVersion string                `json:"minecraftVersion"`
	Protocol         *int                  `json:"protocol,omitempty"`
	ModListComplete  bool                  `json:"modListComplete"`
	Links            []minecraftServerLink `json:"links"`
	Mods             []minecraftServerMod  `json:"mods"`
	ReviewStatus     string                `json:"reviewStatus"`
	CreatedAt        time.Time             `json:"createdAt"`
	UpdatedAt        time.Time             `json:"updatedAt"`
	CanEdit          bool                  `json:"canEdit"`
}

func defaultServerCatalogSettings() serverCatalogSettings {
	return serverCatalogSettings{
		MaxProofFiles:      5,
		MaxProofTotalBytes: 10 << 20,
		NameMaxLength:      80,
		SummaryMaxLength:   240,
		HistoryDays:        90,
	}
}

func loadServerCatalogSettings(ctx context.Context, query revisionQuery) (serverCatalogSettings, error) {
	settings := defaultServerCatalogSettings()
	var raw []byte
	err := query.QueryRow(ctx, `select value from system_settings where key=$1`, serverSettingsKey).Scan(&raw)
	if err = decodeOptionalSetting(raw, err, serverSettingsKey, &settings); err != nil {
		return serverCatalogSettings{}, err
	}
	if !settings.valid() {
		return serverCatalogSettings{}, errors.New("stored server settings are outside supported ranges")
	}
	return settings, nil
}

func (settings serverCatalogSettings) valid() bool {
	return settings.MaxProofFiles >= 1 && settings.MaxProofFiles <= 20 &&
		settings.MaxProofTotalBytes >= 1<<20 && settings.MaxProofTotalBytes <= 100<<20 &&
		settings.NameMaxLength >= 20 && settings.NameMaxLength <= database.MinecraftServerNameLimit &&
		settings.SummaryMaxLength >= 80 && settings.SummaryMaxLength <= database.MinecraftServerSummaryLimit &&
		settings.HistoryDays >= 7 && settings.HistoryDays <= 90
}

func writeServerSettingsUnavailable(w http.ResponseWriter) {
	writeAPIError(w, http.StatusServiceUnavailable, "SERVER_SETTINGS_UNAVAILABLE", "服务器设置暂时无法读取", 0, nil)
}

func serverCreationReviewRequired(r *http.Request, db reviewConfigQueryRower, claims security.Claims) bool {
	if antiAbuseModerationRequired(r) {
		return true
	}
	return loadReviewConfig(r.Context(), db).ServerCreate &&
		!claimsAllow(claims, "server.create.no-review") &&
		!claimsAllow(claims, "admin.*")
}

func (s *Server) publicServerSettings(w http.ResponseWriter, r *http.Request) {
	settings, err := loadServerCatalogSettings(r.Context(), s.db)
	if err != nil {
		writeServerSettingsUnavailable(w)
		return
	}
	writeJSON(w, http.StatusOK, serverSubmissionSettings{
		serverCatalogSettings: settings,
		ReviewRequired:        serverCreationReviewRequired(r, s.db, currentClaims(r)),
	})
}

func (s *Server) adminServerSettings(w http.ResponseWriter, r *http.Request) {
	if isHTTPRead(r) {
		settings, err := loadServerCatalogSettings(r.Context(), s.db)
		if err != nil {
			writeServerSettingsUnavailable(w)
			return
		}
		writeJSON(w, http.StatusOK, settings)
		return
	}
	var request serverCatalogSettings
	if decodeJSON(r, &request) != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	if !request.valid() {
		writeError(w, http.StatusBadRequest, "服务器设置超出允许范围")
		return
	}
	ctx := r.Context()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "保存服务器设置失败")
		return
	}
	defer tx.Rollback(ctx)
	current := defaultServerCatalogSettings()
	if err = checkEditableSettingTx(ctx, tx, serverSettingsKey, &current); err != nil || !current.valid() {
		writeServerSettingsUnavailable(w)
		return
	}
	raw, _ := json.Marshal(request)
	if _, err = tx.Exec(ctx, `insert into system_settings(key,value,updated_by,updated_at)
		values($1,$2::jsonb,$3,now()) on conflict(key) do update
		set value=excluded.value,updated_by=excluded.updated_by,updated_at=now()`,
		serverSettingsKey, string(raw), currentClaims(r).Subject); err != nil {
		writeError(w, http.StatusInternalServerError, "保存服务器设置失败")
		return
	}
	if err = tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "保存服务器设置失败")
		return
	}
	writeJSON(w, http.StatusOK, request)
}

func (s *Server) probeMinecraftServer(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Address string `json:"address"`
	}
	if decodeJSON(r, &request) != nil {
		writeError(w, http.StatusBadRequest, "请填写服务器地址")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	r = r.WithContext(ctx)
	result, err := serverprobe.ProbeWithOptions(ctx, request.Address, true)
	if errors.Is(err, serverprobe.ErrDestinationPolicy) {
		writeAPIError(w, 422, "SERVER_DESTINATION_POLICY", "仅支持公网 TCP 25565", 0, nil)
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "无法连接服务器："+err.Error())
		return
	}
	var existingID string
	err = s.db.QueryRow(r.Context(), `select public_id from minecraft_servers
		where normalized_address=$1 and review_status in ('pending','approved') limit 1`,
		result.NormalizedAddress).Scan(&existingID)
	if err == nil {
		writeError(w, http.StatusConflict, "该服务器地址已经收录或正在审核（编号："+existingID+"）")
		return
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusInternalServerError, "检查重复服务器失败")
		return
	}
	skipRequestActivity(r)
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) createMinecraftServer(w http.ResponseWriter, r *http.Request) {
	var request createMinecraftServerRequest
	if decodeJSON(r, &request) != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	settings, err := loadServerCatalogSettings(r.Context(), s.db)
	if err != nil {
		writeServerSettingsUnavailable(w)
		return
	}
	claims := currentClaims(r)
	reviewRequired := serverCreationReviewRequired(r, s.db, claims)
	if err := normalizeAndValidateServerRequest(&request, settings, reviewRequired); err != nil {
		var field *projectFieldError
		if errors.As(err, &field) {
			writeAPIError(w, 400, "INVALID_SERVER_PROOF", field.Message, 0, map[string]string{"field": field.Path})
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Re-probe on submission. This avoids accepting a stale or forged result
	// from step one and guarantees that only reachable servers enter review.
	probe, err := s.probeMinecraftServerForSubmission(r.Context(), request.Address)
	if errors.Is(err, serverprobe.ErrDestinationPolicy) {
		writeAPIError(w, 422, "SERVER_DESTINATION_POLICY", "仅支持公网 TCP 25565", 0, nil)
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "提交前无法再次连接服务器："+err.Error())
		return
	}
	reviewStatus := "approved"
	if reviewRequired {
		reviewStatus = "pending"
	}

	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "创建服务器提交失败")
		return
	}
	defer tx.Rollback(r.Context())
	claims, active := requireCurrentWriteActor(w, r, tx)
	if !active {
		return
	}
	if !claimsAllow(claims, "server.create") {
		writeError(w, http.StatusForbidden, "permission denied")
		return
	}
	if reviewRequired != serverCreationReviewRequired(r, tx, claims) {
		writeAPIError(w, http.StatusConflict, "SERVER_REVIEW_REQUIREMENT_CHANGED", "服务器审核要求已更改，请核对证明材料后重新提交", 0, nil)
		return
	}
	if !validateServerVersions(w, r, tx, request.MinecraftVersions) {
		return
	}
	proofFiles := make([]reviewAttachmentFile, 0)
	if reviewRequired {
		proofFiles, err = resolveServerProofFiles(r.Context(), tx, claims.Subject, request.ProofFileIDs, settings)
		if err != nil {
			if errors.Is(err, errServerProofStorage) {
				log.Printf("server proof lookup request=%q: %v", r.Header.Get("X-Request-ID"), err)
				writeAPIError(w, 503, "SERVER_PROOF_UNAVAILABLE", "读取证明附件失败，请重试", 1, nil)
			} else {
				writeAPIError(w, 400, "INVALID_SERVER_PROOF", err.Error(), 0, map[string]any{"field": "proofFileIds"})
			}
			return
		}
	}
	icon, err := bindServerIcon(r.Context(), tx, probe.IconDataURI, "")
	if err != nil {
		writeError(w, 500, "保存服务器图标失败")
		return
	}
	hash := sha256.Sum256([]byte(probe.NormalizedAddress))
	suffix, randomErr := secureHex(12)
	if randomErr != nil {
		writeError(w, 503, "random source unavailable")
		return
	}
	slug := "server-" + hex.EncodeToString(hash[:6]) + "-" + suffix
	var serverID int64
	var publicID string
	playersOnline, playersMax := probe.PlayerSample()
	err = tx.QueryRow(r.Context(), `insert into minecraft_servers(
		slug,address,normalized_address,handshake_host,connect_host,connect_port,
		name,short_description,body_markdown,minecraft_versions,dedicated_client,languages,
		primary_tag,has_whitelist,online_mode,icon_digest,modded,loader,mod_list_complete,
		review_status,proof_text,submitted_by,last_online,last_latency_ms,last_players_online,
		last_players_max,last_motd,last_minecraft_version,last_protocol,last_checked_at,
		last_error,next_probe_at,published_at,last_complete_at,detected_modded
	) values($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,
		$20,$21,$22,true,$23,$24,$25,$26,$27,$28,now(),'',now()+interval '5 minutes',
		case when $20='approved' then now() else null end,case when $19 then now() end,$29)
		returning id,public_id`,
		slug, strings.TrimSpace(request.Address), probe.NormalizedAddress, probe.HandshakeHost,
		probe.ConnectHost, probe.ConnectPort, request.Name, request.ShortDescription,
		request.BodyMarkdown, request.MinecraftVersions, request.DedicatedClient,
		request.Languages, request.PrimaryTag, request.HasWhitelist, request.OnlineMode,
		icon, probe.Modded || len(request.Mods) > 0 || len(probe.Mods) > 0,
		probe.Loader, probe.ModListComplete, reviewStatus, request.ProofText, claims.Subject,
		probe.LatencyMS, playersOnline, playersMax, probe.MOTD,
		probe.MinecraftVersion, probe.Protocol, probe.Modded || len(probe.Mods) > 0,
	).Scan(&serverID, &publicID)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "normalized_address") ||
			strings.Contains(strings.ToLower(err.Error()), "unique") {
			writeError(w, http.StatusConflict, "该服务器地址已经收录或正在审核")
		} else {
			writeError(w, http.StatusInternalServerError, "保存服务器失败")
		}
		return
	}
	if err = writeServerLinks(r.Context(), tx, serverID, request.Links); err != nil {
		writeError(w, 500, "保存服务器链接失败")
		return
	}
	mods := mergeServerModRequests(probe.Mods, request.Mods)
	if err = insertMinecraftServerMods(r.Context(), tx, serverID, mods); err != nil {
		log.Printf("save minecraft server mods failed: server_id=%d public_id=%s mod_count=%d: %v",
			serverID, publicID, len(mods), err)
		writeError(w, http.StatusInternalServerError, "保存服务器模组列表失败")
		return
	}
	for index, file := range proofFiles {
		if _, err = tx.Exec(r.Context(), `insert into minecraft_server_proof_files(server_id,oss_file_id,display_order)
			values($1,$2,$3)`, serverID, file.InternalID, index); err != nil {
			writeError(w, http.StatusInternalServerError, "保存证明附件失败")
			return
		}
	}
	if err = saveServerProfileRevision(r.Context(), tx, serverID, 1, claims.Subject, request.serverProfile); err != nil {
		writeError(w, 500, "保存服务器修订失败")
		return
	}

	if _, err = tx.Exec(r.Context(), `insert into minecraft_server_status_samples(
		server_id,online,latency_ms,players_online,players_max,minecraft_version,protocol
	) values($1,true,$2,$3,$4,$5,$6)`, serverID, probe.LatencyMS, playersOnline, playersMax, probe.MinecraftVersion, probe.Protocol); err != nil {
		writeError(w, http.StatusInternalServerError, "保存服务器状态失败")
		return
	}
	if err = activity.EnqueueDurableTx(r.Context(), tx, activity.Event{UserID: claims.Subject, ActionID: activity.ActionCreate,
		ObjectTypeID: activity.ObjectServer, ObjectEntityType: "minecraft_server", ObjectInternalID: serverID, MarkdownAddedBytes: len(request.BodyMarkdown)}); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist server activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "提交服务器失败")
		return
	}
	skipRequestActivity(r)
	writeJSON(w, http.StatusCreated, map[string]any{
		"attachmentCount": len(proofFiles), "profileVersion": 1, "id": publicID, "reviewStatus": reviewStatus, "published": reviewStatus == "approved",
	})
}

func (s *Server) updateMinecraftServer(w http.ResponseWriter, r *http.Request) {
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("serverId")))
	if !validCatalogPublicID(publicID) {
		writeError(w, http.StatusBadRequest, "服务器编号不正确")
		return
	}
	var request updateMinecraftServerRequest
	if decodeJSON(r, &request) != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	settings, err := loadServerCatalogSettings(r.Context(), s.db)
	if err != nil {
		writeServerSettingsUnavailable(w)
		return
	}
	if err := normalizeAndValidateServerUpdateRequest(&request, settings); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "更新服务器失败")
		return
	}
	defer tx.Rollback(r.Context())

	var serverID int64
	var previousBody, reviewStatus string
	var version int64
	var previous serverProfile
	err = tx.QueryRow(r.Context(), `select server.id,server.body_markdown,server.review_status,server.profile_version,`+serverProfileSQL+` from minecraft_servers server where public_id=$1 for update`, publicID).Scan(&serverID, &previousBody, &reviewStatus, &version, &previous)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "服务器不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取服务器失败")
		return
	}
	claims, active := requireCurrentWriteActor(w, r, tx)
	if !active {
		return
	}
	if !canEditServer(claims, publicID) {
		writeError(w, 403, "没有编辑这个服务器的权限")
		return
	}
	if request.BaseProfileVersion < 1 {
		writeError(w, 400, "请提供服务器资料版本")
		return
	}
	if version != request.BaseProfileVersion {
		writeAPIError(w, 409, "SERVER_PROFILE_CHANGED", "服务器资料已更新，请合并后重试", 0, map[string]any{"profileVersion": version, "current": previous})
		return
	}
	if !validateServerVersions(w, r, tx, request.MinecraftVersions) {
		return
	}
	if err = saveServerProfileRevision(r.Context(), tx, serverID, version, 0, previous); err != nil {
		writeError(w, 500, "保存服务器修订失败")
		return
	}
	if _, err = tx.Exec(r.Context(), `update minecraft_servers set
		name=$2,short_description=$3,body_markdown=$4,minecraft_versions=$5,
		dedicated_client=$6,languages=$7,primary_tag=$8,has_whitelist=$9,
		online_mode=$10,modded=detected_modded or $11,profile_version=profile_version+1,updated_at=now()
		where id=$1`, serverID, request.Name, request.ShortDescription, request.BodyMarkdown,
		request.MinecraftVersions, request.DedicatedClient, request.Languages,
		request.PrimaryTag, request.HasWhitelist, request.OnlineMode,
		len(request.Mods) > 0); err != nil {
		writeError(w, http.StatusInternalServerError, "保存服务器资料失败")
		return
	}
	if err = writeServerLinks(r.Context(), tx, serverID, request.Links); err != nil {
		writeError(w, 500, "保存服务器链接失败")
		return
	}
	if err = replaceMinecraftServerDeclarations(r.Context(), tx, serverID, request.Mods); err != nil {
		log.Printf("update minecraft server mods failed: server_id=%d public_id=%s mod_count=%d: %v",
			serverID, publicID, len(request.Mods), err)
		writeError(w, http.StatusInternalServerError, "保存服务器模组列表失败")
		return
	}
	version++
	if err = saveServerProfileRevision(r.Context(), tx, serverID, version, claims.Subject, request.serverProfile); err != nil {
		writeError(w, 500, "保存服务器修订失败")
		return
	}
	if reviewStatus == "approved" {
		var routeID int64
		err = tx.QueryRow(r.Context(), `select id from public_routes where entity_type='minecraft_server' and internal_id=$1`, serverID).Scan(&routeID)
		if err == nil {
			err = enqueueProjectUpdateEventTx(r.Context(), tx, routeID, 0, claims.Subject, "content_updated", []string{"project_details"}, fmt.Sprintf("server-profile:%d:%d", serverID, version))
		}
		if err != nil {
			writeError(w, 500, "保存服务器更新事件失败")
			return
		}
	}
	addedBytes, deletedBytes := activity.MarkdownDeltaBytes(previousBody, request.BodyMarkdown)
	if err = activity.EnqueueDurableTx(r.Context(), tx, activity.Event{UserID: claims.Subject, ActionID: activity.ActionEdit,
		ObjectTypeID: activity.ObjectServer, ObjectEntityType: "minecraft_server", ObjectInternalID: serverID,
		MarkdownAddedBytes: addedBytes, MarkdownDeletedBytes: deletedBytes}); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist server activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "更新服务器失败")
		return
	}
	skipRequestActivity(r)
	writeJSON(w, http.StatusOK, map[string]any{"id": publicID, "profileVersion": version})
}

func normalizeAndValidateServerUpdateRequest(request *updateMinecraftServerRequest, settings serverCatalogSettings) error {
	return normalizeServerProfile(&request.serverProfile, settings)
}

func normalizeAndValidateServerRequest(request *createMinecraftServerRequest, settings serverCatalogSettings, proofRequired bool) error {
	request.Address = strings.TrimSpace(request.Address)
	if request.Address == "" {
		return errors.New("服务器地址不能为空")
	}
	request.ProofText = strings.TrimSpace(request.ProofText)
	if proofRequired {
		if request.ProofText == "" {
			return fieldError("proofText", "请填写有效的服主或管理成员证明说明")
		}
		if len(request.ProofText) > maxServerProofTextBytes {
			return fieldError("proofText", fmt.Sprintf("服主或管理成员证明说明不能超过 %d 个 UTF-8 字节", maxServerProofTextBytes))
		}
		ids, err := proofPublicIDs(request.ProofFileIDs)
		if err != nil {
			return fieldError("proofFileIds", err.Error())
		}
		request.ProofFileIDs = ids
		if len(ids) == 0 {
			return fieldError("proofFileIds", "请至少上传一份证明附件")
		}
	} else {
		request.ProofText = ""
		request.ProofFileIDs = nil
	}

	return normalizeServerProfile(&request.serverProfile, settings)
}

func normalizeServerProfile(request *serverProfile, settings serverCatalogSettings) error {
	request.Name = strings.TrimSpace(request.Name)
	request.ShortDescription = strings.TrimSpace(request.ShortDescription)
	request.BodyMarkdown = strings.TrimSpace(request.BodyMarkdown)
	request.PrimaryTag = strings.ToLower(strings.TrimSpace(request.PrimaryTag))
	for i, lang := range request.Languages {
		// Only locale identifiers belong in the directory filter. Extensions
		// and private-use subtags would create separate entries for one language.
		if tag, err := language.Parse(normalizeContentLocale(lang)); err != nil || len(tag.Extensions()) != 0 || !validContentLocaleTag(lang) {
			return fmt.Errorf("languages[%d] 语言码无效", i)
		}
		request.Languages[i] = normalizeContentLocale(lang)
	}
	request.MinecraftVersions = uniqueTrimmed(request.MinecraftVersions, 33)
	request.Languages = uniqueTrimmed(request.Languages, 17)
	if len(request.MinecraftVersions) > 32 || len(request.Languages) > 16 {
		return errors.New("服务器最多支持 32 个版本和 16 种语言")
	}
	if request.Name == "" || len([]rune(request.Name)) > settings.NameMaxLength {
		return fmt.Errorf("服务器名称不能为空且不能超过 %d 个字符", settings.NameMaxLength)
	}
	if len([]rune(request.ShortDescription)) > settings.SummaryMaxLength {
		return fmt.Errorf("列表简介不能超过 %d 个字符", settings.SummaryMaxLength)
	}
	if len(request.BodyMarkdown) > maxServerBodyMarkdownBytes {
		return fmt.Errorf("正文介绍不能超过 %d 个 UTF-8 字节", maxServerBodyMarkdownBytes)
	}
	if len(request.MinecraftVersions) == 0 || len(request.Languages) == 0 {
		return errors.New("请选择至少一个 Minecraft 版本和服务器语言")
	}
	switch request.PrimaryTag {
	case "survival", "casual", "adventure", "creative", "war", "rpg", "minigame", "technology":
	default:
		return errors.New("请选择有效的服务器主标签")
	}
	if len(request.Links) > 12 || len(request.Mods) > 4096 {
		return errors.New("服务器链接或模组数量过多")
	}
	links := make([]createServerLinkRequest, 0, len(request.Links))
	for _, link := range request.Links {
		link.Kind = strings.ToLower(strings.TrimSpace(link.Kind))
		link.Label = strings.TrimSpace(link.Label)
		link.URL = strings.TrimSpace(link.URL)
		switch link.Kind {
		case "website", "forum", "discord", "qq", "bilibili", "other":
		default:
			return errors.New("服务器链接类型不正确")
		}
		if !validHTTPURL(link.URL) || len(link.Label) > 60 {
			return errors.New("服务器链接格式不正确")
		}
		links = append(links, link)
	}
	request.Links = links
	for i, m := range request.Mods {
		if catalogpolicy.NormalizeModIdentifier(m.ID) == "" || strings.ContainsRune(m.Version, 0) || len(m.Version) > 256 {
			return fmt.Errorf("declaredMods[%d] 模组声明无效", i)
		}
	}
	request.Mods = normalizeDeclaredServerMods(request.Mods)
	return nil
}

func resolveServerProofFiles(ctx context.Context, tx pgx.Tx, userID int64, publicIDs []string, settings serverCatalogSettings) ([]reviewAttachmentFile, error) {
	publicIDs, err := proofPublicIDs(publicIDs)
	if err != nil {
		return nil, err
	}
	if len(publicIDs) < 1 || len(publicIDs) > settings.MaxProofFiles {
		return nil, fmt.Errorf("证明附件需要 1–%d 个", settings.MaxProofFiles)
	}
	files := make([]reviewAttachmentFile, 0, len(publicIDs))
	var total int64
	for _, publicID := range publicIDs {
		file, err := lookupReviewAttachment(ctx, tx, reviewAttachmentLookup{
			Kind: reviewAttachmentByUploader, UploaderID: userID,
		}, publicID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errors.New("证明附件不存在或不属于当前用户")
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errServerProofStorage, err)
		}
		total += file.SizeBytes
		files = append(files, file)
	}
	if total > settings.MaxProofTotalBytes {
		return nil, fmt.Errorf("证明附件总大小不能超过 %.1f MB", float64(settings.MaxProofTotalBytes)/(1<<20))
	}
	return files, nil
}

func normalizeDeclaredServerMods(mods []createServerModRequest) []createServerModRequest {
	result := make([]createServerModRequest, 0, len(mods))
	seen := make(map[string]struct{}, len(mods))
	for _, mod := range mods {
		mod.ID = catalogpolicy.NormalizeModIdentifier(mod.ID)
		if mod.ID == "" {
			continue
		}
		mod.Version = strings.TrimSpace(mod.Version)
		if _, exists := seen[mod.ID]; exists {
			continue
		}
		seen[mod.ID] = struct{}{}
		result = append(result, mod)
	}
	return result
}

func mergeServerModRequests(detected []serverprobe.Mod, declared []createServerModRequest) []trustedServerModEvidence {
	trusted := make([]trustedServerModEvidence, 0, len(detected))
	for _, mod := range detected {
		trusted = append(trusted, trustedServerModEvidence{
			ID: mod.ID, Version: mod.Version, Source: mod.Source, Confidence: mod.Confidence,
		})
	}
	return mergeTrustedServerModEvidence(trusted, declared)
}

func mergeTrustedServerModEvidence(trusted []trustedServerModEvidence, declared []createServerModRequest) []trustedServerModEvidence {
	result := make([]trustedServerModEvidence, 0, len(trusted)+len(declared))
	byIdentityAndSource := make(map[string]int, len(trusted)+len(declared))
	rank := map[string]int{"exact": 4, "high": 3, "inferred": 2, "declared": 1}
	appendMod := func(mod trustedServerModEvidence) {
		mod.ID = catalogpolicy.NormalizeModIdentifier(mod.ID)
		if mod.ID == "" {
			return
		}
		mod.Version = strings.TrimSpace(mod.Version)
		switch mod.Source {
		case "manual":
			mod.Confidence = "declared"
		case "forge_status", "configuration", "agent":
			switch mod.Confidence {
			case "exact", "high", "inferred":
			default:
				mod.Confidence = "inferred"
			}
		default:
			return
		}
		key := mod.ID + "\x00" + mod.Source
		if index, exists := byIdentityAndSource[key]; exists {
			previous := result[index]
			// Even two readings from the same source must retain their own version.
			if rank[mod.Confidence] > rank[previous.Confidence] ||
				mod.Confidence == previous.Confidence && mod.Version != "" {
				result[index] = mod
			}
			return
		}
		byIdentityAndSource[key] = len(result)
		result = append(result, mod)
	}
	for _, mod := range trusted {
		appendMod(mod)
	}
	for _, mod := range declared {
		appendMod(trustedServerModEvidence{ID: mod.ID, Version: mod.Version, Source: "manual", Confidence: "declared"})
	}
	return result
}

func insertMinecraftServerMods(ctx context.Context, tx pgx.Tx, serverID int64, mods []trustedServerModEvidence) error {
	mods = mergeTrustedServerModEvidence(mods, nil)
	if len(mods) == 0 {
		return nil
	}
	modIDs := make([]string, 0, len(mods))
	seenModIDs := make(map[string]struct{}, len(mods))
	versions := make([]string, 0, len(mods))
	sources := make([]string, 0, len(mods))
	confidences := make([]string, 0, len(mods))
	for _, mod := range mods {
		if _, exists := seenModIDs[mod.ID]; !exists {
			seenModIDs[mod.ID] = struct{}{}
			modIDs = append(modIDs, mod.ID)
		}
		versions = append(versions, mod.Version)
		sources = append(sources, mod.Source)
		confidences = append(confidences, mod.Confidence)
	}
	rows, err := tx.Query(ctx, `insert into minecraft_server_mods(
		server_id,mod_id,raw_mod_id
	)
	select $1,resolved.mod_id,input.raw_mod_id
	from unnest($2::text[]) as input(raw_mod_id)
	left join lateral (
		select mod.id mod_id
		from mod_identifiers identifier join mods mod on mod.id=identifier.mod_id
		where lower(identifier.identifier)=input.raw_mod_id and mod.review_status='approved'
		order by mod.id limit 1
	) resolved on true
	on conflict(server_id,raw_mod_id) do update set
		mod_id=excluded.mod_id where minecraft_server_mods.mod_id is distinct from excluded.mod_id
 returning id,raw_mod_id,mod_id`, serverID, modIDs)
	if err != nil {
		return err
	}
	rowIDs := make([]int64, 0, len(mods))
	unresolvedRowIDs := make([]int64, 0, len(mods))
	unresolvedModIDs := make([]string, 0, len(mods))
	for rows.Next() {
		var rowID int64
		var rawModID string
		var resolvedModID *int64
		if err = rows.Scan(&rowID, &rawModID, &resolvedModID); err != nil {
			rows.Close()
			return err
		}
		rowIDs = append(rowIDs, rowID)
		if resolvedModID == nil {
			unresolvedRowIDs = append(unresolvedRowIDs, rowID)
			unresolvedModIDs = append(unresolvedModIDs, rawModID)
		}
	}
	if err = finishRows(rows); err != nil {
		return err
	}
	evidenceModIDs := make([]string, 0, len(mods))
	for _, mod := range mods {
		evidenceModIDs = append(evidenceModIDs, mod.ID)
	}
	_, err = tx.Exec(ctx, `insert into minecraft_server_mod_evidence(
		server_mod_id,source,version,confidence,observed_at
	)
	select server_mod.id,input.source,input.version,input.confidence,now()
	from unnest($2::text[],$3::text[],$4::text[],$5::text[])
		as input(raw_mod_id,version,source,confidence)
	join minecraft_server_mods server_mod
		on server_mod.server_id=$1 and server_mod.raw_mod_id=input.raw_mod_id
	on conflict(server_mod_id,source) do update set
		version=excluded.version,confidence=excluded.confidence,observed_at=excluded.observed_at
 where (excluded.source<>'manual' and minecraft_server_mod_evidence.observed_at<excluded.observed_at-interval '1 minute') or (minecraft_server_mod_evidence.version,minecraft_server_mod_evidence.confidence) is distinct from (excluded.version,excluded.confidence)`,
		serverID, evidenceModIDs, versions, sources, confidences)
	if err != nil {
		return err
	}
	if len(rowIDs) == 0 {
		return nil
	}
	if _, err = tx.Exec(ctx, `delete from unresolved_references
		where source_type='minecraft_server_mod' and source_id=any($1::bigint[])`, rowIDs); err != nil {
		return err
	}
	if len(unresolvedRowIDs) == 0 {
		return nil
	}
	_, err = tx.Exec(ctx, `insert into unresolved_references(
		source_type,source_id,field_path,reference_type,raw_identifier,normalized_identifier,metadata
	)
	select 'minecraft_server_mod',input.source_id,'mods','mod',input.raw_identifier,
		lower(input.raw_identifier),jsonb_build_object('serverId',$3::bigint)
	from unnest($1::bigint[],$2::text[]) as input(source_id,raw_identifier)
	on conflict(source_type,source_id,field_path,reference_type,normalized_identifier) do update
	set raw_identifier=excluded.raw_identifier,status='pending',resolved_type='',resolved_id=null,
		resolved_at=null,metadata=excluded.metadata,updated_at=now()`, unresolvedRowIDs, unresolvedModIDs, serverID)
	return err
}

func replaceMinecraftServerDeclarations(ctx context.Context, tx pgx.Tx, serverID int64, declared []createServerModRequest) error {
	return reconcileServerEvidence(ctx, tx, serverID, mergeTrustedServerModEvidence(nil, declared), true, true)
}
func reconcileMinecraftServerProbeMods(ctx context.Context, tx pgx.Tx, serverID int64, detected []serverprobe.Mod, complete bool) error {
	return reconcileServerEvidence(ctx, tx, serverID, mergeServerModRequests(detected, nil), false, complete)
}

func reconcileServerEvidence(ctx context.Context, tx pgx.Tx, serverID int64, items []trustedServerModEvidence, manual, complete bool) error {
	if complete {
		var ids, sources []string
		for _, item := range items {
			ids = append(ids, item.ID)
			sources = append(sources, item.Source)
		}
		if _, err := tx.Exec(ctx, `delete from minecraft_server_mod_evidence e using minecraft_server_mods m
 where m.id=e.server_mod_id and m.server_id=$1 and (e.source='manual')=$2 and not exists(
 select from unnest($3::text[],$4::text[]) keep(id,source) where keep.id=m.raw_mod_id and keep.source=e.source)`, serverID, manual, ids, sources); err != nil {
			return err
		}
	}
	if err := insertMinecraftServerMods(ctx, tx, serverID, items); err != nil {
		return err
	}
	if !manual && !complete {
		// Keep recent observations across partial replies, but never evict a declaration.
		if _, err := tx.Exec(ctx, `with ranked as (
 select e.server_mod_id,e.source,e.observed_at,row_number() over(order by e.observed_at desc,e.server_mod_id desc,e.source) pos
 from minecraft_server_mod_evidence e join minecraft_server_mods m on m.id=e.server_mod_id
 where m.server_id=$1 and e.source<>'manual')
 delete from minecraft_server_mod_evidence e using ranked r where (e.server_mod_id,e.source)=(r.server_mod_id,r.source)
 and (r.pos>8192 or r.observed_at<now()-interval '24 hours')`, serverID); err != nil {
			return err
		}
	}
	return deleteMinecraftServerModsWithoutEvidence(ctx, tx, serverID)
}

func deleteMinecraftServerModsWithoutEvidence(ctx context.Context, tx pgx.Tx, serverID int64) error {
	_, err := tx.Exec(ctx, `delete from minecraft_server_mods server_mod
		where server_mod.server_id=$1 and not exists(
			select 1 from minecraft_server_mod_evidence evidence where evidence.server_mod_id=server_mod.id
		)`, serverID)
	return err
}

func (s *Server) publicMinecraftServers(w http.ResponseWriter, r *http.Request) {
	request, err := parseServerCatalogPageRequest(r.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	indexed := s.searchServerPage(r.Context(), request)
	if !indexed.Used {
		if request.Cursor != nil && request.Cursor.Mode != serverCatalogCursorSQL {
			writeError(w, http.StatusServiceUnavailable, "server catalog index is temporarily unavailable")
			return
		}
		if len(request.ModFilters) > 0 || request.Sort != catalogSortName || request.Query != "" {
			bounded, release := searchSQLBudget(w, r)
			if release == nil {
				return
			}
			defer release()
			r = bounded
		}
		pageRows, hasMore, loadErr := s.databaseServerCatalogPage(r.Context(), request)
		if loadErr != nil {
			writeSearchError(w, r, "读取服务器列表失败")
			return
		}
		items := make([]minecraftServerListItem, 0, len(pageRows))
		for _, row := range pageRows {
			items = append(items, row.Item)
		}
		nextCursor := ""
		if hasMore && len(pageRows) > 0 {
			nextCursor = serverCatalogDatabaseNextCursor(request, pageRows[len(pageRows)-1])
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"items": items, "limit": request.Limit, "hasMore": hasMore, "nextCursor": nextCursor,
		})
		return
	}
	items := indexed.Items
	nextCursor := ""
	if indexed.HasMore && len(indexed.Hits) > 0 {
		nextCursor = serverCatalogNextCursor(request, indexed.Hits[len(indexed.Hits)-1])
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items": items, "limit": request.Limit, "hasMore": indexed.HasMore, "nextCursor": nextCursor,
	})
}

func (s *Server) publicMinecraftServerDetail(w http.ResponseWriter, r *http.Request) {
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("serverId")))
	if !validCatalogPublicID(publicID) {
		writeError(w, http.StatusBadRequest, "服务器编号不正确")
		return
	}
	claims := currentClaims(r)
	var detail minecraftServerDetail
	var latency, protocol int
	var submittedByID int64
	err := s.db.QueryRow(r.Context(), `select server.public_id,server.name,server.short_description,
		coalesce('/api/v1/server-icons/'||server.icon_digest,''),server.modded,server.loader,server.languages,server.primary_tag,
		server.minecraft_versions,server.last_online,coalesce(server.last_latency_ms,-1),
		server.last_players_online,server.last_players_max,server.last_checked_at,server.address,
		server.body_markdown,server.dedicated_client,server.has_whitelist,server.online_mode,
		server.last_motd,server.last_minecraft_version,coalesce(server.last_protocol,-1),
		server.mod_list_complete,server.review_status,server.created_at,server.updated_at,server.submitted_by,server.profile_version,server.last_complete_at,`+serverDeclaredModsSQL+`,`+serverLinksSQL+`
		from minecraft_servers server where server.public_id=$1`, publicID).Scan(
		&detail.ID, &detail.Name, &detail.ShortDescription, &detail.IconURL,
		&detail.Modded, &detail.Loader, &detail.Languages, &detail.PrimaryTag,
		&detail.MinecraftVersions, &detail.Online, &latency, &detail.PlayersOnline,
		&detail.PlayersMax, &detail.LastCheckedAt, &detail.Address, &detail.BodyMarkdown,
		&detail.DedicatedClient, &detail.HasWhitelist, &detail.OnlineMode, &detail.MOTD,
		&detail.MinecraftVersion, &protocol, &detail.ModListComplete, &detail.ReviewStatus,
		&detail.CreatedAt, &detail.UpdatedAt, &submittedByID, &detail.ProfileVersion, &detail.LastCompleteAt, &detail.DeclaredMods, &detail.Links,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "服务器不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取服务器失败")
		return
	}
	if detail.ReviewStatus != "approved" && claims.Subject != submittedByID && !canEditServer(claims, publicID) {
		writeError(w, http.StatusNotFound, "服务器不存在")
		return
	}
	detail.CanEdit = canEditServer(claims, publicID)
	if latency >= 0 {
		detail.LatencyMS = &latency
	}
	if protocol >= 0 {
		detail.Protocol = &protocol
	}
	page, ok := readWindow(w, r, "mod", 50)
	if !ok {
		return
	}
	detail.Mods, err = readMinecraftServerMods(r.Context(), s.db, publicID, page)
	if err == nil {
		detail.Mods, err = s.decorateServerModIcons(r.Context(), finishWindow(detail.Mods, &page))
	}
	detail.ModPage = page
	if err != nil {
		log.Printf("read minecraft server associations failed: public_id=%s: %v", publicID, err)
		writeError(w, http.StatusInternalServerError, "读取服务器关联资料失败")
		return
	}
	detail.DetectedMods = detectedServerMods(detail.Mods)
	writeLimitedPage(w, detail, collectionResponseBytes)
}

func (s *Server) decorateServerModIcons(ctx context.Context, items []minecraftServerMod) ([]minecraftServerMod, error) {
	var err error
	ossCfg := s.ossConfigFromSettings(ctx)
	iconURLs := make([]string, len(items))
	for index := range items {
		iconURLs[index] = items[index].IconURL
	}
	iconURLs, err = s.resolveStoredOSSImageURLsWithConfig(ctx, ossCfg, iconURLs)
	if err != nil {
		return nil, err
	}
	for index := range items {
		items[index].IconURL = iconURLs[index]
	}
	return items, nil
}

type minecraftServerModQuerier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func readMinecraftServerMods(ctx context.Context, query minecraftServerModQuerier, publicID string, page collectionWindow) ([]minecraftServerMod, error) {
	rows, err := query.Query(ctx, `with page as materialized (
 select m.* from minecraft_server_mods m join minecraft_servers s on s.id=m.server_id
 where s.public_id=$1 order by m.id limit $2 offset $3)
 select server_mod.raw_mod_id,selected_evidence.version,selected_evidence.source,
		selected_evidence.confidence,mod.id is not null,coalesce(mod.project_code,''),coalesce(primary_identifier.identifier,''),
		coalesce(mod.primary_name,''),coalesce(mod.slug,''),coalesce(mod.icon_url,'')
		from page server_mod
 join lateral (
 select evidence.version,evidence.source,evidence.confidence
			from minecraft_server_mod_evidence evidence
			where evidence.server_mod_id=server_mod.id
			order by case evidence.confidence when 'exact' then 1 when 'high' then 2
				when 'inferred' then 3 when 'declared' then 4 else 5 end,
				case evidence.source when 'agent' then 1 when 'forge_status' then 2
				when 'configuration' then 3 when 'manual' then 4 else 5 end
			limit 1
		) selected_evidence on true
		left join mods mod on mod.id=server_mod.mod_id and mod.review_status='approved'
		left join lateral (select identifier.identifier from mod_identifiers identifier where identifier.mod_id=mod.id
			order by identifier.is_primary desc,identifier.display_order,identifier.id limit 1) primary_identifier on true
		order by server_mod.id`, publicID, page.Limit+1, page.Offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]minecraftServerMod, 0)
	for rows.Next() {
		var item minecraftServerMod
		if err = rows.Scan(&item.ID, &item.Version, &item.Source, &item.Confidence,
			&item.Resolved, &item.ModPublicID, &item.ModID, &item.ModName, &item.ModSlug, &item.IconURL); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Server) minecraftServerHistory(w http.ResponseWriter, r *http.Request) {
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("serverId")))
	if !validCatalogPublicID(publicID) {
		writeError(w, http.StatusBadRequest, "服务器编号不正确")
		return
	}
	rangeValue := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("range")))
	if rangeValue == "" {
		rangeValue = "24h"
	}
	duration := 24 * time.Hour
	switch rangeValue {
	case "24h":
	case "7d":
		duration = 7 * 24 * time.Hour
	case "30d":
		duration = 30 * 24 * time.Hour
	case "90d":
		duration = 90 * 24 * time.Hour
	default:
		writeError(w, http.StatusBadRequest, "查询时间范围不正确")
		return
	}
	settings, err := loadServerCatalogSettings(r.Context(), s.db)
	if err != nil {
		writeServerSettingsUnavailable(w)
		return
	}
	maxDuration := time.Duration(settings.HistoryDays) * 24 * time.Hour
	if duration > maxDuration {
		duration = maxDuration
	}
	resolution, ok := parsePageLimit(r.URL.Query().Get("resolution"), 900, 2000)
	if !ok || resolution < 4 {
		writeError(w, 400, "无效的历史分辨率")
		return
	}
	end := time.Now().UTC()
	start := end.Add(-duration)
	buckets := time.Duration(resolution / 4)
	bucket := max(minecraftServerProbeInterval, ((duration/time.Second+buckets-1)/buckets)*time.Second)
	// Each bucket contributes up to four original points. Keep the exact UTC
	// timestamps so a client can draw extrema and leave missing intervals open.
	rows, err := s.db.Query(r.Context(), `with samples as (
 select sample.*,date_bin($4::interval,sample.checked_at,$2::timestamptz) bucket,
 sample.checked_at-lag(sample.checked_at) over(order by sample.checked_at,sample.id)>interval '10 minutes' gap
 from minecraft_server_status_samples sample join minecraft_servers server on server.id=sample.server_id
 where server.public_id=$1 and server.review_status='approved' and sample.checked_at >= $2 and sample.checked_at < $3),
 ranked as(select *,row_number() over(partition by bucket order by checked_at,id) first_row,
 row_number() over(partition by bucket order by checked_at desc,id desc) last_row,
 row_number() over(partition by bucket order by players_online asc nulls last,checked_at,id) trough,
 row_number() over(partition by bucket order by players_online desc nulls last,checked_at,id) peak,
 avg(online::int) over(partition by bucket)::float8 ratio,count(*) over(partition by bucket) n,
 count(*) filter(where gap) over(order by checked_at,id) segment from samples),
 points as(select * from ranked where first_row=1 or last_row=1 or (players_online is not null and (trough=1 or peak=1)))
 select checked_at,online,latency_ms,players_online,players_max,bucket,ratio,n,coalesce(segment<>lag(segment) over(order by checked_at,id),false)
 from points order by checked_at,id`, publicID, start, end, pgInterval(bucket))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取服务器在线历史失败")
		return
	}
	defer rows.Close()
	type historyPoint struct {
		Bucket        time.Time `json:"bucketStart"`
		OnlineRatio   float64   `json:"onlineRatio"`
		SampleCount   int       `json:"sampleCount"`
		Gap           bool      `json:"gapBefore"`
		CheckedAt     time.Time `json:"checkedAt"`
		Online        bool      `json:"online"`
		LatencyMS     *int      `json:"latencyMs"`
		PlayersOnline *int      `json:"playersOnline"`
		PlayersMax    *int      `json:"playersMax"`
	}
	points := make([]historyPoint, 0)
	for rows.Next() {
		var point historyPoint
		if err = rows.Scan(&point.CheckedAt, &point.Online, &point.LatencyMS,
			&point.PlayersOnline, &point.PlayersMax, &point.Bucket, &point.OnlineRatio, &point.SampleCount, &point.Gap); err != nil {
			writeError(w, http.StatusInternalServerError, "解析服务器在线历史失败")
			return
		}
		points = append(points, point)
	}
	if err = rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "读取服务器在线历史失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"range": rangeValue, "points": points, "generatedAt": end, "start": start, "end": end, "retentionDays": settings.HistoryDays, "bucketSeconds": bucket.Seconds(), "resolution": resolution,
	})
}

// The evidence ordering keeps a detected row ahead of manual evidence.
// Display and editing can therefore compare the two without reclassifying it.
func detectedServerMods(mods []minecraftServerMod) []minecraftServerMod {
	detected := make([]minecraftServerMod, 0, len(mods))
	for _, mod := range mods {
		if mod.Source != "manual" {
			detected = append(detected, mod)
		}
	}
	return detected
}

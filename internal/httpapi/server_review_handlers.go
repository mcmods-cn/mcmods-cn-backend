package httpapi

import (
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type minecraftServerProofFile struct {
	ID           string `json:"id"`
	OriginalName string `json:"originalName"`
	SizeBytes    int64  `json:"sizeBytes"`
}

type minecraftServerReviewItem struct {
	ModPage           collectionWindow           `json:"modPage"`
	ProfileVersion    int64                      `json:"profileVersion"`
	DetectedMods      []minecraftServerMod       `json:"detectedMods"`
	DeclaredMods      []createServerModRequest   `json:"declaredMods"`
	ID                string                     `json:"id"`
	Name              string                     `json:"name"`
	Address           string                     `json:"address"`
	ShortDescription  string                     `json:"shortDescription"`
	BodyMarkdown      string                     `json:"bodyMarkdown"`
	MinecraftVersions []string                   `json:"minecraftVersions"`
	DedicatedClient   bool                       `json:"dedicatedClient"`
	Languages         []string                   `json:"languages"`
	PrimaryTag        string                     `json:"primaryTag"`
	HasWhitelist      bool                       `json:"hasWhitelist"`
	OnlineMode        bool                       `json:"onlineMode"`
	Modded            bool                       `json:"modded"`
	Loader            string                     `json:"loader"`
	ProofText         string                     `json:"proofText"`
	ReviewStatus      string                     `json:"reviewStatus"`
	ReviewNote        string                     `json:"reviewNote"`
	SubmitterID       string                     `json:"submitterId"`
	SubmitterUsername string                     `json:"submitterUsername"`
	ProofFiles        []minecraftServerProofFile `json:"proofFiles"`
	Links             []minecraftServerLink      `json:"links"`
	Mods              []minecraftServerMod       `json:"mods"`
	ProofFileCount    int                        `json:"proofFileCount"`
	LinkCount         int                        `json:"linkCount"`
	ModCount          int                        `json:"modCount"`
	CreatedAt         time.Time                  `json:"createdAt"`
	ReviewedAt        *time.Time                 `json:"reviewedAt,omitempty"`
}

type minecraftServerReviewSummary struct {
	ID                string     `json:"id"`
	Name              string     `json:"name"`
	Address           string     `json:"address"`
	ShortDescription  string     `json:"shortDescription"`
	MinecraftVersions []string   `json:"minecraftVersions"`
	DedicatedClient   bool       `json:"dedicatedClient"`
	Languages         []string   `json:"languages"`
	PrimaryTag        string     `json:"primaryTag"`
	HasWhitelist      bool       `json:"hasWhitelist"`
	OnlineMode        bool       `json:"onlineMode"`
	Modded            bool       `json:"modded"`
	Loader            string     `json:"loader"`
	ReviewStatus      string     `json:"reviewStatus"`
	ReviewNote        string     `json:"reviewNote"`
	SubmitterID       string     `json:"submitterId"`
	SubmitterUsername string     `json:"submitterUsername"`
	ProofFileCount    int64      `json:"proofFileCount"`
	LinkCount         int64      `json:"linkCount"`
	ModCount          int64      `json:"modCount"`
	CreatedAt         time.Time  `json:"createdAt"`
	ReviewedAt        *time.Time `json:"reviewedAt,omitempty"`
}

func (s *Server) adminMinecraftServerReviews(w http.ResponseWriter, r *http.Request) {
	request, err := parseServerReviewPageRequest(r.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	query, arguments := serverReviewPageSQL(request)
	rows, err := s.db.Query(r.Context(), query, arguments...)
	if err != nil {
		log.Printf("load minecraft server review list status=%s: %v", request.Status, err)
		writeError(w, http.StatusInternalServerError, "读取服务器审核列表失败")
		return
	}
	type serverReviewPageRow struct {
		Item       minecraftServerReviewSummary
		CreatedAt  time.Time
		InternalID int64
	}
	pageRows := make([]serverReviewPageRow, 0, request.Limit+1)
	for rows.Next() {
		var row serverReviewPageRow
		item := &row.Item
		if err = rows.Scan(&item.ID, &item.Name, &item.Address, &item.ShortDescription,
			&item.MinecraftVersions, &item.DedicatedClient,
			&item.Languages, &item.PrimaryTag, &item.HasWhitelist, &item.OnlineMode,
			&item.Modded, &item.Loader, &item.ReviewStatus,
			&item.ReviewNote, &item.SubmitterID, &item.SubmitterUsername,
			&item.CreatedAt, &item.ReviewedAt, &row.InternalID,
			&item.ProofFileCount, &item.LinkCount, &item.ModCount); err != nil {
			rows.Close()
			log.Printf("scan minecraft server review list status=%s: %v", request.Status, err)
			writeError(w, http.StatusInternalServerError, "解析服务器审核列表失败")
			return
		}
		row.CreatedAt = item.CreatedAt
		pageRows = append(pageRows, row)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		log.Printf("iterate minecraft server review list status=%s: %v", request.Status, err)
		writeError(w, http.StatusInternalServerError, "读取服务器审核列表失败")
		return
	}
	rows.Close()
	hasMore := len(pageRows) > request.Limit
	if hasMore {
		pageRows = pageRows[:request.Limit]
	}
	nextCursor := ""
	if hasMore {
		last := pageRows[len(pageRows)-1]
		nextCursor = encodeServerReviewPageCursor(serverReviewPageCursor{
			Version: serverReviewCursorVersion, Scope: request.Scope,
			CreatedAt: last.CreatedAt, ID: last.InternalID,
		})
	}
	items := make([]minecraftServerReviewSummary, 0, len(pageRows))
	for _, row := range pageRows {
		items = append(items, row.Item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "hasMore": hasMore, "nextCursor": nextCursor})
}

func (s *Server) adminMinecraftServerReviewDetail(w http.ResponseWriter, r *http.Request) {
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("serverId")))
	if !validCatalogPublicID(publicID) {
		writeError(w, http.StatusBadRequest, "服务器编号不正确")
		return
	}
	var item minecraftServerReviewItem
	tx, err := s.db.BeginTx(r.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		writeError(w, 500, "读取服务器审核资料失败")
		return
	}
	defer tx.Rollback(r.Context())
	err = tx.QueryRow(r.Context(), `select server.public_id,server.name,server.address,
		server.short_description,server.body_markdown,server.minecraft_versions,
		server.dedicated_client,server.languages,server.primary_tag,server.has_whitelist,
		server.online_mode,server.modded,server.loader,server.proof_text,server.review_status,
		server.review_note,submitter.public_id,submitter.username,server.created_at,server.reviewed_at,server.profile_version,(select count(*) from minecraft_server_mods m where m.server_id=server.id),`+serverDeclaredModsSQL+`,`+serverLinksSQL+`,
 coalesce((select jsonb_agg(jsonb_build_object('id',file.public_id,'originalName',file.original_name,'sizeBytes',greatest(file.size_bytes,file.source_size_bytes)) order by proof.display_order,file.id)
 from minecraft_server_proof_files proof join oss_files file on file.id=proof.oss_file_id
 where proof.server_id=server.id and `+safeReviewAttachmentPredicate+`),'[]')
 from minecraft_servers server join users submitter on submitter.id=server.submitted_by
		where server.public_id=$1`, publicID).Scan(
		&item.ID, &item.Name, &item.Address, &item.ShortDescription, &item.BodyMarkdown,
		&item.MinecraftVersions, &item.DedicatedClient, &item.Languages, &item.PrimaryTag,
		&item.HasWhitelist, &item.OnlineMode, &item.Modded, &item.Loader, &item.ProofText,
		&item.ReviewStatus, &item.ReviewNote, &item.SubmitterID, &item.SubmitterUsername,
		&item.CreatedAt, &item.ReviewedAt, &item.ProfileVersion, &item.ModCount, &item.DeclaredMods, &item.Links, &item.ProofFiles,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "服务器不存在")
		return
	}
	if err != nil {
		log.Printf("load minecraft server review detail server=%s: %v", publicID, err)
		writeError(w, http.StatusInternalServerError, "读取服务器审核资料失败")
		return
	}
	page, ok := readWindow(w, r, "mod", 50)
	if !ok {
		return
	}
	item.Mods, err = readMinecraftServerMods(r.Context(), tx, publicID, page)
	item.Mods = finishWindow(item.Mods, &page)
	item.ModPage = page
	if err == nil {
		err = tx.Commit(r.Context())
	}
	if err == nil {
		item.Mods, err = s.decorateServerModIcons(r.Context(), item.Mods)
	}
	if err != nil {
		log.Printf("load minecraft server review associations server=%s: %v", publicID, err)
		writeError(w, http.StatusInternalServerError, "读取服务器审核资料失败")
		return
	}
	item.ProofFileCount = len(item.ProofFiles)
	item.LinkCount = len(item.Links)

	item.DetectedMods = detectedServerMods(item.Mods)
	writeLimitedPage(w, item, collectionResponseBytes)
}

func (s *Server) reviewMinecraftServer(w http.ResponseWriter, r *http.Request) {
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("serverId")))
	if !validCatalogPublicID(publicID) {
		writeError(w, http.StatusBadRequest, "服务器编号不正确")
		return
	}
	var request struct {
		ProfileVersion int64  `json:"profileVersion"`
		Status         string `json:"status"`
		Note           string `json:"note"`
	}
	if decodeJSON(r, &request) != nil {
		writeError(w, http.StatusBadRequest, "请求格式不正确")
		return
	}
	request.Status = strings.ToLower(strings.TrimSpace(request.Status))
	request.Note = strings.TrimSpace(request.Note)
	if request.Status != "approved" && request.Status != "rejected" {
		writeError(w, http.StatusBadRequest, "审核状态不正确")
		return
	}
	if request.Status == "rejected" && request.Note == "" {
		writeError(w, http.StatusBadRequest, "拒绝服务器时必须填写原因")
		return
	}
	if len(request.Note) > 4000 {
		writeError(w, http.StatusBadRequest, "审核说明过长")
		return
	}
	var serverID, submitterID, profileVersion int64
	var name string
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "保存服务器审核结果失败")
		return
	}
	defer tx.Rollback(r.Context())
	var versions []string
	err = tx.QueryRow(r.Context(), `select id,submitted_by,name,profile_version,minecraft_versions from minecraft_servers
		where public_id=$1 and review_status='pending' for update`, publicID).Scan(&serverID, &submitterID, &name, &profileVersion, &versions)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusConflict, "服务器不存在或已经审核")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "保存服务器审核结果失败")
		return
	}
	claims, active := requireCurrentWriteActor(w, r, tx)
	if !active {
		return
	}
	if !claimsAllow(claims, "server.review") {
		writeError(w, http.StatusForbidden, "permission denied")
		return
	}
	if request.ProfileVersion < 1 {
		writeError(w, 400, "请提供审核时的服务器资料版本")
		return
	}
	if request.ProfileVersion != profileVersion {
		writeAPIError(w, 409, "SERVER_PROFILE_CHANGED", "服务器资料已变更，请重新审核", 0, map[string]any{"profileVersion": profileVersion})
		return
	}
	if request.Status == "approved" && !validateSimpleVersions(w, r, tx, versions, 409) {
		return
	}
	if _, err = tx.Exec(r.Context(), `update minecraft_servers set
		review_status=$2,review_note=$3,reviewed_by=$4,reviewed_at=now(),
		published_at=case when $2='approved' then coalesce(published_at,now()) else published_at end,
		next_probe_at=case when $2='approved' then now() else next_probe_at end,
		updated_at=now() where id=$1`, serverID, request.Status, request.Note, claims.Subject); err != nil {
		writeError(w, http.StatusInternalServerError, "保存服务器审核结果失败")
		return
	}
	templateCode := "review_approved"
	if request.Status == "rejected" {
		templateCode = "review_rejected"
	}
	err = enqueueTemplatedNotificationTx(r.Context(), tx, "minecraft_server.review."+request.Status,
		submitterID, claims.Subject, templateCode, map[string]string{
			"name": name, "reason": request.Note,
		}, map[string]any{
			"serverId": publicID, "reviewStatus": request.Status,
			"targetLabel": name, "url": "/servers/" + publicID,
		}, "")
	if err != nil {
		log.Printf("persist minecraft server review notification server=%s: %v", publicID, err)
		writeError(w, http.StatusInternalServerError, "保存服务器审核通知失败")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist settlement activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		log.Printf("commit minecraft server review server=%s: %v", publicID, err)
		writeError(w, http.StatusInternalServerError, "保存服务器审核结果失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": request.Status})
}

func (s *Server) presignMinecraftServerProof(w http.ResponseWriter, r *http.Request) {
	serverID := strings.ToLower(strings.TrimSpace(r.PathValue("serverId")))
	fileID := strings.ToLower(strings.TrimSpace(r.PathValue("fileId")))
	if !validCatalogPublicID(serverID) || !validCatalogPublicID(fileID) {
		writeError(w, http.StatusBadRequest, "服务器或附件编号不正确")
		return
	}
	file, err := lookupReviewAttachment(r.Context(), s.db, reviewAttachmentLookup{
		Kind: reviewAttachmentForMinecraftServer, SubjectPublicID: serverID,
	}, fileID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "证明附件不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取证明附件失败")
		return
	}
	s.presignOSSFileWithRequest(w, r, ossPresignRequest{ObjectKey: file.ObjectKey}, reviewTicketCheck(r, "server.review", reviewAttachmentLookup{Kind: reviewAttachmentForMinecraftServer, SubjectPublicID: serverID}, file))
}

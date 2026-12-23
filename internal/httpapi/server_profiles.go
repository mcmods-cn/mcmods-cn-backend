package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/security"
)

var errServerProofStorage = errors.New("server proof storage unavailable")

const serverDeclaredModsSQL = `coalesce((select jsonb_agg(jsonb_build_object('id',m.raw_mod_id,'version',e.version) order by m.raw_mod_id)
 from minecraft_server_mods m join minecraft_server_mod_evidence e on e.server_mod_id=m.id and e.source='manual' where m.server_id=server.id),'[]')`
const serverLinksSQL = `coalesce((select jsonb_agg(jsonb_build_object('kind',l.kind,'label',l.label,'url',l.url) order by l.display_order,l.id)
 from minecraft_server_links l where l.server_id=server.id),'[]')`
const serverProfileSQL = `jsonb_build_object('name',server.name,'shortDescription',server.short_description,'bodyMarkdown',server.body_markdown,
 'minecraftVersions',server.minecraft_versions,'languages',server.languages,'dedicatedClient',server.dedicated_client,
 'primaryTag',server.primary_tag,'hasWhitelist',server.has_whitelist,'onlineMode',server.online_mode,
 'links',` + serverLinksSQL + `,'declaredMods',` + serverDeclaredModsSQL + `)`

func canEditServer(claims security.Claims, id string) bool {
	return claimsAllow(claims, "project.edit."+id) || claimsAllow(claims, "server.edit."+id) || claimsAllow(claims, "server.review") || claimsAllow(claims, "admin.*")
}

func validateServerVersions(w http.ResponseWriter, r *http.Request, tx pgx.Tx, versions []string) bool {
	if _, err := authoritativeMinecraftVersionCodes(r.Context(), tx, versions, 32); err != nil {
		if errors.Is(err, errUnknownMinecraftVersionCodes) || errors.Is(err, errInvalidMinecraftVersionCodes) {
			writeError(w, 400, "Minecraft 版本无效")
		} else {
			writeError(w, 503, "暂时无法核对 Minecraft 版本")
		}
		return false
	}
	return true
}

func writeServerLinks(ctx context.Context, tx pgx.Tx, id int64, links []createServerLinkRequest) error {
	_, err := tx.Exec(ctx, `with removed as(delete from minecraft_server_links where server_id=$1)
 insert into minecraft_server_links(server_id,kind,label,url,display_order)
 select $1,l->>'kind',l->>'label',l->>'url',i-1 from jsonb_array_elements($2::jsonb) with ordinality x(l,i)`, id, catalogJSON(links))
	return err
}

func saveServerProfileRevision(ctx context.Context, tx pgx.Tx, id, version, actor int64, profile serverProfile) error {
	_, err := tx.Exec(ctx, `insert into minecraft_server_profile_revisions(server_id,version,snapshot,actor_id)
 values($1,$2,$3,nullif($4::bigint,0)) on conflict(server_id,version) do nothing`, id, version, catalogJSON(profile), actor)
	return err
}

func (s *Server) serverProfileRevision(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("serverId")
	version, err := strconv.ParseInt(r.PathValue("version"), 10, 64)
	if err != nil || version < 1 || !validCatalogPublicID(id) {
		writeError(w, 400, "无效的服务器资料版本")
		return
	}
	if !canEditServer(currentClaims(r), id) {
		writeError(w, 403, "没有编辑这个服务器的权限")
		return
	}
	var snapshot json.RawMessage
	var created time.Time
	err = s.db.QueryRow(r.Context(), `select v.snapshot,v.created_at from minecraft_server_profile_revisions v join minecraft_servers s on s.id=v.server_id where s.public_id=$1 and v.version=$2`, id, version).Scan(&snapshot, &created)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 404, "服务器资料版本不存在")
		return
	}
	if err != nil {
		writeError(w, 500, "读取服务器资料版本失败")
		return
	}
	writeJSON(w, 200, map[string]any{"profileVersion": version, "profile": snapshot, "createdAt": created})
}

// Only the bounded PNG returned by serverprobe is persisted. Hold a key
// share until the FK is installed so concurrent icon collection cannot win.
func bindServerIcon(ctx context.Context, tx pgx.Tx, uri, previous string) (*string, error) {
	const prefix = "data:image/png;base64,"
	if !strings.HasPrefix(uri, prefix) || len(uri) > 45000 {
		return nil, nil
	}
	data, err := base64.StdEncoding.DecodeString(uri[len(prefix):])
	if err != nil || len(data) == 0 || len(data) > 32768 {
		return nil, nil
	}
	digest := sha256Hex(data)
	if digest == previous {
		return &digest, nil
	}
	for {
		if _, err = tx.Exec(ctx, `insert into minecraft_server_icons(digest,png) values($1,$2) on conflict do nothing`, digest, data); err != nil {
			return nil, err
		}
		err = tx.QueryRow(ctx, `select digest from minecraft_server_icons where digest=$1 for key share`, digest).Scan(&digest)
		if !errors.Is(err, pgx.ErrNoRows) {
			return &digest, err
		}
	}
}

func (s *Server) serverIcon(w http.ResponseWriter, r *http.Request) {
	digest := r.PathValue("digest")
	if _, err := hex.DecodeString(digest); err != nil || len(digest) != 64 {
		http.NotFound(w, r)
		return
	}
	var png []byte
	err := s.db.QueryRow(r.Context(), `select png from minecraft_server_icons where digest=$1 and exists(select from minecraft_servers where icon_digest=$1 and review_status='approved')`, digest).Scan(&png)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		writeError(w, 503, "读取服务器图标失败")
		return
	}
	w.Header().Set("ETag", `"`+digest+`"`)
	w.Header().Set("Cache-Control", "public, max-age=86400, immutable")
	w.Header().Set("Content-Type", "image/png")
	http.ServeContent(w, r, "icon.png", time.Time{}, bytes.NewReader(png))
}

package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"net/http"
	"sort"
	"strings"
	"time"
)

type ossQueuePage struct {
	status, scope, next, hold, outcome string
	due                                *time.Time
	uncertain                          bool
	limit                              int
	cursor, last                       userPageCursor
	filters                            [][2]string
}

func parseOSSQueuePage(w http.ResponseWriter, r *http.Request, kind, status string) (ossQueuePage, bool) {
	q := r.URL.Query()
	p := ossQueuePage{status: status, scope: kind + "/" + status, limit: boundedLimit(q.Get("limit"), 50, 100)}
	for _, spec := range [][3]string{{"id", "public_id", ""}, {"failureClass", "failure_class", ""}, {"fileId", "oss_file_id=(select id from oss_files where public_id=%s)", "deletion"}, {"objectKey", "object_key", "object"}, {"modId", "mod_id=(select id from mods where project_code=%s)", "rehome"}} {
		val := strings.TrimSpace(q.Get(spec[0]))
		if val == "" {
			continue
		}
		if len(val) > 1024 || spec[2] != "" && spec[2] != kind && !(spec[2] == "object" && kind != "rehome") {
			writeError(w, 400, "invalid queue filter")
			return p, false
		}
		sql := spec[1]
		if !strings.Contains(sql, "%s") {
			sql += "=%s"
		}
		p.filters = append(p.filters, [2]string{sql, val})
		p.scope += "\x00" + spec[0] + "=" + val
	}
	c, err := parseUserCursor(q.Get("cursor"), p.scope)
	if err != nil || !c.At.IsZero() && c.ID <= 0 {
		writeError(w, 400, "invalid queue cursor")
		return p, false
	}
	p.cursor = c
	return p, true
}

func (p ossQueuePage) query(projection string) (string, []any) {
	args := []any{p.status}
	sql := projection + " where status=$1 and status<>'dead'"
	order := "updated_at desc,id desc"
	if p.status == "dead" {
		sql = projection + " where status='dead'"
		args = nil
		order = "dead_at desc nulls last,id desc"
	}
	bind := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
	for _, f := range p.filters {
		sql += " and " + fmt.Sprintf(f[0], bind(f[1]))
	}
	if !p.cursor.At.IsZero() {
		if p.cursor.Kind == "undated" && p.status == "dead" {
			sql += " and dead_at is null and id<" + bind(p.cursor.ID)
		} else {
			pivot := "(" + bind(p.cursor.At) + "," + bind(p.cursor.ID) + ")"
			if p.status == "dead" {
				sql += " and ((dead_at,id)<" + pivot + " or dead_at is null)"
			} else {
				sql += " and (updated_at,id)<" + pivot
			}
		}
	}
	return sql + " order by " + order + " limit " + bind(p.limit+1), args
}

type queueReplaySpec struct{ table, action, update string }

var ossQueueReplays = map[string]queueReplaySpec{
	"deletion":  {"oss_object_deletion_outbox", "oss_deletion_replayed", ossDeletionReplaySQL},
	"multipart": {"oss_multipart_sessions", "oss_multipart_cleanup_replayed", ossMultipartReplaySQL},
	"rehome":    {"oss_rehome_jobs", "oss_rehome_replayed", ossRehomeReplaySQL},
}

func (s *Server) replayOSSQueueBatch(kind string) http.HandlerFunc {
	spec := ossQueueReplays[kind]
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			IDs     []string `json:"ids"`
			Failure string   `json:"failureClass"`
			Preview *bool    `json:"preview"`
		}
		if decodeJSON(r, &in) != nil || len(in.IDs) == 0 || len(in.IDs) > 20 || in.Failure == "" || len(in.Failure) > 100 || in.Preview == nil {
			writeError(w, 400, "expected 1-20 IDs, failureClass and preview")
			return
		}
		sort.Strings(in.IDs)
		for i, id := range in.IDs {
			if !validCatalogPublicID(id) || i > 0 && id == in.IDs[i-1] {
				writeError(w, 400, "invalid or duplicate queue ID")
				return
			}
		}
		ctx := r.Context()
		fail := func() { writeError(w, 500, "failed to replay OSS queue batch") }
		tx, err := s.db.Begin(ctx)
		if err != nil {
			fail()
			return
		}
		defer tx.Rollback(ctx)
		actor, ok := requireCurrentWritePermission(w, r, tx, "admin.config.write")
		if !ok {
			return
		}
		for _, id := range in.IDs {
			var rowID int64
			var payload []byte
			err = tx.QueryRow(ctx, `select id,jsonb_build_object('actorUserId',$3::bigint,'failureClass',failure_class,'attempts',attempts,'maxAttempts',max_attempts,'lastError',last_error,'batch',true) from `+spec.table+` where public_id=$1 and status='dead' and failure_class=$2 for update`, id, in.Failure, actor.Subject).Scan(&rowID, &payload)
			if errors.Is(err, pgx.ErrNoRows) {
				writeError(w, 409, "queue state or failure class changed")
				return
			}
			if err != nil {
				fail()
				return
			}
			if *in.Preview {
				continue
			}
			tag, err := tx.Exec(ctx, spec.update, rowID, actor.Subject)
			if err != nil || tag.RowsAffected() != 1 {
				fail()
				return
			}
			if _, err = tx.Exec(ctx, `insert into app_logs(category,level,actor_id,action,target,payload) values('security','warn',$1,$2,$3,$4::jsonb)`, actor.Subject, spec.action, fmt.Sprint(rowID), payload); err != nil {
				fail()
				return
			}
		}
		status := 200
		if !*in.Preview {
			status = 202
			if enqueueRequestActivityTx(r, tx) != nil || tx.Commit(ctx) != nil {
				fail()
				return
			}
		}
		writeJSON(w, status, map[string]any{"ids": in.IDs, "failureClass": in.Failure, "queued": !*in.Preview})
	}
}

func (s *Server) adminOSSStorage(w http.ResponseWriter, r *http.Request) {
	var summary json.RawMessage
	err := s.db.QueryRow(r.Context(), `select jsonb_build_object(
 'logicalBytes',(select coalesce(sum(size_bytes),0) from oss_files where status='active'),
 'sealedBytes',coalesce(sum(
  case when not exists(select from oss_object_deletion_outbox q where q.bucket=b.bucket and q.endpoint=b.endpoint and q.object_key=b.sealed_source_key and q.outcome='removed') then source_verified_size_bytes else 0 end+
  case when stored_object_key<>sealed_source_key and not exists(select from oss_object_deletion_outbox q where q.bucket=b.bucket and q.endpoint=b.endpoint and q.object_key=b.stored_object_key and q.outcome='removed') then stored_verified_size_bytes else 0 end) filter(where status='committed'),0),
 'pendingRawBytes',coalesce((select sum(p.source_verified_size_bytes) from oss_upload_byte_bindings p
 join oss_upload_maintenance_actions a on a.binding_id=p.id and a.operation='promote' and a.state='promoted' and a.source_key<>a.target_key
 where p.raw_role='stored' and p.status='committed' and not exists(select from oss_raw_retirements v where v.object_key=a.source_key and v.removed_at is not null)
 and not exists(select from oss_object_deletion_outbox q where q.legacy_source_binding_id=p.id and q.outcome='removed')),0)+coalesce(sum(case when raw_role='stored' then stored_verified_size_bytes else source_verified_size_bytes end) filter(where status='committed' and r.removed_at is null and not exists(select from oss_object_deletion_outbox q where q.raw_upload_binding_id=b.id and q.object_key=b.upload_object_key and q.outcome='removed')),0),
 'candidateBytes',coalesce(sum(declared_size_bytes+case when stored_object_key<>sealed_source_key then coalesce(stored_verified_size_bytes,0) else 0 end) filter(where status in ('preparing','cleanup_pending')),0),
 'oldestDueAt',min(lease_expires_at) filter(where status in ('cleanup_pending','discarded') and lease_expires_at<now()),
 'holdCount',count(*) filter(where reconcile_hold<>''),'holds',(select coalesce(jsonb_agg(h),'[]') from
 (select id,reconcile_hold as reason,lease_expires_at as "nextAttemptAt" from oss_upload_byte_bindings where reconcile_hold<>'' order by lease_expires_at,id limit 100) h))
 from oss_upload_byte_bindings b left join oss_raw_retirements r on r.object_key=b.upload_object_key and r.binding_id=b.id`).Scan(&summary)
	if err != nil {
		writeError(w, 500, "storage inventory unavailable")
		return
	}
	writeJSON(w, 200, summary)
}

func (s *Server) recheckOSSCandidate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ctx := r.Context()
	if len(id) != 36 || strings.Trim(id, "0123456789abcdef-") != "" {
		writeError(w, 400, "invalid candidate")
		return
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeError(w, 500, "cannot begin recheck")
		return
	}
	defer tx.Rollback(ctx)
	actor, ok := requireCurrentWritePermission(w, r, tx, "admin.config.write")
	if !ok {
		return
	}
	tag, err := tx.Exec(ctx, `update oss_upload_byte_bindings set lease_expires_at=clock_timestamp() where id::text=$1 and reconcile_hold<>'' and status in ('discarded','cleanup_pending') and file_id is null`, id)
	if err != nil || tag.RowsAffected() != 1 {
		writeError(w, 409, "candidate is not held")
		return
	}
	if _, err = tx.Exec(ctx, `insert into app_logs(category,level,actor_id,action,target) values('security','warn',$1,'oss_candidate_recheck',$2)`, actor.Subject, id); err != nil || enqueueRequestActivityTx(r, tx) != nil || tx.Commit(ctx) != nil {
		writeError(w, 500, "cannot persist candidate recheck")
		return
	}
	writeJSON(w, 202, map[string]any{"queued": true})
}

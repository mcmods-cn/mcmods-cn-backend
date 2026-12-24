package httpapi

import (
	"errors"
	"github.com/jackc/pgx/v5"
	"math"
	"net/http"
	"time"
)

var errHistoryCursor = errors.New("invalid report history cursor")

type reportHistory struct {
	evidence, reviews, actions, related, timeline []map[string]any
	next                                          string
}

func readReportHistory(r *http.Request, tx pgx.Tx, id string) (reportHistory, error) {
	h := reportHistory{evidence: []map[string]any{}, reviews: []map[string]any{}}
	q := r.URL.Query()
	limit, ok := parsePageLimit(q.Get("historyLimit"), 50, 100)
	scope := "report-history:" + id
	cursor, err := parseUserCursor(q.Get("historyCursor"), scope)
	if !ok || err != nil || len(q["historyCursor"]) > 1 || len(q["historyLimit"]) > 1 || q.Get("historyCursor") != "" && cursor.ID <= 0 {
		return h, errHistoryCursor
	}
	if cursor.ID == 0 {
		cursor.At = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)
		cursor.ID = math.MaxInt64
		cursor.Kind = "review"
	}
	if cursor.Kind != "review" && cursor.Kind != "assignment" {
		return h, errHistoryCursor
	}
	var batch pgx.Batch
	var sets []*[]map[string]any
	queue := func(dest *[]map[string]any, sql string, args ...any) {
		batch.Queue(sql, args...)
		sets = append(sets, dest)
	}
	if claimsAllow(currentClaims(r), "report.evidence.view") {
		queue(&h.evidence, `select e.public_id,e.original_name,e.content_type,e.byte_size,e.sha256,e.scan_status,e.status,e.created_at,e.deleted_at
 from report_evidence e join reports r on r.id=e.report_id where r.public_id=$1 order by e.id limit 100`, id)
	}
	queue(&h.timeline, `with target as (select id from reports where public_id=$1)
 (select a.created_at,a.id,'assignment' kind,a.action,a.reason,p.public_id previous_id,p.username previous_name,
 u.public_id assignee_id,u.username assignee_name,null::text conclusion,null::text note,null::text reviewer_id,null::text reviewer_name
 from report_assignment_events a join users u on u.id=a.assignee_id left join users p on p.id=a.previous_assignee_id
 where a.report_id=(select id from target) and (a.created_at,a.id,'assignment'::text)<($2,$3,$4)
 order by a.created_at desc,a.id desc limit $5)
 union all
 (select v.created_at,v.id,'review',null,null,null,null,null,null,v.conclusion,v.note,u.public_id,u.username
 from report_reviews v join users u on u.id=v.reviewer_id
 where v.report_id=(select id from target) and (v.created_at,v.id,'review'::text)<($2,$3,$4)
 order by v.created_at desc,v.id desc limit $5)
 order by created_at desc,id desc,kind desc limit $5`, id, cursor.At, cursor.ID, cursor.Kind, limit+1)
	queue(&h.actions, `select a.public_id,a.action_type,a.target_type,a.target_public_id,a.reason,a.created_at,u.public_id actor_id,u.username actor_name
 from moderation_actions a join reports r on r.id=a.report_id join users u on u.id=a.actor_id where r.public_id=$1 order by a.created_at desc,a.id desc limit 100`, id)
	queue(&h.related, `select related.public_id,related.reason_code,related.status,related.created_at,reporter.username as reporter_name
 from reports current join reports related on related.target_type=current.target_type and related.target_public_id=current.target_public_id and related.id<>current.id
 join users reporter on reporter.id=related.reporter_id where current.public_id=$1 order by related.created_at desc,related.id desc limit 20`, id)
	results := tx.SendBatch(r.Context(), &batch)
	defer results.Close()
	for _, dest := range sets {
		rows, e := results.Query()
		if e != nil {
			return h, e
		}
		*dest, e = collectSimpleRows(rows)
		if e != nil {
			return h, e
		}
	}
	if len(h.timeline) > limit {
		h.timeline = h.timeline[:limit]
		last := h.timeline[limit-1]
		h.next = userPageCursor{At: last["created_at"].(time.Time), ID: last["id"].(int64), Kind: last["kind"].(string)}.encode(scope)
	}
	for _, item := range h.timeline {
		delete(item, "id")
		if item["kind"] == "review" {
			h.reviews = append(h.reviews, item)
		}
	}
	return h, results.Close()
}

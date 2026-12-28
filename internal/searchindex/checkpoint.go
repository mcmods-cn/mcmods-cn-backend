package searchindex

import (
	"context"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"math/rand/v2"
	"net/http"
	"net/url"
)

func searchFailure(err error) string {
	var status *statusError
	var reject *rejectedDocument
	switch {
	case errors.As(err, &status):
		return fmt.Sprintf("provider_http_%d", status.Status)
	case errors.As(err, &reject):
		return fmt.Sprintf("document_rejected_%d", reject.code)
	case errors.Is(err, context.DeadlineExceeded):
		return "projection_timeout"
	case errors.Is(err, context.Canceled):
		return "projection_canceled"
	}
	return "projection_failed"
}
func (c *Client) KindUnavailable(kind string) bool {
	if c == nil {
		return true
	}
	m := c.unhealthy.Load()
	return m != nil && (*m)[kind]
}

// Only the leased writer advances this document. Readers never write to
// Typesense. Restoring older bytes under an unchanged alias breaks the pair.
func (c *Client) checkMarker(ctx context.Context, name string, expected int64) (bool, error) {
	var doc struct {
		ID int64 `json:"internal_id"`
	}
	err := c.request(ctx, http.MethodGet, "/collections/"+url.PathEscape(name)+"/documents/mcmods_checkpoint", nil, nil, &doc)
	if isStatus(err, 404) {
		return false, nil
	}
	return doc.ID == expected && expected < 0, err
}
func (w *Worker) writeMarker(ctx context.Context, r searchCollectionRegistration, name string) error {
	marker := -1 - rand.Int64N(1<<51)
	doc := map[string]any{"id": "mcmods_checkpoint"}
	for _, f := range r.schema.Fields {
		switch f.Type {
		case "string":
			doc[f.Name] = "checkpoint"
		case "string[]":
			doc[f.Name] = []string{}
		case "bool":
			doc[f.Name] = false
		default:
			doc[f.Name] = 0
		}
	}
	doc["internal_id"] = marker
	if err := w.client.ImportDocuments(ctx, name, []map[string]any{doc}); err != nil {
		return err
	}
	ok, err := w.client.checkMarker(ctx, name, marker)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("projection marker readback failed")
	}
	_, err = w.db.Exec(ctx, `insert into search_checkpoints(collection_name,marker) values($1,$2)
 on conflict(collection_name) do update set marker=excluded.marker,written_at=now()`, name, marker)
	return err
}
func (w *Worker) markerCurrent(ctx context.Context, name string) (bool, error) {
	var marker int64
	err := w.db.QueryRow(ctx, `select marker from search_checkpoints where collection_name=$1`, name).Scan(&marker)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return w.client.checkMarker(ctx, name, marker)
}
func (w *Worker) checkFreshness(ctx context.Context) error {
	rows, err := w.db.Query(ctx, `select s.collection_kind,s.collection_name,c.marker, c.written_at>now()-interval '60 seconds'
 from search_index_state s join search_checkpoints c using(collection_name)`)
	if err != nil {
		return err
	}
	type checkpoint struct {
		Kind, Name string
		Marker     int64
		Fresh      bool
	}
	checks, err := pgx.CollectRows(rows, pgx.RowToStructByPos[checkpoint])
	if err != nil {
		return err
	}
	if len(checks) != len(searchRegistry) {
		return errors.New("missing writer checkpoint")
	}
	unavailable := map[string]bool{}
	for _, cp := range checks {
		if !cp.Fresh {
			unavailable[cp.Kind] = true
		}
	}
	rows, err = w.db.Query(ctx, `select distinct document_type from search_index_queue where not isfinite(available_at) or created_at<now()-interval '90 seconds'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var t string
		if err = rows.Scan(&t); err != nil {
			return err
		}
		r, _, e := registeredDocument(t)
		if e != nil {
			return e
		}
		unavailable[r.kind] = true
	}
	if err = rows.Err(); err != nil {
		return err
	}
	w.client.unhealthy.Store(&unavailable)
	if len(unavailable) >= len(searchRegistry) {
		return errors.New("writer checkpoints stale")
	}
	return nil
}

package httpapi

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"mcmods-cn-backend/internal/mailer"
	"mcmods-cn-backend/internal/queue"
)

// Commit the reservation before touching SMTP. A crash leaves the event
// inspectable and prevents a second worker from sending an uncertain delivery.
func deliverNotificationEmail(ctx context.Context, db *pgxpool.Pool, send func() error) error {
	operationID := queue.OperationIDFromContext(ctx)
	if operationID == "" {
		return errors.New("notification email is missing its delivery event")
	}
	tag, err := db.Exec(ctx, `insert into processed_events(consumer,event_id,event_type)
		values('notification.email',$1,'reconcile_required') on conflict(consumer,event_id)
 do update set event_type='reconcile_required',processed_at=clock_timestamp() where processed_events.event_type='explicitly_rejected'`, operationID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		var state string
		if err = db.QueryRow(ctx, `select event_type from processed_events where consumer='notification.email' and event_id=$1`, operationID).Scan(&state); err != nil {
			return err
		}
		if state == "accepted" {
			return nil
		}
		return mailer.ErrAcceptanceUnknown
	}

	sendErr := send()
	if errors.Is(sendErr, mailer.ErrAcceptanceUnknown) {
		return sendErr
	}
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if sendErr == nil {
		tag, err = db.Exec(settle, `update processed_events set event_type='accepted',processed_at=now()
			where consumer='notification.email' and event_id=$1 and event_type='reconcile_required'`, operationID)
	} else {
		// A known rejection (including preflight) can be retried normally.
		tag, err = db.Exec(settle, `update processed_events set event_type='explicitly_rejected',processed_at=now()
			where consumer='notification.email' and event_id=$1 and event_type='reconcile_required'`, operationID)
	}
	if err == nil && tag.RowsAffected() != 1 {
		err = errors.New("notification email reservation changed before settlement")
	}
	return errors.Join(sendErr, err)
}

type mailReview struct {
	OperationID string    `json:"operationId"`
	DeliveryID  string    `json:"deliveryId"`
	State       string    `json:"state"`
	ReservedAt  time.Time `json:"reservedAt"`
}

func (s *Server) emailReconciliation(w http.ResponseWriter, r *http.Request) {
	rows, err := s.db.Query(r.Context(), `select event_id,processed_at from processed_events where consumer='notification.email'
 and event_type in ('reconcile_required','smtp.attempt') order by processed_at,event_id limit 100`)
	if err != nil {
		writeError(w, 503, "mail ledger unavailable")
		return
	}
	defer rows.Close()
	items := []mailReview{}
	for rows.Next() {
		item := mailReview{State: "reconcile_required"}
		if rows.Scan(&item.OperationID, &item.ReservedAt) != nil {
			writeError(w, 503, "mail ledger unavailable")
			return
		}
		item.DeliveryID = mailer.DeliveryID(item.OperationID)
		items = append(items, item)
	}
	if rows.Err() != nil {
		writeError(w, 503, "mail ledger unavailable")
		return
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

// Confirmation closes the uncertainty window. No generic "retry unknown"
// action exists: absence of provider evidence cannot prove non-acceptance.
func (s *Server) confirmEmailAccepted(w http.ResponseWriter, r *http.Request) {
	var request struct {
		OperationID string    `json:"operationId"`
		DeliveryID  string    `json:"deliveryId"`
		Evidence    string    `json:"evidence"`
		ReservedAt  time.Time `json:"reservedAt"`
	}
	if decodeJSON(r, &request) != nil || request.OperationID == "" || request.DeliveryID != mailer.DeliveryID(request.OperationID) || request.ReservedAt.IsZero() || strings.TrimSpace(request.Evidence) == "" || len(request.Evidence) > 256 {
		writeError(w, 400, "matching reservation and acceptance evidence required")
		return
	}
	ctx := r.Context()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		writeError(w, 503, "mail ledger unavailable")
		return
	}
	defer tx.Rollback(ctx)
	actor, err := resolveNATSWriter(ctx, tx, currentClaims(r))
	if err != nil {
		writeError(w, 403, "permission denied")
		return
	}
	var matched string
	err = tx.QueryRow(ctx, `update processed_events set event_type='accepted',processed_at=now() where consumer='notification.email'
 and event_id=$1 and processed_at=$2 and processed_at<now()-interval '2 minutes' and event_type in ('reconcile_required','smtp.attempt') returning event_id`, request.OperationID, request.ReservedAt).Scan(&matched)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 409, "reservation changed or still in flight")
		return
	}
	if err == nil {
		_, err = tx.Exec(ctx, `update nats_outbox set consumed_at=now(),check_after=null,updated_at=now()
			where operation_id=$1 and subject='notifications' and consumed_at is null`, matched)
	}
	if err == nil {
		_, err = tx.Exec(ctx, `insert into app_logs(category,level,actor_id,action,target,payload)
 values('security','warn',$1,'smtp_acceptance_confirmed',$2,jsonb_build_object('deliveryId',$3::text,'evidence',$4::text))`, actor.Subject, matched, request.DeliveryID, request.Evidence)
	}
	if err == nil {
		err = enqueueRequestActivityTx(r, tx)
	}
	if err != nil || tx.Commit(ctx) != nil {
		writeError(w, 503, "could not confirm mail acceptance")
		return
	}
	writeJSON(w, 200, map[string]string{"state": "smtp.accepted", "operationId": matched})
}

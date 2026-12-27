package httpapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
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
	return deliverReservedEmail(ctx, db, 0, send)
}

func deliverReservedEmail(ctx context.Context, db *pgxpool.Pool, noticeID int64, send func() error) error {
	operationID := queue.OperationIDFromContext(ctx)
	if operationID == "" {
		return errors.New("notification email is missing its delivery event")
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if noticeID > 0 {
		// Admission and cancellation serialize on the campaign. Once admitted
		// (reservation committed), a send is in flight and cannot be recalled.
		var cancelled bool
		err = tx.QueryRow(ctx, `select cancelled_at is not null from broadcast_mail_status where notification_id=$1 for share`, noticeID).Scan(&cancelled)
		if err != nil {
			return err
		}
		if cancelled {
			return nil
		}
	}
	tag, err := tx.Exec(ctx, `insert into processed_events(consumer,event_id,event_type)
		values('notification.email',$1,'reconcile_required') on conflict(consumer,event_id)
 do update set event_type='reconcile_required',processed_at=clock_timestamp() where processed_events.event_type='explicitly_rejected'`, operationID)
	if err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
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

	// A panic after DATA is just as ambiguous as a lost acceptance reply.
	// Keep the committed operation fence until explicit reconciliation.
	sendErr := func() (outcome error) {
		defer func() {
			if recover() != nil {
				outcome = mailer.ErrAcceptanceUnknown
			}
		}()
		return send()
	}()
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

type mailCursor struct {
	At     time.Time `json:"t"`
	ID     string    `json:"i"`
	Filter string    `json:"f"`
	Phase  string    `json:"p"`
}
type mailReview struct {
	EligibleAt  time.Time `json:"eligibleAt"`
	Actionable  bool      `json:"actionable"`
	Phase       string    `json:"phase"`
	OperationID string    `json:"operationId"`
	DeliveryID  string    `json:"deliveryId"`
	State       string    `json:"state"`
	ReservedAt  time.Time `json:"reservedAt"`
}

func (s *Server) emailReconciliation(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter := strings.TrimSpace(q.Get("operationId"))
	phase := q.Get("phase")
	limit, valid := parsePageLimit(q.Get("limit"), 100, 100)
	if !valid || len(filter) > 256 || !stringIn(phase, "", "pending", "in_flight") {
		writeError(w, 400, "invalid reconciliation filter")
		return
	}
	var cursor mailCursor
	if raw := q.Get("cursor"); raw != "" {
		data, err := base64.RawURLEncoding.DecodeString(raw)
		if len(raw) > 2048 || err != nil || json.Unmarshal(data, &cursor) != nil || cursor.At.IsZero() || cursor.ID == "" || cursor.Filter != filter || cursor.Phase != phase {
			writeError(w, 400, "invalid reconciliation cursor")
			return
		}
	}
	rows, err := s.db.Query(r.Context(), `select event_id,processed_at,processed_at+interval '2 minutes',processed_at<=now()-interval '2 minutes'
 from processed_events where consumer='notification.email' and event_type in ('reconcile_required','smtp.attempt')
 and ($1='' or event_id=$1) and (processed_at,event_id)>($2,$3)
 and ($4='' or (processed_at<=now()-interval '2 minutes')=($4='pending')) order by processed_at,event_id limit $5`, filter, cursor.At, cursor.ID, phase, limit+1)
	if err != nil {
		writeError(w, 503, "mail ledger unavailable")
		return
	}
	defer rows.Close()
	items := []mailReview{}
	for rows.Next() {
		item := mailReview{State: "reconcile_required"}
		if rows.Scan(&item.OperationID, &item.ReservedAt, &item.EligibleAt, &item.Actionable) != nil {
			writeError(w, 503, "mail ledger unavailable")
			return
		}
		item.Phase = "in_flight"
		if item.Actionable {
			item.Phase = "pending"
		}
		item.DeliveryID = mailer.DeliveryID(item.OperationID)
		items = append(items, item)
	}
	if rows.Err() != nil {
		writeError(w, 503, "mail ledger unavailable")
		return
	}
	next := ""
	if len(items) > limit {
		items = items[:limit]
		last := items[limit-1]
		raw, _ := json.Marshal(mailCursor{last.ReservedAt, last.OperationID, filter, phase})
		next = base64.RawURLEncoding.EncodeToString(raw)
	}
	writeJSON(w, 200, map[string]any{"items": items, "nextCursor": next, "hasMore": next != "", "limit": limit})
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
		writeMailConfirmationActorError(w, err)
		return
	}
	var matched string
	err = tx.QueryRow(ctx, `update processed_events set event_type='accepted',processed_at=now() where consumer='notification.email'
 and event_id=$1 and processed_at=$2 and processed_at<=now()-interval '2 minutes' and event_type in ('reconcile_required','smtp.attempt') returning event_id`, request.OperationID, request.ReservedAt).Scan(&matched)
	if errors.Is(err, pgx.ErrNoRows) {
		var flight bool
		if e := tx.QueryRow(ctx, `select exists(select from processed_events where consumer='notification.email' and event_id=$1 and processed_at=$2 and event_type in ('reconcile_required','smtp.attempt') and processed_at>now()-interval '2 minutes')`, request.OperationID, request.ReservedAt).Scan(&flight); e != nil {
			writeError(w, 503, "mail ledger unavailable")
			return
		}
		if flight {
			writeAPIError(w, 409, "MAIL_IN_FLIGHT", "reservation is still in flight", 0, map[string]any{"eligibleAt": request.ReservedAt.Add(2 * time.Minute)})
		} else {
			writeAPIError(w, 409, "MAIL_RESERVATION_CHANGED", "refresh the mail reservation", 0, nil)
		}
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

func writeMailConfirmationActorError(w http.ResponseWriter, err error) {
	if errors.Is(err, errNATSConfigWriteForbidden) {
		err = errWritePermissionDenied
	}
	writeCurrentWriteActorFailure(w, err)
}

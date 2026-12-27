package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"net/http"
)

var errArchivedReceipt = errors.New("original acknowledgement expired, request key remains reserved")
var errIntentConflict = errors.New("operation key already used for a different request")
var errTicketReplayed = errors.New("download ticket already recorded")

type requestReceipt struct {
	actor       int64
	action, key string
}

// Persist only the digest and the small, public acknowledgement. In particular,
// an outbox event or a receipt must never become a second store of private text.
func (op requestReceipt) claim(ctx context.Context, tx pgx.Tx, intent any) (json.RawMessage, error) {
	raw, err := json.Marshal(intent)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(raw)
	tag, err := tx.Exec(ctx, `insert into request_receipts(actor_id,action,operation_key,intent_digest)
 values($1,$2,$3,$4) on conflict do nothing`, op.actor, op.action, op.key, digest[:])
	if err != nil || tag.RowsAffected() == 1 {
		return nil, err
	}
	var match bool
	var reply json.RawMessage
	err = tx.QueryRow(ctx, `select intent_digest=$4,result from request_receipts where actor_id=$1 and action=$2 and operation_key=$3`, op.actor, op.action, op.key, digest[:]).Scan(&match, &reply)
	if err != nil {
		return nil, err
	}
	if !match {
		return nil, errIntentConflict
	}
	if len(reply) == 0 {
		return nil, errArchivedReceipt
	}
	return reply, nil
}
func (op requestReceipt) complete(ctx context.Context, tx pgx.Tx, result any) error {
	tag, err := tx.Exec(ctx, `update request_receipts set result=$4,completed_at=clock_timestamp() where actor_id=$1 and action=$2 and operation_key=$3 and completed_at is null`, op.actor, op.action, op.key, result)
	if err == nil && tag.RowsAffected() != 1 {
		return errors.New("missing receipt")
	}
	return err
}
func writeReceiptFailure(w http.ResponseWriter, err error) {
	if errors.Is(err, errArchivedReceipt) {
		writeAPIError(w, 409, "RECEIPT_ARCHIVED", err.Error(), 0, nil)
		return
	}
	if errors.Is(err, errIntentConflict) {
		writeAPIError(w, 409, "IDEMPOTENCY_KEY_CONFLICT", err.Error(), 0, nil)
		return
	}
	writeError(w, 500, "failed to persist operation receipt")
}
func serializationFailure(err error) bool {
	var e *pgconn.PgError
	return errors.As(err, &e) && e.Code == "40001"
}

// Acquire the receipt before resolving mutable references. A competing
// REPEATABLE READ insert must restart with a fresh snapshot after 40001.
func (s *Server) beginReceipt(w http.ResponseWriter, r *http.Request, op requestReceipt, intent any, status int, opts pgx.TxOptions) pgx.Tx {
	for attempt := 0; attempt < 3; attempt++ {
		tx, err := s.db.BeginTx(r.Context(), opts)
		if err != nil {
			writeReceiptFailure(w, err)
			return nil
		}
		prior, err := op.claim(r.Context(), tx, intent)
		if err == nil && prior == nil {
			return tx
		}
		tx.Rollback(r.Context())
		if serializationFailure(err) {
			continue
		}
		if err != nil {
			writeReceiptFailure(w, err)
			return nil
		}
		skipRequestActivity(r)
		writeJSON(w, status, prior)
		return nil
	}
	writeError(w, 503, "retry operation with the same key")
	return nil
}

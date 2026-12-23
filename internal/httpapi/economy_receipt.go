package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
)

func economyIdempotencyKey(w http.ResponseWriter, r *http.Request, body string) (string, bool) {
	return requiredRequestKey(w, r, body)
}

func requiredRequestKey(w http.ResponseWriter, r *http.Request, body string) (string, bool) {
	key, err := requestKey(r, body)
	if err != nil {
		writeAPIError(w, 400, "IDEMPOTENCY_KEY_INVALID", "supply one consistent idempotency key", 0, nil)
		return "", false
	}
	if key == "" {
		writeAPIError(w, 400, "IDEMPOTENCY_KEY_REQUIRED", "an idempotency key is required", 0, nil)
		return "", false
	}
	if strings.IndexFunc(key, func(r rune) bool { return r < 0x21 || r > 0x7e }) >= 0 {
		writeAPIError(w, 400, "IDEMPOTENCY_KEY_INVALID", "the idempotency key must be 1 to 128 visible ASCII characters", 0, nil)
		return "", false
	}
	return key, true
}

// A conflicting INSERT waits for the owner to commit or roll back. The
// subsequent READ COMMITTED statement sees the winner's complete receipt.
func claimEconomyReceipt(w http.ResponseWriter, r *http.Request, tx pgx.Tx, userID int64, key string, intent any) (int64, bool) {
	raw, err := json.Marshal(intent)
	if err != nil {
		writeError(w, 500, "failed to encode economy operation")
		return 0, false
	}
	var id int64
	err = tx.QueryRow(r.Context(), `insert into economy_operation_receipts(user_id,operation_key,intent,operation_type,intent_digest) values($1,$2,$3::jsonb,$3::jsonb->>0,sha256(convert_to($3::jsonb::text,'UTF8')))
		on conflict(user_id,operation_key) do nothing returning id`, userID, key, raw).Scan(&id)
	if err == nil {
		return id, true
	}
	if errors.Is(err, pgx.ErrNoRows) {
		var matches bool
		var response json.RawMessage
		err = tx.QueryRow(r.Context(), `select intent_digest=sha256(convert_to($3::jsonb::text,'UTF8')),response from economy_operation_receipts where user_id=$1 and operation_key=$2`, userID, key, raw).Scan(&matches, &response)
		if err == nil {
			if !matches {
				writeAPIError(w, 409, "IDEMPOTENCY_KEY_CONFLICT", "this key was used for a different economy operation", 0, nil)
				return 0, false
			}
			if len(response) == 0 {
				writeAPIError(w, 409, "RECEIPT_ARCHIVED", "operation already completed", 0, nil)
				return 0, false
			}
			if len(response) > 0 {
				skipRequestActivity(r)
				writeJSON(w, 200, response)
				return 0, false
			}
		}
	}
	writeError(w, 500, "failed to read economy operation receipt")
	return 0, false
}

func commitEconomyReceipt(ctx context.Context, tx pgx.Tx, id int64, response any) error {
	raw, err := json.Marshal(response)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `update economy_operation_receipts set response=$2::jsonb,completed_at=clock_timestamp() where id=$1`, id, raw); err != nil {
		return err
	}
	// Keep at least 90 days of verbatim replay. Reclaim payloads in
	// bounded batches, retaining keys and canonical intent digests indefinitely.
	if _, err = tx.Exec(ctx, `with expired as (select id from economy_operation_receipts
 where archived_at is null and completed_at<now()-interval '90 days'
 order by completed_at limit 8 for update skip locked)
 update economy_operation_receipts set intent=null,response=null,archived_at=now() where id in(select id from expired)`); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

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
	headers := r.Header.Values("Idempotency-Key")
	header := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	body = strings.TrimSpace(body)
	if len(headers) > 1 || (header != "" && body != "" && header != body) {
		writeAPIError(w, 400, "IDEMPOTENCY_KEY_INVALID", "supply one consistent idempotency key", 0, nil)
		return "", false
	}
	key := defaultString(header, body)
	if key == "" {
		writeAPIError(w, 400, "IDEMPOTENCY_KEY_REQUIRED", "an idempotency key is required", 0, nil)
		return "", false
	}
	if len(key) > 128 || strings.IndexFunc(key, func(r rune) bool { return r < 0x21 || r > 0x7e }) >= 0 {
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
	err = tx.QueryRow(r.Context(), `insert into economy_operation_receipts(user_id,operation_key,intent) values($1,$2,$3::jsonb)
		on conflict(user_id,operation_key) do nothing returning id`, userID, key, raw).Scan(&id)
	if err == nil {
		return id, true
	}
	if errors.Is(err, pgx.ErrNoRows) {
		var matches bool
		var response json.RawMessage
		err = tx.QueryRow(r.Context(), `select intent=$3::jsonb,response from economy_operation_receipts where user_id=$1 and operation_key=$2`, userID, key, raw).Scan(&matches, &response)
		if err == nil {
			if !matches {
				writeAPIError(w, 409, "IDEMPOTENCY_KEY_CONFLICT", "this key was used for a different economy operation", 0, nil)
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
	if _, err = tx.Exec(ctx, `update economy_operation_receipts set response=$2::jsonb where id=$1`, id, raw); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

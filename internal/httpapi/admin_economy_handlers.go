package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/activity"
)

type adminBalanceAdjustmentRequest struct {
	CurrencyCode    string `json:"currencyCode"`
	Mode            string `json:"mode"`
	IdempotencyKey  string `json:"idempotencyKey"`
	ExpectedBalance *int64 `json:"expectedBalance,omitempty"`
	Amount          *int64 `json:"amount"`
	Reason          string `json:"reason"`
}

func (s *Server) adminUserBalances(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.pathUserIdentity(w, r)
	if !ok {
		return
	}
	rows, err := s.db.Query(r.Context(), `select currency.public_id,currency.code,currency.name,currency.icon,
		coalesce(balance.balance,0),currency.status
		from currencies currency left join user_currency_balances balance
		on balance.currency_id=currency.id and balance.user_id=$1
		where currency.status='active' order by currency.display_order,currency.id`, identity.InternalID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load user balances")
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var publicID, code, name, icon, status string
		var balance int64
		if err = rows.Scan(&publicID, &code, &name, &icon, &balance, &status); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode user balances")
			return
		}
		items = append(items, map[string]any{
			"publicId": publicID, "code": code, "name": name, "icon": icon,
			"balance": balance, "status": status,
		})
	}
	if err = rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load user balances")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) adjustAdminUserBalance(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.pathUserIdentity(w, r)
	if !ok {
		return
	}
	var request adminBalanceAdjustmentRequest
	if decodeJSON(r, &request) != nil {
		writeError(w, http.StatusBadRequest, "invalid balance adjustment")
		return
	}
	request.CurrencyCode = normalizeCode(request.CurrencyCode)
	request.Mode = strings.ToLower(strings.TrimSpace(request.Mode))
	request.Reason = strings.TrimSpace(request.Reason)
	key, ok := economyIdempotencyKey(w, r, request.IdempotencyKey)
	if !ok {
		return
	}
	if request.CurrencyCode == "" || (request.Mode != "set" && request.Mode != "adjust") ||
		request.Amount == nil || (request.Mode == "set" && (*request.Amount < 0 || *request.Amount > maxCurrencyBalance || request.ExpectedBalance == nil || *request.ExpectedBalance < 0)) ||
		(request.Mode == "adjust" && (*request.Amount == 0 || request.ExpectedBalance != nil)) ||
		request.Reason == "" || len(request.Reason) > 500 {
		writeError(w, http.StatusBadRequest, "invalid balance adjustment")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to begin balance adjustment")
		return
	}
	defer tx.Rollback(r.Context())
	claims, allowed := requireCurrentWritePermission(w, r, tx, "economy.balance.write")
	if !allowed {
		return
	}
	actor := claims.Subject
	receipt, ok := claimEconomyReceipt(w, r, tx, actor, key, []any{"admin_adjustment", identity.InternalID, request.CurrencyCode, request.Mode, *request.Amount, request.ExpectedBalance, request.Reason})
	if !ok {
		return
	}
	var currencyID int64
	if err = tx.QueryRow(r.Context(), `select id from currencies where code=$1 and status='active' for share`, request.CurrencyCode).Scan(&currencyID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusBadRequest, "currency not found or disabled")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to resolve currency")
		return
	}
	current, err := lockCurrencyBalanceTx(r.Context(), tx, identity.InternalID, currencyID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to lock user balance")
		return
	}
	delta := *request.Amount
	if request.Mode == "set" {
		if current != *request.ExpectedBalance {
			writeAPIError(w, 409, "BALANCE_CHANGED", "balance changed since it was read", 0, map[string]any{"balance": current, "currencyCode": request.CurrencyCode})
			return
		}
		delta -= current
	}
	next := current
	if delta != 0 {
		next, err = applyLockedCurrencyBalanceChangeTx(r.Context(), tx, identity.InternalID, currencyID, current, delta,
			"admin_adjustment", nil, "admin_adjustment", strconv.FormatInt(receipt, 10), map[string]any{
				"reason": request.Reason, "administratorId": currentClaims(r).Subject,
			})
		if errors.Is(err, errCurrencyOutOfRange) {
			writeError(w, 409, "balance exceeds limit")
			return
		}
		if errors.Is(err, errInsufficientBalance) {
			writeError(w, http.StatusConflict, "balance cannot be negative")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to adjust user balance")
			return
		}
		if err = activity.EnqueueDurableTx(r.Context(), tx, activity.Event{UserID: currentClaims(r).Subject, ActionID: activity.ActionEdit,
			ObjectTypeID: activity.ObjectEconomy, ObjectEntityType: "user", ObjectInternalID: identity.InternalID}); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to persist balance activity")
			return
		}
	}
	response := map[string]any{"currencyCode": request.CurrencyCode, "previousBalance": current, "balance": next, "amountDelta": delta}
	if err = commitEconomyReceipt(r.Context(), tx, receipt, response); err != nil {
		writeError(w, 500, "failed to commit user balance")
		return
	}
	skipRequestActivity(r)
	writeJSON(w, 200, response)
}

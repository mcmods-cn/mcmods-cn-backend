package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"mcmods-cn-backend/internal/activity"
	"mcmods-cn-backend/internal/progression"
	"mcmods-cn-backend/internal/security"
)

const economyConfigSettingKey = "economy.config"
const economyConfigLockKey = "mcmods-cn-economy-configuration"

const (
	maxCurrencyAmount       int64 = 1_000_000_000_000
	maxCurrencyBalance      int64 = progression.MaxCurrencyBalance
	maxShopPurchaseQuantity       = 100
	maxInventoryQuantity          = 1_000_000
)

var errInactiveEconomyCurrency = errors.New("economy rule references a currency that is not active")

func isSupportedShopItemType(itemType string) bool {
	switch itemType {
	case "profile_background", "project_heat_boost", "server_heat_boost":
		return true
	default:
		return false
	}
}

type economyCheckinConfig struct {
	Enabled      bool   `json:"enabled"`
	Currency     string `json:"currency"`
	Amount       int64  `json:"amount"`
	MinimumHours int    `json:"minimumHours"`
}

type economyDownloadReward struct {
	Version            int64  `json:"version,omitempty"`
	ObjectType         string `json:"objectType"`
	Currency           string `json:"currency"`
	DownloadsPerReward int64  `json:"downloadsPerReward"`
	Amount             int64  `json:"amount"`
}

type economyConfigPayload struct {
	Checkin         economyCheckinConfig    `json:"checkin"`
	DownloadRewards []economyDownloadReward `json:"downloadRewards"`
}

type currencyPayload struct {
	PublicID       string         `json:"publicId,omitempty"`
	Code           string         `json:"code"`
	Name           string         `json:"name"`
	Description    string         `json:"description"`
	Icon           string         `json:"icon"`
	Translations   map[string]any `json:"translations"`
	TransferTaxBPS int            `json:"transferTaxBps"`
	Status         string         `json:"status"`
	DisplayOrder   int            `json:"displayOrder"`
}

type shopItemPayload struct {
	PublicID           string         `json:"publicId,omitempty"`
	Code               string         `json:"code"`
	ItemType           string         `json:"itemType"`
	Name               string         `json:"name"`
	Description        string         `json:"description"`
	Icon               string         `json:"icon"`
	Translations       map[string]any `json:"translations"`
	PriceCurrency      string         `json:"priceCurrency"`
	PriceAmount        int64          `json:"priceAmount"`
	PurchasePermission string         `json:"purchasePermission"`
	UsePermission      string         `json:"usePermission"`
	Config             map[string]any `json:"config"`
	Status             string         `json:"status"`
}

func collectEconomyBalances(rows checkedRows) ([]map[string]any, error) {
	defer rows.Close()
	balances := make([]map[string]any, 0)
	for rows.Next() {
		var publicID, code, name, icon string
		var balance int64
		if err := rows.Scan(&publicID, &code, &name, &icon, &balance); err != nil {
			return nil, fmt.Errorf("scan economy balance: %w", err)
		}
		balances = append(balances, map[string]any{
			"publicId": publicID, "code": code, "name": name, "icon": icon, "balance": balance,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate economy balances: %w", err)
	}
	return balances, nil
}

func (s *Server) publicCurrencies(w http.ResponseWriter, r *http.Request) {
	page, ok := readWindow(w, r, "", 50)
	if !ok {
		return
	}
	items, err := s.loadCurrencies(r.Context(), false, page)
	if errors.Is(err, errEconomyPageSize) {
		writeAPIError(w, 422, "PAGE_TOO_LARGE", "reduce limit", 0, map[string]int{"maxBytes": collectionResponseBytes})
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load currencies")
		return
	}
	writeCollection(w, items, page)
}

func (s *Server) publicShopItems(w http.ResponseWriter, r *http.Request) {
	page, ok := readWindow(w, r, "", 50)
	if !ok {
		return
	}
	items, err := s.loadShopItems(r.Context(), false, currentClaims(r).Subject, page)
	if errors.Is(err, errEconomyPageSize) {
		writeAPIError(w, 422, "PAGE_TOO_LARGE", "reduce limit", 0, map[string]int{"maxBytes": collectionResponseBytes})
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load shop items")
		return
	}
	writeCollection(w, items, page)
}

func (s *Server) userEconomyOverview(w http.ResponseWriter, r *http.Request) {
	bp, ok := readWindow(w, r, "balance", 50)
	if !ok {
		return
	}
	ip, ok := readWindow(w, r, "inventory", 50)
	if !ok {
		return
	}
	pp, ok := readWindow(w, r, "pending", 50)
	if !ok {
		return
	}
	userID := currentClaims(r).Subject
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		writeError(w, 500, "failed to load wallet")
		return
	}
	defer tx.Rollback(ctx)
	batch := &pgx.Batch{}
	batch.Queue(`select currency.public_id,currency.code,currency.name,currency.icon,coalesce(balance.balance,0)
 from currencies currency left join user_currency_balances balance on balance.currency_id=currency.id and balance.user_id=$1
 where currency.status='active' order by currency.display_order,currency.id limit $2 offset $3`, userID, bp.Limit+1, bp.Offset)
	batch.Queue(`select u.timezone,coalesce(x.experience,0),coalesce(x.level,0),c.claimed_at,coalesce(c.local_date::text,''),
 (select value from system_settings where key=$2),
 (select coalesce(jsonb_object_agg(code,total::text),'{}') from (select code,sum(remaining) total from (
 select currency_id,remaining from currency_reward_claims where user_id=$1 and remaining>0
 union all select currency_id,remaining from community_bounty_refund_claims where user_id=$1) claims join currencies on id=currency_id group by code order by code collate "C" limit $3 offset $4) due),
 (select coalesce(sum(amount),0)::text from pending_experience_rewards where user_id=$1)
 from users u left join user_experience x on x.user_id=u.id
 left join lateral (select claimed_at,local_date from user_checkins where user_id=u.id order by claimed_at desc limit 1)c on true where u.id=$1`, userID, economyConfigSettingKey, pp.Limit+1, pp.Offset)
	batch.Queue(`select item.public_id,item.code,item.item_type,item.name,item.icon,inventory.quantity,item.status,item.use_permission
 from user_inventory inventory join shop_items item on item.id=inventory.shop_item_id
 where inventory.user_id=$1 and inventory.quantity>0 order by item.name,item.id limit $2 offset $3`, userID, ip.Limit+1, ip.Offset)
	results := tx.SendBatch(ctx, batch)
	defer results.Close()
	rows, err := results.Query()
	if err != nil {
		writeError(w, 500, "failed to load balances")
		return
	}
	balances, err := collectEconomyBalances(rows)
	if err != nil {
		writeError(w, 500, "failed to load balances")
		return
	}
	var timezone, localDate, pendingExperience string
	var experience int64
	var level int
	var last *time.Time
	var raw []byte
	var pending map[string]string
	if err = results.QueryRow().Scan(&timezone, &experience, &level, &last, &localDate, &raw, &pending, &pendingExperience); err != nil {
		writeError(w, 500, "failed to load wallet")
		return
	}
	config := defaultEconomyConfig()
	if raw != nil {
		config, err = decodeEconomyConfig(raw)
		if err != nil {
			writeError(w, 500, "failed to load economy configuration")
			return
		}
	}
	now := time.Now()
	eligibleAt, checkedInToday := checkinEligibility(now, last, localDate, loadLocation(timezone), config.Checkin.MinimumHours)
	rows, err = results.Query()
	if err != nil {
		writeError(w, 500, "failed to load inventory")
		return
	}
	inventory, err := collectInventory(rows, currentClaims(r))
	if err != nil || results.Close() != nil || tx.Commit(ctx) != nil {
		writeError(w, 500, "failed to load inventory")
		return
	}
	balances = finishWindow(balances, &bp)
	inventory = finishWindow(inventory, &ip)
	if len(pending) > pp.Limit {
		var last string
		for code := range pending {
			if code > last {
				last = code
			}
		}
		delete(pending, last)
		pp.HasMore = true
		pp.NextOffset = pp.Offset + pp.Limit
	}
	writeLimitedPage(w, map[string]any{
		"balancePage": bp, "inventoryPage": ip, "pendingPage": pp,
		"balances": balances, "pendingCurrency": pending, "pendingExperience": pendingExperience,
		"experience": experience,
		"level":      level,
		"timezone":   timezone,
		"checkin": map[string]any{
			"enabled": config.Checkin.Enabled, "currency": config.Checkin.Currency,
			"canCheckin": config.Checkin.Enabled && claimsAllow(currentClaims(r), "economy.checkin") && !checkedInToday && (eligibleAt == nil || !now.Before(*eligibleAt)),
			"amount":     config.Checkin.Amount, "checkedInToday": checkedInToday, "eligibleAt": eligibleAt,
		},
		"inventory": inventory,
	}, collectionResponseBytes)
}

func (s *Server) userCurrencyTransactions(w http.ResponseWriter, r *http.Request) {
	limit := boundedLimit(r.URL.Query().Get("limit"), 30, 100)
	cursor, ok := walletCursor(w, r)
	if !ok {
		return
	}
	rows, err := s.db.Query(r.Context(), `select entry.id,currency.public_id,currency.code,currency.name,currency.icon,
		entry.amount_delta,entry.balance_after,entry.transaction_type,
		coalesce(counterparty.public_id,''),coalesce(counterparty.username,''),
		entry.reference_type,entry.reference_key,entry.created_at
		from currency_transactions entry
		join currencies currency on currency.id=entry.currency_id
		left join users counterparty on counterparty.id=entry.counterparty_user_id
		where entry.user_id=$1 and entry.id<$2
		order by entry.id desc limit $3`, currentClaims(r).Subject, cursor, limit+1)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load currency transactions")
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0, limit)
	var nextCursor string
	var lastID int64
	for rows.Next() {
		var id, amountDelta, balanceAfter int64
		var currencyPublicID, code, name, icon, transactionType string
		var counterpartyPublicID, counterpartyName, referenceType, referenceKey string
		var createdAt time.Time
		if err = rows.Scan(&id, &currencyPublicID, &code, &name, &icon, &amountDelta, &balanceAfter,
			&transactionType, &counterpartyPublicID, &counterpartyName, &referenceType, &referenceKey, &createdAt); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode currency transactions")
			return
		}
		if len(items) == limit {
			nextCursor = strconv.FormatInt(lastID, 10)
			break
		}
		items = append(items, map[string]any{
			"currency":    map[string]any{"publicId": currencyPublicID, "code": code, "name": name, "icon": icon},
			"amountDelta": amountDelta, "balanceAfter": balanceAfter, "transactionType": transactionType,
			"counterparty":  map[string]any{"publicId": counterpartyPublicID, "username": counterpartyName},
			"referenceType": referenceType, "referenceKey": referenceKey, "createdAt": createdAt,
		})
		lastID = id
	}
	if err = rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load currency transactions")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "nextCursor": nextCursor})
}

func (s *Server) userExperienceTransactions(w http.ResponseWriter, r *http.Request) {
	limit := boundedLimit(r.URL.Query().Get("limit"), 30, 100)
	cursor, ok := walletCursor(w, r)
	if !ok {
		return
	}
	rows, err := s.db.Query(r.Context(), `select id,amount_delta,experience_after,reason,reference_type,reference_key,created_at
		from experience_transactions
		where user_id=$1 and id<$2
		order by id desc limit $3`, currentClaims(r).Subject, cursor, limit+1)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load experience transactions")
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0, limit)
	var nextCursor string
	var lastID int64
	for rows.Next() {
		var id, amountDelta, experienceAfter int64
		var reason, referenceType, referenceKey string
		var createdAt time.Time
		if err = rows.Scan(&id, &amountDelta, &experienceAfter, &reason, &referenceType, &referenceKey, &createdAt); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to decode experience transactions")
			return
		}
		if len(items) == limit {
			nextCursor = strconv.FormatInt(lastID, 10)
			break
		}
		items = append(items, map[string]any{
			"amountDelta": amountDelta, "experienceAfter": experienceAfter, "reason": reason,
			"referenceType": referenceType, "referenceKey": referenceKey, "createdAt": createdAt,
		})
		lastID = id
	}
	if err = rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load experience transactions")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "nextCursor": nextCursor})
}

func (s *Server) checkIn(w http.ResponseWriter, r *http.Request) {
	userID := currentClaims(r).Subject
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to start check-in")
		return
	}
	defer tx.Rollback(r.Context())
	config, err := loadEconomyRewardConfigTx(r.Context(), tx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load economy configuration")
		return
	}
	if !config.Checkin.Enabled {
		writeError(w, http.StatusConflict, "check-in is disabled")
		return
	}

	// Serialize check-ins and timezone edits while admitting wallet ledger foreign keys.
	var timezone string
	if err = tx.QueryRow(r.Context(), `select timezone from users where id=$1 for no key update`, userID).Scan(&timezone); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load user timezone")
		return
	}
	location := loadLocation(timezone)
	now := time.Now().UTC()
	localDate := now.In(location).Format("2006-01-02")
	var lastClaim *time.Time
	var lastLocalDate string
	err = tx.QueryRow(r.Context(), `select claimed_at,local_date::text from user_checkins
		where user_id=$1 order by claimed_at desc limit 1`, userID).Scan(&lastClaim, &lastLocalDate)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusInternalServerError, "failed to load check-in history")
		return
	}
	eligible, today := checkinEligibility(now, lastClaim, lastLocalDate, location, config.Checkin.MinimumHours)
	if today {
		writeError(w, http.StatusConflict, "already checked in for the current local date")
		return
	}
	if eligible != nil && now.Before(*eligible) {
		writeError(w, http.StatusConflict, "check-in cooldown has not elapsed")
		return
	}
	tag, err := tx.Exec(r.Context(), `insert into user_checkins(user_id,local_date,timezone,claimed_at)
 values($1,$2::date,$3,$4) on conflict(user_id,local_date) do nothing`, userID, localDate, timezone, now)
	if err != nil {
		slog.Error("insert checkin", "error", err)
		writeError(w, 500, "failed to record check-in")
		return
	}
	if tag.RowsAffected() != 1 {
		writeError(w, 409, "already checked in for the current local date")
		return
	}
	balance, err := changeCurrencyBalanceTx(
		r.Context(), tx, userID, config.Checkin.Currency, config.Checkin.Amount,
		"checkin", nil, "checkin", localDate, nil,
	)
	if err != nil {
		writeCurrencyCreditFailure(w, err, "failed to grant check-in reward")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist economy activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit check-in")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"localDate": localDate, "timezone": timezone, "currency": config.Checkin.Currency,
		"amount": config.Checkin.Amount, "balance": balance,
	})
}

func (s *Server) transferCurrency(w http.ResponseWriter, r *http.Request) {
	var request struct {
		IdempotencyKey    string `json:"idempotencyKey"`
		Recipient         string `json:"recipient"`
		RecipientPublicID string `json:"recipientPublicId"`
		Currency          string `json:"currency"`
		Amount            int64  `json:"amount"`
	}
	if decodeJSON(r, &request) != nil {
		writeError(w, http.StatusBadRequest, "invalid transfer request")
		return
	}
	request.Recipient = strings.TrimSpace(request.Recipient)
	request.RecipientPublicID = strings.ToLower(strings.TrimSpace(request.RecipientPublicID))
	if request.Recipient != "" && request.RecipientPublicID != "" {
		writeError(w, http.StatusBadRequest, "supply either recipient or recipientPublicId")
		return
	}
	if request.RecipientPublicID != "" && !validCatalogPublicID(request.RecipientPublicID) {
		writeError(w, http.StatusBadRequest, "recipientPublicId is invalid")
		return
	}
	request.Currency = normalizeCode(request.Currency)
	if (request.Recipient == "" && request.RecipientPublicID == "") || request.Currency == "" || request.Amount <= 0 || request.Amount > maxCurrencyAmount {
		writeError(w, http.StatusBadRequest, "recipient, currency and an amount within the supported range are required")
		return
	}
	key, ok := economyIdempotencyKey(w, r, request.IdempotencyKey)
	if !ok {
		return
	}
	senderID := currentClaims(r).Subject
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to start transfer")
		return
	}
	defer tx.Rollback(r.Context())

	receiptID, ok := claimEconomyReceipt(w, r, tx, senderID, key, []any{"transfer", strings.ToLower(request.Recipient), request.RecipientPublicID, request.Currency, request.Amount})
	if !ok {
		return
	}
	var recipientID int64
	if request.RecipientPublicID != "" {
		err = tx.QueryRow(r.Context(), `select id from users where public_id=$1 and status='active'`, request.RecipientPublicID).Scan(&recipientID)
	} else {
		recipientID, err = resolveTransferRecipient(r.Context(), tx, request.Recipient)
	}
	if errors.Is(err, errAmbiguousTransferRecipient) {
		writeAPIError(w, http.StatusConflict, "TRANSFER_RECIPIENT_AMBIGUOUS", "recipient matches more than one account; use recipientPublicId", 0, nil)
		return
	}
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "recipient was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to resolve recipient")
		return
	}
	if recipientID == senderID {
		writeError(w, http.StatusBadRequest, "cannot transfer currency to yourself")
		return
	}
	var currencyID int64
	var taxBPS int
	if err = tx.QueryRow(r.Context(), `select id,transfer_tax_bps from currencies where code=$1 and status='active' for share`,
		request.Currency).Scan(&currencyID, &taxBPS); err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			writeError(w, 500, "failed to read currency")
			return
		}
		writeError(w, http.StatusBadRequest, "currency is unavailable")
		return
	}
	senderCurrent, recipientCurrent, err := lockCurrencyBalancesTx(r.Context(), tx, currencyID, senderID, recipientID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to lock balances")
		return
	}
	tax, received, amountErr := calculateTransferAmounts(request.Amount, taxBPS)
	if amountErr != nil {
		writeError(w, http.StatusBadRequest, "transfer amount is too small after tax")
		return
	}
	referenceKey := "operation:" + strconv.FormatInt(receiptID, 10)
	senderBalance, err := applyLockedCurrencyBalanceChangeTx(
		r.Context(), tx, senderID, currencyID, senderCurrent, -request.Amount, "transfer_out",
		&recipientID, "transfer", referenceKey, map[string]any{"tax": tax, "received": received},
	)
	if err != nil {
		if errors.Is(err, errInsufficientBalance) {
			writeError(w, http.StatusConflict, "insufficient balance")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to debit sender")
		return
	}
	_, err = applyLockedCurrencyBalanceChangeTx(
		r.Context(), tx, recipientID, currencyID, recipientCurrent, received, "transfer_in",
		&senderID, "transfer", referenceKey, map[string]any{"tax": tax, "sent": request.Amount},
	)
	if err != nil {
		writeCurrencyCreditFailure(w, err, "failed to credit recipient")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist economy activity")
		return
	}
	response := map[string]any{
		"currency": request.Currency, "amount": request.Amount, "tax": tax, "received": received,
		"senderBalance": senderBalance,
	}
	if err = commitEconomyReceipt(r.Context(), tx, receiptID, response); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit transfer")
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) purchaseShopItem(w http.ResponseWriter, r *http.Request) {
	var request struct {
		IdempotencyKey string          `json:"idempotencyKey"`
		ItemCode       string          `json:"itemCode"`
		Quantity       json.RawMessage `json:"quantity"`
	}
	if decodeJSON(r, &request) != nil {
		writeError(w, http.StatusBadRequest, "invalid purchase request")
		return
	}
	request.ItemCode = normalizeCode(request.ItemCode)
	quantity := 1
	if request.Quantity != nil {
		quantity = 0
		if json.Unmarshal(request.Quantity, &quantity) != nil || quantity < 1 || quantity > maxShopPurchaseQuantity {
			writeError(w, 400, "quantity must be an integer from 1 to 100")
			return
		}
	}
	key, ok := economyIdempotencyKey(w, r, request.IdempotencyKey)
	if !ok {
		return
	}
	userID := currentClaims(r).Subject
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to start purchase")
		return
	}
	defer tx.Rollback(r.Context())
	receiptID, ok := claimEconomyReceipt(w, r, tx, userID, key, []any{"purchase", request.ItemCode, quantity})
	if !ok {
		return
	}
	var itemID, currencyID, unitPrice int64
	var publicID, permission, itemType string
	err = tx.QueryRow(r.Context(), `select item.id,item.public_id,item.price_currency_id,item.price_amount,
		item.purchase_permission,item.item_type
		from shop_items item
		join currencies currency on currency.id=item.price_currency_id and currency.status='active'
		where item.code=$1 and item.status='active' for share of item,currency`, request.ItemCode).
		Scan(&itemID, &publicID, &currencyID, &unitPrice, &permission, &itemType)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "shop item was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load shop item")
		return
	}
	if !isSupportedShopItemType(itemType) {
		writeError(w, http.StatusConflict, "shop item type is not supported")
		return
	}
	if shopEligibility(userID, "active", "shop.purchase", permission, 0, func(p string) bool { return claimsAllow(currentClaims(r), p) }) != "" {
		writeError(w, http.StatusForbidden, "missing permission to purchase this item")
		return
	}
	total, totalErr := calculateShopTotal(unitPrice, quantity)
	if totalErr != nil {
		writeError(w, http.StatusBadRequest, "shop item price is outside the supported range")
		return
	}
	balance, err := changeCurrencyBalanceByIDTx(
		r.Context(), tx, userID, currencyID, -total, "shop_purchase", nil,
		"shop_item", publicID, map[string]any{"quantity": quantity, "unitPrice": unitPrice},
	)
	if errors.Is(err, errInsufficientBalance) {
		writeError(w, http.StatusConflict, "insufficient balance")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to debit balance")
		return
	}
	var inventoryQuantity int
	if err = tx.QueryRow(r.Context(), `insert into user_inventory(user_id,shop_item_id,quantity,updated_at)
		values($1,$2,$3,now())
		on conflict(user_id,shop_item_id) do update
		set quantity=user_inventory.quantity+excluded.quantity,updated_at=now()
		where user_inventory.quantity <= $4-excluded.quantity
		returning quantity`, userID, itemID, quantity, maxInventoryQuantity).Scan(&inventoryQuantity); errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusConflict, "inventory limit would be exceeded")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update inventory")
		return
	}
	if _, err = tx.Exec(r.Context(), `insert into shop_purchases(
		user_id,shop_item_id,currency_id,quantity,unit_price,total_price
	) values($1,$2,$3,$4,$5,$6)`, userID, itemID, currencyID, quantity, unitPrice, total); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to record purchase")
		return
	}
	if err = activity.EnqueueDurableTx(r.Context(), tx, activity.Event{UserID: userID, ActionID: activity.ActionPurchase, ObjectTypeID: activity.ObjectShopItem, ObjectPublicID: publicID}); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist shop activity")
		return
	}
	response := map[string]any{"itemCode": request.ItemCode, "quantity": inventoryQuantity, "balance": balance}
	if err = commitEconomyReceipt(r.Context(), tx, receiptID, response); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit purchase")
		return
	}
	skipRequestActivity(r)
	writeJSON(w, http.StatusOK, response)
}

type shopUseRequest struct {
	IdempotencyKey string `json:"idempotencyKey"`
	ItemCode       string `json:"itemCode"`
	FileID         string `json:"fileId"`
	TargetType     string `json:"targetType"`
	TargetID       string `json:"targetId"`
}

func (s *Server) useShopItem(w http.ResponseWriter, r *http.Request) {
	var request shopUseRequest
	if decodeJSON(r, &request) != nil {
		writeError(w, http.StatusBadRequest, "invalid item use request")
		return
	}
	request.ItemCode = normalizeCode(request.ItemCode)
	key, ok := requiredRequestKey(w, r, request.IdempotencyKey)
	if !ok {
		return
	}
	request.FileID = strings.ToLower(strings.TrimSpace(request.FileID))
	request.TargetID = strings.ToLower(strings.TrimSpace(request.TargetID))
	request.TargetType = normalizeCode(request.TargetType)
	userID := currentClaims(r).Subject
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to start item use")
		return
	}
	defer tx.Rollback(r.Context())
	receipt, ok := claimEconomyReceipt(w, r, tx, userID, key, []any{"use", request.ItemCode, request.FileID, request.TargetType, request.TargetID})
	if !ok {
		return
	}
	var itemID int64
	var publicID, itemType, permission, status string
	var rawConfig []byte
	err = tx.QueryRow(r.Context(), `select id,public_id,item_type,use_permission,config,status from shop_items where code=$1 for share`, request.ItemCode).
		Scan(&itemID, &publicID, &itemType, &permission, &rawConfig, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "shop item was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load shop item")
		return
	}
	if status == "disabled" {
		writeAPIError(w, 409, "ITEM_DISABLED", "inventory retained until item is enabled", 0, nil)
		return
	}
	if shopEligibility(userID, status, "shop.use", permission, 1, func(p string) bool { return claimsAllow(currentClaims(r), p) }) != "" {
		writeError(w, http.StatusForbidden, "missing permission to use this item")
		return
	}
	var quantity int
	err = tx.QueryRow(r.Context(), `select quantity from user_inventory
		where user_id=$1 and shop_item_id=$2 for update`, userID, itemID).Scan(&quantity)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusConflict, "item is not available in inventory")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to load inventory item")
		return
	}
	if quantity <= 0 {
		writeError(w, http.StatusConflict, "item is not available in inventory")
		return
	}
	effect := map[string]any{"itemType": itemType}
	switch itemType {
	case "profile_background":
		if !s.applyBackgroundTx(w, r, tx, request, userID) {
			return
		}
		effect["fileId"] = request.FileID
	case "project_heat_boost", "server_heat_boost":
		if !applyHeatTx(w, r, tx, request, userID, itemID, itemType, rawConfig, effect) {
			return
		}
		effect["targetId"] = request.TargetID
		effect["targetType"] = request.TargetType
	default:
		writeError(w, http.StatusBadRequest, "shop item type is not supported")
		return
	}
	if _, err = tx.Exec(r.Context(), `update user_inventory set quantity=quantity-1,updated_at=now()
		where user_id=$1 and shop_item_id=$2`, userID, itemID); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to consume item")
		return
	}
	if err = activity.EnqueueDurableTx(r.Context(), tx, activity.Event{UserID: userID, ActionID: activity.ActionUse, ObjectTypeID: activity.ObjectShopItem, ObjectPublicID: publicID}); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist shop activity")
		return
	}
	response := map[string]any{"itemCode": request.ItemCode, "remaining": quantity - 1, "itemPublicId": publicID, "effect": effect}
	if err = commitEconomyReceipt(r.Context(), tx, receipt, response); err != nil {
		writeError(w, 500, "failed to commit item use")
		return
	}
	skipRequestActivity(r)
	writeJSON(w, 200, response)
}

func (s *Server) adminEconomyConfig(w http.ResponseWriter, r *http.Request) {
	config, err := s.economyConfigFromSettings(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load economy configuration")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"checkin": config.Checkin, "downloadRewards": config.DownloadRewards, "downloadObjectTypes": []string{"blueprint"}, "retroactiveSteps": 0})
}

func (s *Server) updateEconomyConfig(w http.ResponseWriter, r *http.Request) {
	var payload economyConfigPayload
	if decodeJSON(r, &payload) != nil {
		writeError(w, http.StatusBadRequest, "invalid economy configuration")
		return
	}
	payload, err := normalizeEconomyConfig(payload)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to start economy configuration update")
		return
	}
	defer tx.Rollback(r.Context())
	if err = lockEconomyConfigurationTx(r.Context(), tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to lock economy configuration")
		return
	}
	if err = validateActiveEconomyCurrencyCodesTx(r.Context(), tx, referencedEconomyCurrencyCodes(payload)); err != nil {
		if errors.Is(err, errInactiveEconomyCurrency) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to validate economy currencies")
		return
	}
	if err = assignDownloadVersions(r.Context(), tx, &payload); err != nil {
		writeError(w, 500, "failed to version download rewards")
		return
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to encode economy configuration")
		return
	}
	if _, err = tx.Exec(r.Context(), `insert into system_settings(key,value,updated_by,updated_at)
		values($1,$2::jsonb,$3,now())
		on conflict(key) do update set value=excluded.value,updated_by=excluded.updated_by,updated_at=now()`,
		economyConfigSettingKey, raw, currentClaims(r).Subject); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save economy configuration")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist economy configuration activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit economy configuration")
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) adminCurrencies(w http.ResponseWriter, r *http.Request) {
	page, ok := readWindow(w, r, "", 50)
	if !ok {
		return
	}
	items, err := s.loadCurrencies(r.Context(), true, page)
	if errors.Is(err, errEconomyPageSize) {
		writeAPIError(w, 422, "PAGE_TOO_LARGE", "reduce limit", 0, map[string]int{"maxBytes": collectionResponseBytes})
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load currencies")
		return
	}
	writeCollection(w, items, page)
}

func (s *Server) createCurrency(w http.ResponseWriter, r *http.Request) {
	s.saveCurrency(w, r, "")
}

func (s *Server) updateCurrency(w http.ResponseWriter, r *http.Request) {
	s.saveCurrency(w, r, strings.ToLower(strings.TrimSpace(r.PathValue("publicId"))))
}

func (s *Server) saveCurrency(w http.ResponseWriter, r *http.Request, currentPublicID string) {
	var payload currencyPayload
	if decodeJSON(r, &payload) != nil {
		writeError(w, http.StatusBadRequest, "invalid currency")
		return
	}
	payload.Code = normalizeCode(payload.Code)
	payload.Name = strings.TrimSpace(payload.Name)
	payload.Description = strings.TrimSpace(payload.Description)
	payload.Icon = strings.TrimSpace(payload.Icon)
	payload.Status = strings.ToLower(strings.TrimSpace(payload.Status))
	if payload.Status == "" {
		payload.Status = "active"
	}
	if payload.Code == "" || payload.Name == "" || (payload.Status != "active" && payload.Status != "disabled") ||
		payload.TransferTaxBPS < 0 || payload.TransferTaxBPS > 10000 {
		writeError(w, http.StatusBadRequest, "currency fields are invalid")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to start currency update")
		return
	}
	defer tx.Rollback(r.Context())
	if err = lockEconomyConfigurationTx(r.Context(), tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to lock economy configuration")
		return
	}
	payload.Translations = nonNilJSONObject(payload.Translations)
	translations, err := json.Marshal(payload.Translations)
	if err != nil {
		writeError(w, http.StatusBadRequest, "currency translations are invalid")
		return
	}
	var publicID string
	if currentPublicID == "" {
		err = tx.QueryRow(r.Context(), `insert into currencies(
			code,name,description,icon,translations,transfer_tax_bps,status,display_order
		) values($1,$2,$3,$4,$5,$6,$7,$8) returning public_id`,
			payload.Code, payload.Name, payload.Description, payload.Icon, translations,
			payload.TransferTaxBPS, payload.Status, payload.DisplayOrder).Scan(&publicID)
	} else {
		var currentCode string
		err = tx.QueryRow(r.Context(), `select code from currencies where public_id=$1 for update`, currentPublicID).
			Scan(&currentCode)
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "currency was not found")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to load currency")
			return
		}
		if currentCode != payload.Code || payload.Status != "active" {
			blockers, blockerErr := economyCurrencyReferenceBlockersTx(r.Context(), tx, currentCode)
			if blockerErr != nil {
				writeError(w, http.StatusInternalServerError, "failed to inspect currency references")
				return
			}
			if len(blockers) > 0 {
				writeError(w, http.StatusConflict, "currency is referenced by "+strings.Join(blockers, ", "))
				return
			}
		}
		err = tx.QueryRow(r.Context(), `update currencies set code=$2,name=$3,description=$4,icon=$5,
			translations=$6,transfer_tax_bps=$7,status=$8,display_order=$9,updated_at=now()
			where public_id=$1 returning public_id`,
			currentPublicID, payload.Code, payload.Name, payload.Description, payload.Icon, translations,
			payload.TransferTaxBPS, payload.Status, payload.DisplayOrder).Scan(&publicID)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "currency was not found")
		return
	}
	if err != nil {
		if isUniqueViolation(err) {
			writeError(w, http.StatusConflict, "currency code already exists")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to save currency")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist economy configuration activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit currency")
		return
	}
	payload.PublicID = publicID
	writeJSON(w, map[bool]int{true: http.StatusCreated, false: http.StatusOK}[currentPublicID == ""], payload)
}

func (s *Server) adminShopItems(w http.ResponseWriter, r *http.Request) {
	page, ok := readWindow(w, r, "", 50)
	if !ok {
		return
	}
	items, err := s.loadShopItems(r.Context(), true, 0, page)
	if errors.Is(err, errEconomyPageSize) {
		writeAPIError(w, 422, "PAGE_TOO_LARGE", "reduce limit", 0, map[string]int{"maxBytes": collectionResponseBytes})
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load shop items")
		return
	}
	writeCollection(w, items, page)
}

func (s *Server) createShopItem(w http.ResponseWriter, r *http.Request) {
	s.saveShopItem(w, r, "")
}

func (s *Server) updateShopItem(w http.ResponseWriter, r *http.Request) {
	s.saveShopItem(w, r, strings.ToLower(strings.TrimSpace(r.PathValue("publicId"))))
}

func (s *Server) saveShopItem(w http.ResponseWriter, r *http.Request, currentPublicID string) {
	var payload shopItemPayload
	if decodeJSON(r, &payload) != nil {
		writeError(w, http.StatusBadRequest, "invalid shop item")
		return
	}
	payload.Code = normalizeCode(payload.Code)
	payload.ItemType = normalizeCode(payload.ItemType)
	payload.Name = strings.TrimSpace(payload.Name)
	payload.Description = strings.TrimSpace(payload.Description)
	payload.Icon = strings.TrimSpace(payload.Icon)
	payload.PriceCurrency = normalizeCode(payload.PriceCurrency)
	payload.PurchasePermission = normalizeCode(payload.PurchasePermission)
	payload.UsePermission = normalizeCode(payload.UsePermission)
	payload.Status = strings.ToLower(strings.TrimSpace(payload.Status))
	if payload.Status == "" {
		payload.Status = "active"
	}
	if payload.Code == "" || !isSupportedShopItemType(payload.ItemType) || payload.Name == "" || payload.PriceCurrency == "" ||
		payload.PriceAmount < 0 || payload.PriceAmount > maxCurrencyAmount ||
		(payload.Status != "active" && payload.Status != "disabled" && payload.Status != "delisted") {
		writeError(w, http.StatusBadRequest, "shop item fields are invalid")
		return
	}
	payload.Translations = nonNilJSONObject(payload.Translations)
	translations, err := json.Marshal(payload.Translations)
	if err != nil {
		writeError(w, http.StatusBadRequest, "shop item translations are invalid")
		return
	}
	payload.Config = nonNilJSONObject(payload.Config)
	config, err := json.Marshal(payload.Config)
	if err == nil && payload.ItemType != "profile_background" {
		cfg, e := heatConfiguration(config)
		if e != nil {
			err = e
		} else {
			config, err = json.Marshal(cfg)
			payload.Config = map[string]any{"power": cfg.Power, "halfLifeHours": cfg.HalfLifeHours, "durationHours": cfg.DurationHours}
		}
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "shop item configuration is invalid")
		return
	}
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to start shop item update")
		return
	}
	defer tx.Rollback(r.Context())
	if err = lockEconomyConfigurationTx(r.Context(), tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to lock economy configuration")
		return
	}
	if err = ensurePermissionNodes(r.Context(), tx, applicationPermissionDescription, []string{payload.PurchasePermission, payload.UsePermission}); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to declare shop item permission")
		return
	}
	var publicID string
	if currentPublicID == "" {
		err = tx.QueryRow(r.Context(), `insert into shop_items(
			code,item_type,name,description,icon,translations,price_currency_id,price_amount,
			purchase_permission,use_permission,config,status
		) select $1,$2,$3,$4,$5,$6,currency.id,$7,$8,$9,$10,$11
		  from currencies currency where currency.code=$12 and ($11<>'active' or currency.status='active')
		returning public_id`, payload.Code, payload.ItemType, payload.Name, payload.Description, payload.Icon,
			translations, payload.PriceAmount, payload.PurchasePermission, payload.UsePermission, config,
			payload.Status, payload.PriceCurrency).Scan(&publicID)
	} else {
		var previous string
		var lockedID int64
		err = tx.QueryRow(r.Context(), `select id,item_type from shop_items where public_id=$1 for update`, currentPublicID).Scan(&lockedID, &previous)
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, 400, "shop item was not found")
			return
		}
		if err != nil {
			writeError(w, 500, "failed to lock shop item")
			return
		}
		if previous != payload.ItemType {
			var stock bool
			if err = tx.QueryRow(r.Context(), `select exists(select from user_inventory where shop_item_id=$1 and quantity>0)`, lockedID).Scan(&stock); err != nil {
				writeError(w, 500, "failed to inspect inventory")
				return
			}
			if stock {
				writeAPIError(w, 409, "ITEM_IN_STOCK", "create a separate shop item for this type", 0, nil)
				return
			}
		}
		err = tx.QueryRow(r.Context(), `update shop_items item set
			code=$2,item_type=$3,name=$4,description=$5,icon=$6,translations=$7,
			price_currency_id=currency.id,price_amount=$8,purchase_permission=$9,use_permission=$10,
			config=$11,status=$12,updated_at=now()
			from currencies currency where item.public_id=$1 and currency.code=$13
				and ($12<>'active' or currency.status='active')
			returning item.public_id`, currentPublicID, payload.Code, payload.ItemType, payload.Name,
			payload.Description, payload.Icon, translations, payload.PriceAmount, payload.PurchasePermission,
			payload.UsePermission, config, payload.Status, payload.PriceCurrency).Scan(&publicID)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusBadRequest, "shop item or currency was not found")
		return
	}
	if err != nil {
		if isUniqueViolation(err) {
			writeError(w, http.StatusConflict, "shop item code already exists")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to save shop item")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist economy configuration activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit shop item")
		return
	}
	payload.PublicID = publicID
	writeJSON(w, map[bool]int{true: http.StatusCreated, false: http.StatusOK}[currentPublicID == ""], payload)
}

var errEconomyPageSize = errors.New("economy page exceeds byte budget")

func (s *Server) loadCurrencies(ctx context.Context, includeDisabled bool, page collectionWindow) ([]currencyPayload, error) {
	where := "where status='active'"
	if includeDisabled {
		where = ""
	}
	rows, err := s.db.Query(ctx, `select public_id,code,name,description,icon,translations,
		transfer_tax_bps,status,display_order from currencies `+where+` order by display_order,id limit $1 offset $2`, page.Limit+1, page.Offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]currencyPayload, 0)
	remaining := collectionResponseBytes
	for rows.Next() {
		if len(items) == page.Limit {
			items = append(items, currencyPayload{})
			break
		}
		var item currencyPayload
		var translations []byte
		if err = rows.Scan(&item.PublicID, &item.Code, &item.Name, &item.Description, &item.Icon,
			&translations, &item.TransferTaxBPS, &item.Status, &item.DisplayOrder); err != nil {
			return nil, err
		}

		remaining -= len(translations)
		if remaining < 0 {
			return nil, errEconomyPageSize
		}
		item.Translations, err = decodeStoredJSONObject(translations, "currency translations")
		if err != nil {
			return nil, fmt.Errorf("currency %s: %w", item.PublicID, err)
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Server) loadShopItems(ctx context.Context, includeDisabled bool, userID int64, page collectionWindow) ([]map[string]any, error) {
	var resolved []security.PermissionRule
	if userID > 0 {
		_, permissions, permissionErr := s.resolveUserRootPermissions(ctx, userID)
		if permissionErr != nil {
			return nil, permissionErr
		}
		resolved = permissions
	}
	where := "where item.status='active' and currency.status='active'"
	if includeDisabled {
		where = ""
	}
	rows, err := s.db.Query(ctx, `select item.public_id,item.code,item.item_type,item.name,item.description,
		item.icon,item.translations,currency.code,item.price_amount,item.purchase_permission,item.use_permission,
		item.config,item.status,coalesce(inventory.quantity,0),currency.status
		from shop_items item
		join currencies currency on currency.id=item.price_currency_id
		left join user_inventory inventory on inventory.shop_item_id=item.id and inventory.user_id=$1 `+where+`
		order by item.created_at,item.id limit $2 offset $3`, userID, page.Limit+1, page.Offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	allows := func(permission string) bool {
		if permission == "" {
			return true
		}
		return permissionRulesAllow(resolved, permission)
	}
	items := make([]map[string]any, 0)
	remaining := collectionResponseBytes
	for rows.Next() {
		if len(items) == page.Limit {
			items = append(items, nil)
			break
		}
		var publicID, code, itemType, name, description, icon, priceCurrency, purchasePermission, usePermission, status string
		var currencyStatus string
		var priceAmount int64
		var quantity int
		var translationsRaw, configRaw []byte
		if err = rows.Scan(&publicID, &code, &itemType, &name, &description, &icon, &translationsRaw,
			&priceCurrency, &priceAmount, &purchasePermission, &usePermission, &configRaw, &status, &quantity, &currencyStatus); err != nil {
			return nil, err
		}

		remaining -= len(translationsRaw) + len(configRaw)
		if remaining < 0 {
			return nil, errEconomyPageSize
		}
		translations, decodeErr := decodeStoredJSONObject(translationsRaw, "shop item translations")
		if decodeErr != nil {
			return nil, fmt.Errorf("shop item %s: %w", publicID, decodeErr)
		}
		config, decodeErr := decodeStoredJSONObject(configRaw, "shop item configuration")
		if decodeErr != nil {
			return nil, fmt.Errorf("shop item %s: %w", publicID, decodeErr)
		}
		purchaseReason := shopEligibility(userID, status, "shop.purchase", purchasePermission, quantity, allows)
		if currencyStatus != "active" {
			purchaseReason = "currency_disabled"
		}
		useReason := shopEligibility(userID, status, "shop.use", usePermission, quantity, allows)
		items = append(items, map[string]any{
			"publicId": publicID, "code": code, "itemType": itemType, "name": name,
			"description": description, "icon": icon, "translations": translations,
			"priceCurrency": priceCurrency, "priceAmount": priceAmount,
			"purchasePermission": purchasePermission, "usePermission": usePermission,
			"config": config, "status": status, "inventoryQuantity": quantity,
			"canPurchase": purchaseReason == "", "canUse": useReason == "", "purchaseReason": purchaseReason, "useReason": useReason,
			"purchaseCapacity": max(0, maxInventoryQuantity-quantity),
		})
	}
	return items, rows.Err()
}

func shopEligibility(uid int64, status, action, permission string, qty int, allows func(string) bool) string {
	if uid <= 0 {
		return "login_required"
	}
	if status == "delisted" && action == "shop.purchase" {
		return "delisted"
	}
	if status != "active" && status != "delisted" {
		return "disabled"
	}
	if !allows(action) || (permission != "" && !allows(permission)) {
		return "permission_required"
	}
	if action == "shop.use" && qty <= 0 {
		return "empty"
	}
	if action == "shop.purchase" && qty >= maxInventoryQuantity {
		return "inventory_full"
	}
	return ""
}

func collectInventory(rows pgx.Rows, claims security.Claims) ([]map[string]any, error) {
	var err error
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var publicID, code, itemType, name, icon, status, permission string
		var quantity int
		if err = rows.Scan(&publicID, &code, &itemType, &name, &icon, &quantity, &status, &permission); err != nil {
			return nil, err
		}
		reason := shopEligibility(claims.Subject, status, "shop.use", permission, quantity, func(p string) bool { return claimsAllow(claims, p) })
		items = append(items, map[string]any{"status": status, "useReason": reason, "canUse": reason == "", "retained": status != "active",
			"publicId": publicID, "code": code, "itemType": itemType,
			"name": name, "icon": icon, "quantity": quantity,
		})
	}
	return items, rows.Err()
}

type economyConfigReader interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func loadEconomyConfig(ctx context.Context, reader economyConfigReader) (economyConfigPayload, error) {
	payload := defaultEconomyConfig()
	var raw []byte
	err := reader.QueryRow(ctx, `select value from system_settings where key=$1`, economyConfigSettingKey).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return payload, nil
	}
	if err != nil {
		return payload, err
	}
	return decodeEconomyConfig(raw)
}
func decodeEconomyConfig(raw []byte) (economyConfigPayload, error) {
	payload := defaultEconomyConfig()
	var err error
	if _, err = decodeStoredJSONObject(raw, "economy configuration"); err != nil {
		return payload, err
	}
	if err = json.Unmarshal(raw, &payload); err != nil {
		return payload, err
	}
	return normalizeEconomyConfig(payload)
}

func (s *Server) economyConfigFromSettings(ctx context.Context) (economyConfigPayload, error) {
	return loadEconomyConfig(ctx, s.db)
}

func defaultEconomyConfig() economyConfigPayload {
	return economyConfigPayload{
		Checkin:         economyCheckinConfig{Enabled: true, Currency: "gold_nugget", Amount: 1, MinimumHours: 20},
		DownloadRewards: []economyDownloadReward{},
	}
}

func normalizeEconomyConfig(payload economyConfigPayload) (economyConfigPayload, error) {
	payload.Checkin.Currency = normalizeCode(payload.Checkin.Currency)
	if payload.Checkin.MinimumHours <= 0 {
		payload.Checkin.MinimumHours = 20
	}
	if payload.Checkin.MinimumHours > 72 || payload.Checkin.Amount < 0 || payload.Checkin.Amount > maxCurrencyAmount {
		return payload, errors.New("check-in configuration is invalid")
	}
	if payload.Checkin.Enabled && (payload.Checkin.Currency == "" || payload.Checkin.Amount <= 0) {
		return payload, errors.New("enabled check-in requires a currency and positive amount")
	}
	seen := map[string]struct{}{}
	rewards := make([]economyDownloadReward, 0, len(payload.DownloadRewards))
	for _, reward := range payload.DownloadRewards {
		reward.ObjectType = normalizeCode(reward.ObjectType)
		reward.Currency = normalizeCode(reward.Currency)
		if reward.ObjectType != "blueprint" || reward.Currency == "" || reward.DownloadsPerReward <= 0 ||
			reward.DownloadsPerReward > maxCurrencyBalance || reward.Amount <= 0 || reward.Amount > maxCurrencyAmount {
			return payload, errors.New("download reward configuration is invalid")
		}
		key := reward.ObjectType + "\x00" + reward.Currency
		if _, exists := seen[key]; exists {
			return payload, errors.New("duplicate download reward rule")
		}
		seen[key] = struct{}{}
		rewards = append(rewards, reward)
	}
	payload.DownloadRewards = rewards
	return payload, nil
}

func lockEconomyConfigurationTx(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtext($1))`, economyConfigLockKey)
	return err
}

// Rewards use one stable policy through commit. Different accounts and downloads
// coordinate their own balances and counters without blocking other policy readers.
func loadEconomyRewardConfigTx(ctx context.Context, tx pgx.Tx) (economyConfigPayload, error) {
	if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock_shared(hashtext($1))`, economyConfigLockKey); err != nil {
		return economyConfigPayload{}, err
	}
	return loadEconomyConfig(ctx, tx)
}

func referencedEconomyCurrencyCodes(payload economyConfigPayload) []string {
	result := make([]string, 0, 1+len(payload.DownloadRewards))
	if payload.Checkin.Enabled {
		result = append(result, payload.Checkin.Currency)
	}
	for _, reward := range payload.DownloadRewards {
		result = appendUniqueString(result, reward.Currency)
	}
	return result
}

func validateActiveEconomyCurrencyCodesTx(ctx context.Context, tx pgx.Tx, codes []string) error {
	if len(codes) == 0 {
		return nil
	}
	var missing string
	err := tx.QueryRow(ctx, `select code from unnest($1::text[]) requested(code)
		where not exists (select 1 from currencies c where c.code=requested.code and c.status='active')
		order by code limit 1`, codes).Scan(&missing)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("%w: %s", errInactiveEconomyCurrency, missing)
}

func economyCurrencyReferenceBlockersTx(ctx context.Context, tx pgx.Tx, code string) ([]string, error) {
	payload, err := loadEconomyConfig(ctx, tx)
	if err != nil {
		return nil, err
	}
	blockers := make([]string, 0, 4)
	if payload.Checkin.Enabled && payload.Checkin.Currency == code {
		blockers = append(blockers, "enabled check-in")
	}
	for _, reward := range payload.DownloadRewards {
		if reward.Currency == code {
			blockers = append(blockers, "download reward rules")
			break
		}
	}
	var activeShopItems, activeRewardTasks, unsettled bool
	if err = tx.QueryRow(ctx, `select exists(
		select 1 from shop_items item
		join currencies currency on currency.id=item.price_currency_id
		where currency.code=$1 and item.status='active'
	),
		exists(select 1 from task_definitions where status='active' and (rewards->'currencies') ? $1),
 exists(select from currencies c where c.code=$1 and (
 exists(select from community_post_bounties where currency_id=c.id and status='held')
 or exists(select from community_bounty_refund_claims where currency_id=c.id)
 or exists(select from currency_reward_claims where currency_id=c.id and remaining>0)))`, code).Scan(&activeShopItems, &activeRewardTasks, &unsettled); err != nil {
		return nil, err
	}
	if unsettled {
		blockers = append(blockers, "outstanding bounties or rewards")
	}
	if activeShopItems {
		blockers = append(blockers, "active shop items")
	}
	if activeRewardTasks {
		blockers = append(blockers, "active task rewards")
	}
	return blockers, nil
}

func loadLocation(name string) *time.Location {
	location, err := time.LoadLocation(strings.TrimSpace(name))
	if err != nil {
		return time.UTC
	}
	return location
}

func checkinEligibility(now time.Time, last *time.Time, localDate string, loc *time.Location, hours int) (*time.Time, bool) {
	if last == nil {
		return nil, false
	}
	eligible := last.Add(time.Duration(hours) * time.Hour)
	if date, err := time.ParseInLocation("2006-01-02", localDate, loc); err == nil {
		if midnight := date.AddDate(0, 0, 1); midnight.After(eligible) {
			eligible = midnight
		}
	}
	return &eligible, localDate == now.In(loc).Format("2006-01-02")
}

var (
	errInsufficientBalance = errors.New("insufficient balance")
	errCurrencyOutOfRange  = errors.New("currency amount is outside the supported range")
)

func calculateTransferAmounts(amount int64, taxBPS int) (int64, int64, error) {
	if amount <= 0 || amount > maxCurrencyAmount || taxBPS < 0 || taxBPS > 10_000 {
		return 0, 0, errCurrencyOutOfRange
	}
	basisPoints := int64(taxBPS)
	tax := (amount / 10_000) * basisPoints
	remainderProduct := (amount % 10_000) * basisPoints
	if remainderProduct > 0 {
		tax += (remainderProduct + 9_999) / 10_000
	}
	received := amount - tax
	if tax < 0 || received <= 0 || received+tax != amount {
		return 0, 0, errCurrencyOutOfRange
	}
	return tax, received, nil
}

func calculateShopTotal(unitPrice int64, quantity int) (int64, error) {
	if unitPrice < 0 || unitPrice > maxCurrencyAmount || quantity <= 0 || quantity > maxShopPurchaseQuantity {
		return 0, errCurrencyOutOfRange
	}
	return checkedNonNegativeCurrencyProduct(unitPrice, int64(quantity))
}

func checkedNonNegativeCurrencyProduct(left, right int64) (int64, error) {
	if left < 0 || right < 0 || (right > 0 && left > maxCurrencyBalance/right) {
		return 0, errCurrencyOutOfRange
	}
	product := left * right
	if product > maxCurrencyBalance {
		return 0, errCurrencyOutOfRange
	}
	return product, nil
}

func checkedCurrencyBalance(current, delta int64) (int64, error) {
	if current < 0 || current > maxCurrencyBalance {
		return current, errCurrencyOutOfRange
	}
	if delta < -current {
		return current, errInsufficientBalance
	}
	if delta > maxCurrencyBalance-current {
		return current, errCurrencyOutOfRange
	}
	return current + delta, nil
}

func walletCursor(w http.ResponseWriter, r *http.Request) (int64, bool) {
	q := r.URL.Query()
	if !q.Has("cursor") {
		return 1<<63 - 1, true
	}
	cursor, err := strconv.ParseInt(q.Get("cursor"), 10, 64)
	if err != nil || cursor <= 0 || len(q["cursor"]) != 1 || strconv.FormatInt(cursor, 10) != q.Get("cursor") {
		writeError(w, 400, "invalid ledger cursor")
		return 0, false
	}
	return cursor, true
}

func writeCurrencyCreditFailure(w http.ResponseWriter, err error, message string) {
	if errors.Is(err, errCurrencyOutOfRange) {
		writeAPIError(w, 409, "WALLET_CAPACITY", "wallet capacity exceeded", 0, nil)
		return
	}
	writeError(w, 500, message)
}

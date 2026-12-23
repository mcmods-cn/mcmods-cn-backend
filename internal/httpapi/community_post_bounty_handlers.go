package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

var (
	errBountyTooSmall                         = errors.New("question bounty is too small after tax")
	errRefundOutstanding                      = errors.New("previous bounty refund is still pending")
	errCommunityPostBountyCurrencyUnavailable = errors.New("question bounty currency is unavailable")
	errCommunityPostBountyCannotBeAdded       = errors.New("a question bounty can only be selected when the question is created")
	errCommunityPostBountyCannotBeChanged     = errors.New("an existing question bounty cannot be changed")
)

func isCommunityPostBountyInputError(err error) bool {
	return errors.Is(err, errBountyTooSmall) || errors.Is(err, errRefundOutstanding) || errors.Is(err, errCommunityPostBountyCurrencyUnavailable) || errors.Is(err, errCommunityPostBountyCannotBeAdded) || errors.Is(err, errCommunityPostBountyCannotBeChanged)
}

func holdCommunityPostBountyTx(ctx context.Context, tx pgx.Tx, postID int64, publicID string, authorID int64, snapshot communityPostSnapshot) error {
	if snapshot.Kind != "discussion" || snapshot.BountyAmount == 0 {
		return nil
	}
	var currencyID int64
	var rate int
	if err := tx.QueryRow(ctx, `select id,transfer_tax_bps from currencies where code=$1 and status='active' for share`, snapshot.BountyCurrency).Scan(&currencyID, &rate); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return errCommunityPostBountyCurrencyUnavailable
		}
		return err
	}
	tax, _, err := calculateTransferAmounts(snapshot.BountyAmount, rate)
	if err != nil {
		return errBountyTooSmall
	}
	if _, err := changeCurrencyBalanceByIDTx(ctx, tx, authorID, currencyID, -snapshot.BountyAmount,
		"question_bounty_hold", nil, "community_post_bounty", publicID, map[string]any{"amount": snapshot.BountyAmount}); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `insert into community_post_bounties(post_id,currency_id,amount,frozen_tax_bps,frozen_tax)
 values($1,$2,$3,$4,$5) on conflict(post_id) do update set status='held',recipient_id=null,tax_amount=0,net_amount=0,
 frozen_tax_bps=excluded.frozen_tax_bps,frozen_tax=excluded.frozen_tax,settled_at=null,hold_number=community_post_bounties.hold_number+1
 where community_post_bounties.status='refunded' and community_post_bounties.currency_id=excluded.currency_id`, postID, currencyID, snapshot.BountyAmount, rate, tax)
	if err == nil && tag.RowsAffected() != 1 {
		return errCommunityPostBountyCannotBeChanged
	}
	return err
}

func validateCommunityPostBountyEditTx(ctx context.Context, tx pgx.Tx, postID int64, publicID string, authorID int64, snapshot communityPostSnapshot) error {
	var currencyID, amount int64
	var currency, status, resolution string
	err := tx.QueryRow(ctx, `select bounty.currency_id,currency.code,bounty.amount,bounty.status,post.resolution_status
		from community_post_bounties bounty join currencies currency on currency.id=bounty.currency_id
		join community_posts post on post.id=bounty.post_id
		where bounty.post_id=$1`, postID).Scan(&currencyID, &currency, &amount, &status, &resolution)
	if errors.Is(err, pgx.ErrNoRows) {
		if snapshot.BountyCurrency != "" || snapshot.BountyAmount != 0 {
			return errCommunityPostBountyCannotBeAdded
		}
		return nil
	}
	if err != nil {
		return err
	}
	if snapshot.Kind != "discussion" || snapshot.BountyCurrency != currency || snapshot.BountyAmount != amount {
		return errCommunityPostBountyCannotBeChanged
	}
	if status == "held" {
		var pending bool
		if err = tx.QueryRow(ctx, `select exists(select from community_bounty_refund_claims where post_id=$1)`, postID).Scan(&pending); err != nil {
			return err
		}
		if pending {
			return errRefundOutstanding
		}
	}
	if status == "refunded" && resolution == "open" {
		return holdCommunityPostBountyTx(ctx, tx, postID, publicID, authorID, snapshot)
	}
	return err
}

func refundCommunityPostBountyTx(ctx context.Context, tx pgx.Tx, postID, authorID int64, publicID, reason string) error {
	var coin int64
	err := tx.QueryRow(ctx, `select currency_id from community_post_bounties where post_id=$1 and status='held'`, postID).Scan(&coin)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err = lockCurrencyBalanceTx(ctx, tx, authorID, coin); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `insert into community_bounty_refund_claims(post_id,user_id,currency_id,remaining,hold_number,reason)
 select post_id,$2,currency_id,amount,hold_number,$3 from community_post_bounties where post_id=$1 and status='held'
 on conflict(post_id) do nothing`, postID, authorID, reason); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `select settle_deleted_bounty_refunds($1,$2)`, authorID, coin)
	return err
}

func readPostBounties(ctx context.Context, q followProjectBatchQueryer, postIDs []int64) (map[int64]*communityPostBounty, error) {
	result := make(map[int64]*communityPostBounty, len(postIDs))
	if len(postIDs) == 0 {
		return result, nil
	}
	rows, err := q.Query(ctx, `select bounty.post_id,currency.code,currency.name,currency.icon,currency.translations,
		bounty.amount,bounty.status,bounty.tax_amount,bounty.net_amount
		from community_post_bounties bounty join currencies currency on currency.id=bounty.currency_id
		where bounty.post_id=any($1::bigint[])`, postIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var postID int64
		var bounty communityPostBounty
		var translations []byte
		if err = rows.Scan(&postID, &bounty.Currency, &bounty.CurrencyName, &bounty.CurrencyIcon, &translations,
			&bounty.Amount, &bounty.Status, &bounty.TaxAmount, &bounty.NetAmount); err != nil {
			return nil, err
		}
		bounty.Translations, err = decodeStoredJSONObject(translations, "bounty currency translations")
		if err != nil {
			return nil, fmt.Errorf("post %d currency %s: %w", postID, bounty.Currency, err)
		}
		result[postID] = &bounty
	}
	return result, rows.Err()
}

func (s *Server) acceptCommunityPostAnswer(w http.ResponseWriter, r *http.Request) {
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("id")))
	commentPublicID := strings.ToLower(strings.TrimSpace(r.PathValue("commentId")))
	claims := currentClaims(r)
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to start answer settlement")
		return
	}
	defer tx.Rollback(r.Context())
	var postID, authorID int64
	var resolution, title string
	err = tx.QueryRow(r.Context(), `select id,author_id,resolution_status,title from community_posts
		where public_id=$1 and kind='discussion' and status='active' and review_status='approved' for update`, publicID).
		Scan(&postID, &authorID, &resolution, &title)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "question was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load question")
		return
	}
	if claims.Subject != authorID {
		writeError(w, http.StatusForbidden, "only the question author can accept an answer")
		return
	}
	if resolution != "open" {
		writeError(w, http.StatusConflict, "question has already been resolved")
		return
	}
	var commentID, recipientID int64
	err = tx.QueryRow(r.Context(), `select id,author_id from comments where public_id=$1 and target_type='community_post'
		and target_id=$2 and target_version_id is null and status='published' and deleted_at is null for update`, commentPublicID, postID).
		Scan(&commentID, &recipientID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "answer was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load answer")
		return
	}
	if recipientID == authorID {
		writeError(w, http.StatusBadRequest, "use self-solved for your own solution")
		return
	}
	var currencyID, amount int64
	var bountyStatus string
	var currency string
	var tax, received int64
	err = tx.QueryRow(r.Context(), `select bounty.currency_id,bounty.amount,bounty.status,currency.code,bounty.frozen_tax,bounty.frozen_net
 from community_post_bounties bounty join currencies currency on currency.id=bounty.currency_id
 where bounty.post_id=$1 for update of bounty`, postID).
		Scan(&currencyID, &amount, &bountyStatus, &currency, &tax, &received)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusInternalServerError, "failed to load question bounty")
		return
	}
	template := "question_answer_accepted"
	values := map[string]string{"name": title}
	if err == nil {
		if bountyStatus != "held" {
			writeError(w, http.StatusConflict, "question bounty is no longer available")
			return
		}
		template = "question_bounty_awarded"
		values["currency"] = currency
		values["tax"] = strconv.FormatInt(tax, 10)
		values["net"] = strconv.FormatInt(received, 10)
		if _, err = tx.Exec(r.Context(), `select credit_currency_reward($1,$2,$3,'question_bounty_award','community_post_bounty',$4,$4,$5,
 jsonb_build_object('gross',$6::bigint,'tax',$7::bigint,'commentId',$8::text))`, recipientID, currencyID, received, publicID, authorID, amount, tax, commentPublicID); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to award question bounty")
			return
		}
		if _, err = tx.Exec(r.Context(), `update community_post_bounties set status='awarded',recipient_id=$2,
			tax_amount=$3,net_amount=$4,settled_at=now() where post_id=$1`, postID, recipientID, tax, received); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to settle question bounty")
			return
		}
	}
	if _, err = tx.Exec(r.Context(), `update community_posts set resolution_status='answered',accepted_comment_id=$2,
		resolved_at=now(),updated_at=now() where id=$1`, postID, commentID); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to resolve question")
		return
	}
	if err = enqueueTemplatedNotificationTx(r.Context(), tx, "community_post.answer.accepted", recipientID, claims.Subject, template, values, map[string]any{
		"communityPostId": publicID, "commentId": commentPublicID, "targetLabel": title,
		"url": communityPostPath("discussion", publicID) + "#comment-" + commentPublicID,
	}, r.Header.Get("X-Request-ID")); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist answer settlement notification")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist settlement activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit answer settlement")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"resolutionStatus": "answered", "acceptedCommentId": commentPublicID, "taxAmount": tax, "netAmount": received})
}

func (s *Server) selfSolveCommunityPost(w http.ResponseWriter, r *http.Request) {
	publicID := strings.ToLower(strings.TrimSpace(r.PathValue("id")))
	claims := currentClaims(r)
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to start question resolution")
		return
	}
	defer tx.Rollback(r.Context())
	var postID, authorID int64
	var resolution string
	err = tx.QueryRow(r.Context(), `select id,author_id,resolution_status from community_posts
		where public_id=$1 and kind='discussion' and status='active' and review_status='approved' for update`, publicID).
		Scan(&postID, &authorID, &resolution)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "question was not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load question")
		return
	}
	if claims.Subject != authorID {
		writeError(w, http.StatusForbidden, "only the question author can resolve it")
		return
	}
	if resolution != "open" {
		writeError(w, http.StatusConflict, "question has already been resolved")
		return
	}
	if err = refundCommunityPostBountyTx(r.Context(), tx, postID, authorID, publicID, "self_solved"); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to refund question bounty")
		return
	}
	if _, err = tx.Exec(r.Context(), `update community_posts set resolution_status='self_solved',accepted_comment_id=null,
		resolved_at=now(),updated_at=now() where id=$1`, postID); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to resolve question")
		return
	}
	if err = enqueueRequestActivityTx(r, tx); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to persist settlement activity")
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to commit question resolution")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"resolutionStatus": "self_solved"})
}

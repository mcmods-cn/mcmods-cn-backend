package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
)

type projectAttemptKey struct{}

type projectAttempt struct {
	kind       string
	op         requestReceipt
	intent     json.RawMessage
	replay     json.RawMessage
	committing bool
}

func projectAttemptFor(r *http.Request) *projectAttempt {
	if r == nil {
		return nil
	}
	a, _ := r.Context().Value(projectAttemptKey{}).(*projectAttempt)
	return a
}

func projectCreatePermission(kind string) string {
	switch kind {
	case "mod":
		return "project.create"
	case "modpack":
		return "modpack.create"
	default:
		return "project.create." + kind
	}
}

func writeCreateDenied(w http.ResponseWriter) {
	writeAPIError(w, http.StatusForbidden, "PROJECT_CREATE_FORBIDDEN", "project creation permission is required", 0, nil)
}

// Only registered creation routes can opt in. Never put a client-supplied
// project key in Evaluation.IdempotencyKey: it suppresses the content lease.
func (s *Server) prepareProjectAttempt(w http.ResponseWriter, r *http.Request) (*http.Request, bool) {
	var kind string
	var dto any
	switch r.Pattern {
	case "POST /api/v1/mods":
		kind, dto = "mod", &createModRequest{}
	case "POST /api/v1/modpacks":
		kind, dto = "modpack", &createModpackRequest{}
	case "POST /api/v1/content-projects/{projectType}":
		kind, dto = normalizeSimpleProjectType(r.PathValue("projectType")), &simpleProjectSnapshot{}
		if kind == "" {
			return r, true
		}
	default:
		return r, true
	}
	actor := currentClaims(r)
	if !claimsAllow(actor, projectCreatePermission(kind)) {
		writeCreateDenied(w)
		return r, false
	}
	a := &projectAttempt{kind: kind}
	r = r.WithContext(context.WithValue(r.Context(), projectAttemptKey{}, a))
	if len(r.Header.Values("Idempotency-Key")) == 0 {
		return r, true
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(r.Header.Values("Idempotency-Key")) != 1 || key == "" || len(key) > 128 || strings.ContainsAny(key, "\x00\r\n") {
		writeAPIError(w, 400, "INVALID_IDEMPOTENCY_KEY", "invalid Idempotency-Key", 0, nil)
		return r, false
	}
	// Hash the exact typed DTO before generating slugs, mirroring images or
	// resolving authors. Object property order and transport tokens are immaterial.
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxJSONRequestBodyBytes+1))
	r.Body = io.NopCloser(bytes.NewReader(raw))
	if err != nil || int64(len(raw)) > maxJSONRequestBodyBytes || decodeJSON(r, dto) != nil {
		writeAPIError(w, 400, "INVALID_JSON", "invalid project JSON", 0, nil)
		return r, false
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	a.op = requestReceipt{actor.Subject, "project.create." + kind, key}
	a.intent, err = json.Marshal(dto)
	if err != nil {
		writeError(w, 400, "invalid project")
		return r, false
	}
	digest := sha256.Sum256(a.intent)
	var match bool
	err = s.db.QueryRow(r.Context(), `select intent_digest=$4,result from request_receipts
 where actor_id=$1 and action=$2 and operation_key=$3 and completed_at is not null`, a.op.actor, a.op.action, key, digest[:]).Scan(&match, &a.replay)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, true
	}
	if err != nil {
		writeError(w, 503, "project receipt unavailable")
		return r, false
	}
	if !match {
		writeReceiptFailure(w, errIntentConflict)
		return r, false
	}
	if len(a.replay) == 0 {
		writeReceiptFailure(w, errArchivedReceipt)
		return r, false
	}
	return r, true
}

// A replay can only return the public acknowledgement. It cannot reach a
// writer, and still requires a live session and the current creation grant.
func (s *Server) replayProject(w http.ResponseWriter, r *http.Request) {
	tx, err := s.db.Begin(r.Context())
	if err != nil {
		writeError(w, 503, "project receipt unavailable")
		return
	}
	defer tx.Rollback(r.Context())
	a := projectAttemptFor(r)
	if _, _, ok := currentProjectCreation(w, r, tx, a.kind); !ok {
		return
	}
	skipRequestActivity(r)
	if a.kind == "mod" {
		// Rehydrate only from the exact matching request. Never persist a second
		// copy of unpublished text in the acknowledgement.
		var snapshot createModRequest
		var ack map[string]any
		if json.Unmarshal(a.intent, &snapshot) != nil || json.Unmarshal(a.replay, &ack) != nil || ack == nil {
			writeError(w, 503, "project receipt unavailable")
			return
		}
		ack["primaryName"] = strings.TrimSpace(snapshot.PrimaryName)
		writeJSON(w, 200, ack)
		return
	}
	writeJSON(w, http.StatusOK, a.replay)
}

// Claim and complete in the project transaction. A concurrent winner makes
// this transaction roll back. Never release the content lease after COMMIT
// starts, including an ambiguous network error or a later ACL refresh failure.
func commitProject(ctx context.Context, r *http.Request, tx pgx.Tx, publicID, siteID, review, revision, change string) error {
	if a := projectAttemptFor(r); a != nil {
		if a.op.key != "" {
			prior, err := a.op.claim(ctx, tx, a.intent)
			if err != nil {
				return err
			}
			if prior != nil {
				a.committing = true
				return errProjectAlreadyCreated
			}
			ack := map[string]any{"id": publicID, "siteId": siteID, "reviewStatus": review, "submissionRevisionId": revision, "changeRequestId": change, "replayed": true}
			if a.kind == "mod" {
				ack["uniqueId"] = publicID
			}
			err = a.op.complete(ctx, tx, ack)
			if err != nil {
				return err
			}
		}
		a.committing = true
	}
	return tx.Commit(ctx)
}

var errProjectAlreadyCreated = errors.New("project already created, retry with the same key to retrieve the receipt")

func writeProjectReceiptError(w http.ResponseWriter, err error) bool {
	if errors.Is(err, errIntentConflict) {
		writeReceiptFailure(w, errIntentConflict)
		return true
	}
	if errors.Is(err, errProjectAlreadyCreated) {
		writeAPIError(w, 409, "PROJECT_ALREADY_CREATED", errProjectAlreadyCreated.Error(), 0, nil)
		return true
	}
	return false
}

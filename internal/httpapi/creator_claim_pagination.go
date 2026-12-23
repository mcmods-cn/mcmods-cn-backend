package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
)

const creatorClaimCursorVersion = 1

type creatorClaimPageRequest struct {
	Limit  int
	Scope  string
	Cursor *creatorClaimPageCursor
}

type creatorClaimPageCursor = createdTimeCursor

func parseCreatorClaimPageRequest(values url.Values) (creatorClaimPageRequest, error) {
	for key, entries := range values {
		if (key != "limit" && key != "cursor") || len(entries) != 1 {
			return creatorClaimPageRequest{}, errors.New("invalid creator claim page")
		}
	}
	limit, validLimit := parsePageLimit(values.Get("limit"), 50, 100)
	if !validLimit {
		return creatorClaimPageRequest{}, errors.New("invalid creator claim page size")
	}
	scope := creatorClaimPageScope(limit)
	cursor, err := decodeCreatorClaimPageCursor(values.Get("cursor"), scope)
	if err != nil {
		return creatorClaimPageRequest{}, err
	}
	return creatorClaimPageRequest{Limit: limit, Scope: scope, Cursor: cursor}, nil
}

func creatorClaimPageScope(limit int) string {
	material, _ := json.Marshal(struct {
		Version int    `json:"version"`
		Queue   string `json:"queue"`
		Limit   int    `json:"limit"`
	}{creatorClaimCursorVersion, "pending-author", limit})
	digest := sha256.Sum256(material)
	return hex.EncodeToString(digest[:16])
}

func encodeCreatorClaimPageCursor(cursor creatorClaimPageCursor) string {
	return encodeTimeCursor(cursor)
}
func decodeCreatorClaimPageCursor(raw, scope string) (*creatorClaimPageCursor, error) {
	return decodeCreatedCursor(raw, scope, creatorClaimCursorVersion, "invalid creator claim cursor")
}

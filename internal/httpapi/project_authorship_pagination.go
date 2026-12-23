package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
)

const projectAuthorshipCursorVersion = 1

type projectAuthorshipPageRequest struct {
	Status string
	Limit  int
	Scope  string
	Cursor *projectAuthorshipPageCursor
}

type projectAuthorshipPageCursor = createdTimeCursor

func parseProjectAuthorshipPageRequest(values url.Values, userID int64, canManageAuthors, canManageTeams bool) (projectAuthorshipPageRequest, error) {
	status := strings.ToLower(strings.TrimSpace(values.Get("status")))
	if status == "" {
		status = "pending"
	}
	if status != "pending" && status != "approved" && status != "rejected" && status != "revoked" {
		return projectAuthorshipPageRequest{}, errors.New("relationship status is invalid")
	}
	limit, validLimit := parsePageLimit(values.Get("limit"), 50, 100)
	if !validLimit {
		return projectAuthorshipPageRequest{}, errors.New("relationship page limit is invalid")
	}
	scope := projectAuthorshipPageScope(status, limit, userID, canManageAuthors, canManageTeams)
	cursor, err := decodeProjectAuthorshipPageCursor(values.Get("cursor"), scope)
	if err != nil {
		return projectAuthorshipPageRequest{}, err
	}
	return projectAuthorshipPageRequest{Status: status, Limit: limit, Scope: scope, Cursor: cursor}, nil
}

func projectAuthorshipPageScope(status string, limit int, userID int64, canManageAuthors, canManageTeams bool) string {
	material, _ := json.Marshal(struct {
		Version          int    `json:"version"`
		Status           string `json:"status"`
		Limit            int    `json:"limit"`
		UserID           int64  `json:"userId"`
		CanManageAuthors bool   `json:"canManageAuthors"`
		CanManageTeams   bool   `json:"canManageTeams"`
	}{projectAuthorshipCursorVersion, status, limit, userID, canManageAuthors, canManageTeams})
	digest := sha256.Sum256(material)
	return hex.EncodeToString(digest[:16])
}

func encodeProjectAuthorshipPageCursor(cursor projectAuthorshipPageCursor) string {
	return encodeTimeCursor(cursor)
}
func decodeProjectAuthorshipPageCursor(raw, scope string) (*projectAuthorshipPageCursor, error) {
	return decodeCreatedCursor(raw, scope, projectAuthorshipCursorVersion, "invalid project authorship cursor")
}

package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

const projectEditorApplicationCursorVersion = 1

type projectEditorApplicationPageRequest struct {
	Status string
	Limit  int
	Scope  string
	Cursor *projectEditorApplicationPageCursor
}

type projectEditorApplicationPageCursor = createdTimeCursor

func parseProjectEditorApplicationPageRequest(values url.Values) (projectEditorApplicationPageRequest, error) {
	return parseScopedEditorApplicationPage(values, 0, 0)
}

func parseScopedEditorApplicationPage(values url.Values, routeID, userID int64) (projectEditorApplicationPageRequest, error) {
	if routeID != 0 && userID <= 0 {
		return projectEditorApplicationPageRequest{}, errors.New("applicant required")
	}
	for key, entries := range values {
		if (key != "status" && key != "limit" && key != "cursor") || len(entries) != 1 {
			return projectEditorApplicationPageRequest{}, errors.New("invalid editor application page")
		}
	}
	status := strings.ToLower(strings.TrimSpace(values.Get("status")))
	if status == "" && routeID == 0 {
		status = "pending"
	}
	if status != "" && status != "pending" && status != "approved" && status != "rejected" && status != "withdrawn" {
		return projectEditorApplicationPageRequest{}, errors.New("invalid editor application status")
	}
	limit, validLimit := parsePageLimit(values.Get("limit"), 50, 100)
	if !validLimit {
		return projectEditorApplicationPageRequest{}, errors.New("invalid editor application page size")
	}
	scope := projectEditorApplicationPageScope(status, limit)
	if routeID != 0 {
		scope = projectEditorApplicationPageScope(fmt.Sprintf("applicant:%d:%d:%s", routeID, userID, status), limit)
	}
	cursor, err := decodeProjectEditorApplicationPageCursor(values.Get("cursor"), scope)
	if err != nil {
		return projectEditorApplicationPageRequest{}, err
	}
	return projectEditorApplicationPageRequest{Status: status, Limit: limit, Scope: scope, Cursor: cursor}, nil
}

func projectEditorApplicationPageScope(status string, limit int) string {
	material, _ := json.Marshal(struct {
		Version int    `json:"version"`
		Status  string `json:"status"`
		Limit   int    `json:"limit"`
	}{projectEditorApplicationCursorVersion, status, limit})
	digest := sha256.Sum256(material)
	return hex.EncodeToString(digest[:16])
}

func encodeProjectEditorApplicationPageCursor(cursor projectEditorApplicationPageCursor) string {
	return encodeTimeCursor(cursor)
}
func decodeProjectEditorApplicationPageCursor(raw, scope string) (*projectEditorApplicationPageCursor, error) {
	return decodeCreatedCursor(raw, scope, projectEditorApplicationCursorVersion, "invalid editor application cursor")
}

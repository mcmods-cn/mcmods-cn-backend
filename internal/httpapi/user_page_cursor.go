package httpapi

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"
)

type userPageCursor struct {
	Scope    string    `json:"s"`
	At       time.Time `json:"t"`
	ID       int64     `json:"i,omitempty"`
	Kind     string    `json:"k,omitempty"`
	PublicID string    `json:"p,omitempty"`
}

func (c userPageCursor) encode(scope string) string {
	c.Scope = proofDigest(scope)
	raw, err := json.Marshal(c)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}
func parseUserCursor(raw, scope string) (userPageCursor, error) {
	var c userPageCursor
	if raw == "" {
		return c, nil
	}
	if len(raw) <= 768 {
		b, e := base64.RawURLEncoding.DecodeString(raw)
		if e == nil && json.Unmarshal(b, &c) == nil && c.Scope == proofDigest(scope) && !c.At.IsZero() && c.At.Year() >= 1 && c.ID >= 0 && (c.ID > 0 || c.PublicID != "") {
			return c, nil
		}
	}
	return c, errors.New("invalid or mismatched page cursor")
}

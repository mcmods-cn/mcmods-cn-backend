package httpapi

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

type createdTimeCursor struct {
	Version   int       `json:"v"`
	Scope     string    `json:"s"`
	CreatedAt time.Time `json:"createdAt"`
	ID        int64     `json:"id"`
}

func encodeTimeCursor(cursor any) string {
	raw, _ := json.Marshal(cursor)
	return base64.RawURLEncoding.EncodeToString(raw)
}

// Keep wire-specific time field names strict while sharing all validation.
func decodeTimeCursor[T any](raw, scope string, version int, message string, fields func(*T) (int, string, *time.Time, int64)) (*T, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	invalid := errors.New(message)
	if len(raw) > 2048 {
		return nil, invalid
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(raw)
	if err != nil || base64.RawURLEncoding.EncodeToString(decoded) != raw {
		return nil, invalid
	}
	decoder := json.NewDecoder(bytes.NewReader(decoded))
	decoder.DisallowUnknownFields()
	var cursor T
	if decoder.Decode(&cursor) != nil || ensureJSONEOF(decoder) != nil {
		return nil, invalid
	}
	v, s, at, id := fields(&cursor)
	if v != version || s != scope || at.IsZero() || id <= 0 {
		return nil, invalid
	}
	*at = at.UTC()
	return &cursor, nil
}
func decodeCreatedCursor(raw, scope string, version int, message string) (*createdTimeCursor, error) {
	return decodeTimeCursor(raw, scope, version, message, func(c *createdTimeCursor) (int, string, *time.Time, int64) {
		return c.Version, c.Scope, &c.CreatedAt, c.ID
	})
}

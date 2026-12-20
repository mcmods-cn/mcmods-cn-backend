package queue

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mcmods-cn-backend/internal/diagnostic"
	"strings"
	"time"
)

var ErrInvalidEventEnvelope = errors.New("invalid event envelope")

type EventEnvelope struct {
	OperationID   string          `json:"operation_id,omitempty"`
	DeliveryID    string          `json:"delivery_id,omitempty"`
	EventID       string          `json:"event_id"`
	EventType     string          `json:"event_type"`
	SchemaVersion int             `json:"schema_version"`
	OccurredAt    time.Time       `json:"occurred_at"`
	AggregateType string          `json:"aggregate_type"`
	AggregateID   string          `json:"aggregate_id"`
	TraceID       string          `json:"trace_id,omitempty"`
	Payload       json.RawMessage `json:"payload"`
}

type eventIDContextKey struct{}

func WithEventID(ctx context.Context, eventID string) context.Context {
	return context.WithValue(ctx, eventIDContextKey{}, eventID)
}

func EventIDFromContext(ctx context.Context) string {
	value, _ := ctx.Value(eventIDContextKey{}).(string)
	return value
}

func UnwrapEvent(raw []byte) ([]byte, *EventEnvelope, error) {
	var envelope EventEnvelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrInvalidEventEnvelope, err)
	}
	if strings.TrimSpace(envelope.EventID) == "" || strings.TrimSpace(envelope.EventType) == "" || envelope.SchemaVersion != 1 ||
		envelope.OccurredAt.IsZero() || strings.TrimSpace(envelope.AggregateType) == "" || strings.TrimSpace(envelope.AggregateID) == "" ||
		len(envelope.Payload) == 0 || bytes.Equal(bytes.TrimSpace(envelope.Payload), []byte("null")) {
		return nil, nil, ErrInvalidEventEnvelope
	}
	if envelope.OperationID == "" {
		envelope.OperationID = envelope.EventID
	}
	if envelope.DeliveryID == "" {
		envelope.DeliveryID = envelope.EventID
	}
	for _, id := range []string{envelope.EventID, envelope.OperationID, envelope.DeliveryID} {
		if strings.TrimSpace(id) != id || len(id) > 512 || strings.ContainsAny(id, "\r\n\x00") {
			return nil, nil, ErrInvalidEventEnvelope
		}
	}
	return envelope.Payload, &envelope, nil
}

type operationKey struct{}

func WithOperationID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, operationKey{}, id)
}
func OperationIDFromContext(ctx context.Context) string {
	if id, _ := ctx.Value(operationKey{}).(string); id != "" {
		return id
	}
	return EventIDFromContext(ctx)
}
func eventContext(ctx context.Context, e *EventEnvelope) context.Context {
	return WithOperationID(WithEventID(diagnostic.WithTrace(ctx, e.TraceID, ""), e.EventID), e.OperationID)
}

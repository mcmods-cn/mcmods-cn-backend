package httpapi

import (
	"encoding/json"
	"errors"
	"github.com/jackc/pgx/v5/pgxpool"
	"strings"
	"testing"
	"time"

	"mcmods-cn-backend/internal/config"
	"mcmods-cn-backend/internal/queue"
)

func TestNATSUpdateRequiresCompleteReliabilityConfig(t *testing.T) {
	request := completeNATSUpdateRequest()
	request.OutboxEnabled = natsPtr(false)
	var field *natsFieldError
	if _, err := request.config(config.NATSConfig{}); !errors.As(err, &field) || field.Field != "outboxEnabled" || field.Reason != "read_only" {
		t.Fatalf("unexpected rejection: %v", err)
	}
	request.OutboxEnabled = nil
	if cfg, err := request.config(config.NATSConfig{}); err != nil || !cfg.OutboxEnabled {
		t.Fatalf("omitting the legacy field changed mandatory outbox delivery: enabled=%t err=%v", cfg.OutboxEnabled, err)
	}
	request = completeNATSUpdateRequest()
	request.JetStream.PublishTimeoutSeconds = nil
	if _, err := request.config(config.NATSConfig{}); err == nil {
		t.Fatal("expected an incomplete JetStream object to reject the complete PUT")
	}
}

func TestNATSUpdatePreservesOrExplicitlyClearsSecrets(t *testing.T) {
	request := completeNATSUpdateRequest()
	empty := ""
	request.Password = &empty
	request.ClearToken = true
	current := config.NATSConfig{URL: *request.URL, Password: "saved-password", Token: "saved-token"}
	next, err := request.config(current)
	if err != nil {
		t.Fatal(err)
	}
	if next.Password != "saved-password" {
		t.Fatalf("blank replacement should retain the password, got %q", next.Password)
	}
	if next.Token != "" {
		t.Fatalf("clearToken should remove the token, got %q", next.Token)
	}

	replacement := "replacement"
	request.Token = &replacement
	if _, err = request.config(current); err == nil {
		t.Fatal("expected replacement plus clearToken to be rejected")
	}
}

func TestNATSResponseIncludesAllReliabilityFields(t *testing.T) {
	cfg := queue.NormalizeConfig(config.NATSConfig{
		OutboxEnabled: true,
		Realtime:      true,
		JetStream: config.JetStreamConfig{
			Enabled: true, Stream: "AUDIT", MaxDeliver: 9,
			AckWait: 45 * time.Second, PublishTimeout: 4 * time.Second,
		},
	})
	response := redactNATSConfig(cfg, queue.Status{})
	if !response.OutboxEnabled || !response.Realtime || !response.JetStream.Enabled {
		t.Fatalf("reliability fields missing from response: %#v", response)
	}
	if response.JetStream.AckWaitSeconds != 45 || response.JetStream.PublishTimeoutSeconds != 4 {
		t.Fatalf("unexpected JetStream duration DTO: %#v", response.JetStream)
	}
}

func completeNATSUpdateRequest() natsConfigUpdateRequest {
	tasks := []config.NATSTaskConfig{{Code: "ai", Enabled: true, Subject: "ai.tasks", QueueGroup: "ai", MaxConcurrent: 2, TimeoutSeconds: 30}}
	return natsConfigUpdateRequest{
		Enabled: natsPtr(false), URL: natsPtr("nats://127.0.0.1:4222"), Username: natsPtr(""),
		SubjectPrefix: natsPtr("mcmods"), Tasks: &tasks, OutboxEnabled: natsPtr(true), Realtime: natsPtr(false),
		JetStream: &natsJetStreamUpdateRequest{
			Enabled: natsPtr(false), Stream: natsPtr("MCMODS_TASKS"), MaxDeliver: natsPtr(8),
			AckWaitSeconds: natsPtr(300), PublishTimeoutSeconds: natsPtr(5),
		},
	}
}

func natsPtr[T any](value T) *T { return &value }

func TestNATSNewStreamBudgetIsPreservedForOlderClients(t *testing.T) {
	request := completeNATSUpdateRequest()
	current := config.NATSConfig{JetStream: config.JetStreamConfig{NewStreamMaxBytes: 64 << 20}}
	next, err := request.config(current)
	if err != nil || next.JetStream.NewStreamMaxBytes != current.JetStream.NewStreamMaxBytes {
		t.Fatalf("old PUT lost creation-only budget: %d/%v", next.JetStream.NewStreamMaxBytes, err)
	}
	request.JetStream.NewStreamMaxBytes = natsPtr(int64(128 << 20))
	next, err = request.config(current)
	if err != nil || redactNATSConfig(next, queue.Status{}).JetStream.NewStreamMaxBytes != 128<<20 {
		t.Fatalf("new stream budget did not round-trip: %v", err)
	}
	request.JetStream.NewStreamMaxBytes = natsPtr(int64(0))
	if _, err = request.config(current); err == nil {
		t.Fatal("accepted an unlimited new stream budget")
	}
}

func TestNATSSavedCredentialsStayWithTheirConfiguredDestinations(t *testing.T) {
	r := completeNATSUpdateRequest()
	r.Username = natsPtr("ops")
	current := config.NATSConfig{URL: "nats://BROKER.example:4222,nats://peer.example:4222", Username: "ops", Password: "existing-password", Token: "existing-token"}
	r.URL = natsPtr("broker.example")
	if got, err := r.config(current); err != nil || got.Password != current.Password || got.Token != current.Token {
		t.Fatalf("retaining a known subset: err=%v", err)
	}
	r.URL = natsPtr("nats://broker.example,nats://new.example")
	if _, err := r.config(current); !errors.Is(err, errNATSCredentialDecision) {
		t.Fatalf("missing both credential decisions: %v", err)
	}
	r.Password = natsPtr("new-password")
	if _, err := r.config(current); !errors.Is(err, errNATSCredentialDecision) {
		t.Fatalf("missing independent token decision: %v", err)
	}
	r.ClearToken = true
	if got, err := r.config(current); err != nil || got.Password != "new-password" || got.Token != "" {
		t.Fatalf("explicit independent decisions did not apply: %v", err)
	}
	r.Username, r.URL, r.Password, r.ClearToken = natsPtr("another-user"), natsPtr(current.URL), nil, false
	if _, err := r.config(current); !errors.Is(err, errNATSCredentialDecision) {
		t.Fatalf("retained password across account change: %v", err)
	}
}

func TestNATSFieldErrorsAndFleetFailureAreSafe(t *testing.T) {
	for _, tc := range []struct {
		field, reason string
		apply         func(*natsConfigUpdateRequest)
	}{
		{"jetStream.maxBytes", "conflict", func(r *natsConfigUpdateRequest) {
			r.JetStream.MaxBytes = new(int64(100))
			r.JetStream.NewStreamMaxBytes = new(int64(200))
		}},
		{"jetStream.ackWaitSeconds", "range", func(r *natsConfigUpdateRequest) { r.JetStream.AckWaitSeconds = new(int(90000)) }},
		{"jetStream.replicas", "choice", func(r *natsConfigUpdateRequest) { r.JetStream.Replicas = new(int(2)) }},
		{"url", "invalid", func(r *natsConfigUpdateRequest) { r.URL = natsPtr("nats://secret@%xy") }},
	} {
		req := completeNATSUpdateRequest()
		tc.apply(&req)
		_, err := req.config(config.NATSConfig{})
		var field *natsFieldError
		if !errors.As(err, &field) || field.Field != tc.field || field.Reason != tc.reason {
			t.Fatalf("%s: %v", tc.field, err)
		}
		data, _ := json.Marshal(field)
		if strings.Contains(string(data), "secret") {
			t.Fatal("URL leaked")
		}
	}
	db, err := pgxpool.New(t.Context(), "postgres://invalid@127.0.0.1:1/unavailable")
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	s := &Server{db: db}
	view := natsConfigResponse{Revision: "committed"}
	s.populateFleet(t.Context(), &view, nil)
	if view.FleetStatus != "unavailable" || view.FleetErrorCode != "NATS_FLEET_UNAVAILABLE" || view.Revision != "committed" || view.Fleet != nil {
		t.Fatal(view)
	}
}

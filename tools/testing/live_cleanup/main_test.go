package main

import (
	"errors"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"mcmods-cn-backend/internal/queue"
	"testing"
	"time"
)

func TestOwnedPairDeletionAndInterruptedRetry(t *testing.T) {
	s, e := server.NewServer(&server.Options{JetStream: true, StoreDir: t.TempDir(), Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true})
	if e != nil {
		t.Fatal(e)
	}
	go s.Start()
	defer s.Shutdown()
	if !s.ReadyForConnections(10 * time.Second) {
		t.Fatal("server unavailable")
	}
	nc, err := nats.Connect(s.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	js, _ := nc.JetStream()
	cfg, e := queue.DefaultStreamPolicies("live.abc", "LIVE_ABC")
	if e != nil || len(cfg) != 2 || len(cfg[0].Subjects) != 8 {
		t.Fatal(cfg, e)
	}
	add := func(c nats.StreamConfig) {
		if _, e := js.AddStream(&c); e != nil {
			t.Fatal(e)
		}
	}
	add(nats.StreamConfig{Name: "NEIGHBOR", Subjects: []string{"live.neighbor.>"}})
	add(cfg[0])
	add(nats.StreamConfig{Name: "LIVE_ABC_DLQ", Subjects: []string{"foreign.>"}})
	remove := func() error { _, e := removeStreams(t.Context(), js, "LIVE_ABC", "live.abc"); return e }
	if remove() == nil {
		t.Fatal("foreign DLQ accepted")
	}
	if _, e = js.StreamInfo(cfg[0].Name); e != nil {
		t.Fatal("main removed before DLQ validation")
	}
	if e = js.DeleteStream("LIVE_ABC_DLQ"); e != nil {
		t.Fatal(e)
	}
	add(cfg[1])
	if e = remove(); e != nil {
		t.Fatal(e)
	}
	for _, c := range cfg {
		if _, e = js.StreamInfo(c.Name); !errors.Is(e, nats.ErrStreamNotFound) {
			t.Fatal(e)
		}
		add(c)
		if e = remove(); e != nil {
			t.Fatal(e)
		}
	}
	if e = remove(); e != nil {
		t.Fatal(e)
	}
	if _, e = js.StreamInfo("NEIGHBOR"); e != nil {
		t.Fatal("neighbor removed")
	}
}

package main

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

func TestSnapshotAndRestoreWithRealJetStream(t *testing.T) {
	s, err := server.NewServer(&server.Options{JetStream: true, StoreDir: t.TempDir(), Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatal(err)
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
	for _, name := range []string{"TASK", "TASK_DLQ"} {
		dir := t.TempDir()
		if _, err = js.AddStream(&nats.StreamConfig{Name: name, Subjects: []string{name + ".events"}}); err != nil {
			t.Fatal(err)
		}
		if _, err = js.Publish(name+".events", []byte("job")); err != nil {
			t.Fatal(err)
		}
		sub, err := js.PullSubscribe(name+".events", "test")
		if err != nil {
			t.Fatal(err)
		}
		msgs, err := sub.Fetch(1)
		if err != nil {
			t.Fatal(err)
		}
		if err = msgs[0].AckSync(); err != nil {
			t.Fatal(err)
		}
		if err = snapshot(nc, js, dir, name, true); err != nil {
			t.Fatal(err)
		}
		if err = js.DeleteStream(name); err != nil {
			t.Fatal(err)
		}
		if err = restore(nc, js, dir, name); err != nil {
			t.Fatal(err)
		}
		current, err := observe(js, name)
		if err != nil {
			t.Fatal(err)
		}
		var m manifest
		raw, _ := os.ReadFile(dir + "/" + name + ".json")
		if json.Unmarshal(raw, &m) != nil || current.ACK["test"].Stream != 1 {
			t.Fatal("ACK missing")
		}
		current.ACK["test"] = position{}
		if m.check(name, current) == nil {
			t.Fatal("bad ACK accepted")
		}
		current.ACK["test"] = position{1, 1}
		current.Last++
		if m.check(name, current) == nil {
			t.Fatal("wrong sequence accepted")
		}
	}
	// Each individual snapshot passes its before/after check. The write to
	// the first stream while starting the second invalidates the whole pair.
	dir := t.TempDir()
	captured := 0
	err = archivePair(js, []string{"TASK", "TASK_DLQ"}, true, func(name string) error {
		if name == "TASK_DLQ" {
			if _, e := js.Publish("TASK.events", []byte("late write")); e != nil {
				return e
			}
		}
		if e := snapshot(nc, js, dir, name, true); e != nil {
			return e
		}
		captured++
		return nil
	})
	if err == nil || captured != 2 || err.Error() != "frozen stream pair changed" {
		t.Fatalf("cross-stream freeze: captured=%d err=%v", captured, err)
	}
}

func TestMovingSnapshotUsesCapturedSequenceAndBoundedACK(t *testing.T) {
	raw, _ := json.Marshal(struct {
		Config nats.StreamConfig
		State  nats.StreamState
	}{
		nats.StreamConfig{Name: "TASK"}, nats.StreamState{FirstSeq: 1, LastSeq: 3, Msgs: 3},
	})
	obs := func(n uint64) observation { return observation{1, n, n, map[string]position{"worker": {n, n}}} }
	m := manifest{Snapshot: raw, Before: obs(2), After: obs(4)}
	if err := m.check("TASK", obs(3)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []observation{obs(2), obs(4), {2, 3, 2, obs(3).ACK}, {1, 3, 3, obs(5).ACK}, {1, 3, 3, nil}} {
		if m.check("TASK", bad) == nil {
			t.Fatalf("accepted invalid observation %#v", bad)
		}
	}
	m.Frozen = true
	if m.check("TASK", obs(3)) == nil {
		t.Fatal("frozen snapshot accepted concurrent writes")
	}
}

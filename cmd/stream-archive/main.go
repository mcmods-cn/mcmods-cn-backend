// stream-archive preserves JetStream snapshot state with bounds on concurrent ACKs.
// The caller supplies an empty staging directory or a verified read-only batch.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"time"

	"github.com/nats-io/nats.go"
)

type position struct{ Consumer, Stream uint64 }
type observation struct {
	First, Last, Messages uint64
	ACK                   map[string]position
}
type manifest struct {
	Snapshot      json.RawMessage
	Before, After observation
	Frozen        bool
}

func observe(js nats.JetStreamContext, name string) (observation, error) {
	info, err := js.StreamInfo(name)
	if err != nil {
		return observation{}, err
	}
	s := info.State
	o := observation{s.FirstSeq, s.LastSeq, s.Msgs, map[string]position{}}
	for c := range js.ConsumersInfo(name) {
		if c == nil || c.Config.Durable == "" || c.Config.AckPolicy != nats.AckExplicitPolicy {
			return o, errors.New("unexpected consumer")
		}
		o.ACK[c.Name] = position{c.AckFloor.Consumer, c.AckFloor.Stream}
	}
	if len(o.ACK) != s.Consumers || s.Consumers == 0 {
		return o, errors.New("consumer inventory incomplete")
	}
	return o, nil
}
func (m manifest) check(name string, restored observation) error {
	var response struct {
		Config nats.StreamConfig
		State  nats.StreamState
		Error  *nats.APIError
	}
	if err := json.Unmarshal(m.Snapshot, &response); err != nil {
		return err
	}
	s, b, a := response.State, m.Before, m.After
	if response.Error != nil || response.Config.Name != name || s.LastSeq < b.Last || s.LastSeq > a.Last ||
		restored.Last != s.LastSeq || restored.First < s.FirstSeq || restored.Messages > s.Msgs ||
		restored.Messages+(restored.First-s.FirstSeq) < s.Msgs {
		return errors.New("snapshot sequence or retained message range mismatch")
	}
	if (restored.First != s.FirstSeq || restored.Messages != s.Msgs) &&
		(response.Config.MaxAge <= 0 || s.FirstTime.IsZero() || time.Since(s.FirstTime) < response.Config.MaxAge ||
			(restored.Messages == 0 && time.Since(s.LastTime) < response.Config.MaxAge)) {
		return errors.New("unexplained loss before stream expiry")
	}
	if m.Frozen && (restored.First != s.FirstSeq || restored.Messages != s.Msgs || b.First != s.FirstSeq || b.Last != s.LastSeq ||
		b.Messages != s.Msgs || a.First != s.FirstSeq || a.Last != s.LastSeq || a.Messages != s.Msgs) {
		return errors.New("frozen stream changed")
	}
	if len(b.ACK) != len(a.ACK) || len(b.ACK) != len(restored.ACK) {
		return errors.New("consumer set changed")
	}
	for k, lo := range b.ACK {
		hi, ok := a.ACK[k]
		got, found := restored.ACK[k]
		if !ok || !found || got.Consumer < lo.Consumer || got.Stream < lo.Stream || got.Consumer > hi.Consumer || got.Stream > hi.Stream ||
			(m.Frozen && lo != hi) {
			return fmt.Errorf("consumer ACK mismatch: %s", k)
		}
	}
	return nil
}

func snapshot(nc *nats.Conn, js nats.JetStreamContext, dir, name string, frozen bool) error {
	b, err := observe(js, name)
	if err != nil {
		return err
	}
	inbox := nats.NewInbox()
	sub, err := nc.SubscribeSync(inbox)
	if err != nil {
		return err
	}
	defer sub.Unsubscribe()
	request, _ := json.Marshal(map[string]any{"deliver_subject": inbox, "jsck": true, "no_consumers": false, "chunk_size": 131072})
	reply, err := nc.Request("$JS.API.STREAM.SNAPSHOT."+name, request, 5*time.Minute)
	if err != nil {
		return err
	}
	var meta struct {
		Error  *nats.APIError
		Config nats.StreamConfig
		State  nats.StreamState
	}
	if json.Unmarshal(reply.Data, &meta) != nil || meta.Error != nil || meta.Config.Name != name {
		return errors.New("snapshot request rejected")
	}
	path := filepath.Join(dir, name)
	out, err := os.OpenFile(path+".snap", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer out.Close()
	for {
		msg, err := sub.NextMsg(time.Minute)
		if err != nil {
			return err
		}
		if len(msg.Data) == 0 {
			if code := msg.Header.Get("Status"); code != "" && code != "204" {
				return errors.New("snapshot transfer failed")
			}
			break
		}
		if _, err = out.Write(msg.Data); err != nil {
			return err
		}
		if msg.Reply != "" {
			if err = msg.Respond(nil); err != nil {
				return err
			}
		}
	}
	if err = out.Sync(); err != nil {
		return err
	}
	after, err := observe(js, name)
	if err != nil {
		return err
	}
	m := manifest{reply.Data, b, after, frozen}
	if err = m.check(name, observation{meta.State.FirstSeq, meta.State.LastSeq, meta.State.Msgs, b.ACK}); err != nil {
		return err
	}
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return os.WriteFile(path+".json", data, 0600)
}

func restore(nc *nats.Conn, js nats.JetStreamContext, dir, name string) error {
	path := filepath.Join(dir, name)
	data, err := os.ReadFile(path + ".json")
	if err != nil {
		return err
	}
	var m manifest
	if err = json.Unmarshal(data, &m); err != nil {
		return err
	}
	var header map[string]json.RawMessage
	if err = json.Unmarshal(m.Snapshot, &header); err != nil {
		return err
	}
	var cfg nats.StreamConfig
	if json.Unmarshal(header["config"], &cfg) != nil || cfg.Name != name {
		return errors.New("invalid restore target")
	}
	request, _ := json.Marshal(map[string]json.RawMessage{"config": header["config"], "state": header["state"]})
	input, err := os.Open(path + ".snap")
	if err != nil {
		return err
	}
	defer input.Close()
	start, err := nc.Request("$JS.API.STREAM.RESTORE."+name, request, time.Minute)
	if err != nil {
		return err
	}
	var result struct {
		Subject string `json:"deliver_subject"`
		Error   *nats.APIError
	}
	if json.Unmarshal(start.Data, &result) != nil || result.Error != nil || result.Subject == "" {
		return errors.New("restore rejected")
	}
	buf := make([]byte, 128*1024)
	for {
		n, e := input.Read(buf)
		if e != nil && e != io.EOF {
			return e
		}
		reply, err := nc.Request(result.Subject, buf[:n], 2*time.Minute)
		if err != nil {
			return err
		}
		if n == 0 {
			var resp struct {
				Error  *nats.APIError
				Config nats.StreamConfig
			}
			if json.Unmarshal(reply.Data, &resp) != nil || resp.Error != nil || resp.Config.Name != name {
				return errors.New("restore incomplete")
			}
			break
		}
		if len(reply.Data) != 0 {
			return errors.New("restore chunk rejected")
		}
	}
	current, err := observe(js, name)
	if err != nil {
		return err
	}
	return m.check(name, current)
}

func run() error {
	endpoint, stream := os.Getenv("NATS_URL"), os.Getenv("NATS_STREAM")
	if len(os.Args) != 3 || !regexp.MustCompile("^[A-Za-z0-9_-]+$").MatchString(stream) {
		return errors.New("invalid input")
	}
	recovering := os.Args[1] == "restore"
	if recovering && endpoint != "tls://nats-restore.data.svc:4222" || !recovering && (os.Args[1] != "backup" || endpoint != "tls://nats.data.svc:4222") {
		return errors.New("invalid endpoint")
	}
	opts := []nats.Option{nats.NoReconnect(), nats.Timeout(10 * time.Second)}
	if token := os.Getenv("NATS_TOKEN"); token != "" {
		opts = append(opts, nats.Token(token))
	} else if user := os.Getenv("NATS_USERNAME"); user != "" && os.Getenv("NATS_PASSWORD") != "" {
		opts = append(opts, nats.UserInfo(user, os.Getenv("NATS_PASSWORD")))
	} else {
		return errors.New("missing credentials")
	}
	nc, err := nats.Connect(endpoint, opts...)
	if err != nil {
		return err
	}
	defer nc.Close()
	js, err := nc.JetStream(nats.MaxWait(30 * time.Second))
	if err != nil {
		return err
	}
	streams := []string{stream, stream + "_DLQ"}
	frozen := os.Getenv("FROZEN") == "true" && !recovering
	if frozen && (os.Getenv("FREEZE_RECEIPT") == "" || os.Getenv("BACKUP_SCOPE") == "") {
		return errors.New("missing recovery fence")
	}
	if recovering {
		for _, name := range streams {
			if _, err := js.StreamInfo(name); !errors.Is(err, nats.ErrStreamNotFound) {
				return errors.New("restore requires empty isolated streams")
			}
		}
	}
	return archivePair(js, streams, frozen, func(name string) error {
		if recovering {
			return restore(nc, js, os.Args[2], name)
		}
		return snapshot(nc, js, os.Args[2], name, frozen)
	})
}

func archivePair(js nats.JetStreamContext, streams []string, frozen bool, capture func(string) error) error {
	initial := map[string]observation{}
	if frozen {
		for _, name := range streams {
			before, err := observe(js, name)
			if err != nil {
				return err
			}
			initial[name] = before
		}
	}
	for _, name := range streams {
		if err := capture(name); err != nil {
			return fmt.Errorf("stream %s: %w", name, err)
		}
	}
	if frozen {
		for _, name := range streams {
			after, e := observe(js, name)
			if e != nil || !reflect.DeepEqual(after, initial[name]) {
				return errors.New("frozen stream pair changed")
			}
		}
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

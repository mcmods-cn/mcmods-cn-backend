// Private test-resource cleanup; Python verifies container owners and endpoints.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"mcmods-cn-backend/internal/queue"

	"github.com/nats-io/nats.go"
	"github.com/redis/go-redis/v9"
)

func main() {
	if err := run(); err != nil {
		// Avoid rendering sensitive provider URLs or environment values.
		fmt.Fprintln(os.Stderr, "exact owned namespace cleanup failed; inspect private input/guards")
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) != 2 {
		return errors.New("private environment file is required")
	}
	data, err := os.ReadFile(os.Args[1])
	if err != nil {
		return err
	}
	var env map[string]string
	if err := json.Unmarshal(data, &env); err != nil {
		return err
	}
	namespace := env["REDIS_NAMESPACE"]
	if !regexp.MustCompile(`^live_[a-f0-9]{32}$`).MatchString(namespace) {
		return errors.New("invalid owned namespace")
	}
	nonce := strings.TrimPrefix(namespace, "live_")
	stream := "LIVE_" + strings.ToUpper(nonce)
	if env["NATS_JETSTREAM_STREAM"] != stream || env["NATS_SUBJECT_PREFIX"] != "live."+nonce {
		return errors.New("NATS namespace mismatch")
	}
	if env["REDIS_PREFIX"] != "" && env["REDIS_PREFIX"] != "mcmods" {
		return errors.New("unexpected Redis prefix")
	}
	if env["REDIS_DB"] != "" && env["REDIS_DB"] != "0" {
		return errors.New("unexpected Redis DB")
	}
	for _, key := range []string{"REDIS_USERNAME", "REDIS_PASSWORD", "NATS_TOKEN", "NATS_USERNAME", "NATS_PASSWORD"} {
		if env[key] != "" {
			return errors.New("credentials are not expected in this fresh scope")
		}
	}
	host, _, err := net.SplitHostPort(env["REDIS_ADDR"])
	if err != nil || host != "127.0.0.1" {
		return errors.New("Redis is not loopback")
	}
	u, err := url.Parse(env["NATS_URL"])
	if err != nil || u.Scheme != "nats" || u.Hostname() != "127.0.0.1" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" {
		return errors.New("NATS is not a plain loopback endpoint")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	client := redis.NewClient(&redis.Options{Addr: env["REDIS_ADDR"], DialTimeout: 3 * time.Second, ReadTimeout: 3 * time.Second, WriteTimeout: 3 * time.Second})
	defer client.Close()
	prefix := "mcmods:" + namespace + ":"
	var removed int64
	var cursor uint64
	for {
		keys, next, err := client.Scan(ctx, cursor, prefix+"*", 100).Result()
		if err != nil {
			return err
		}
		for _, key := range keys {
			if !strings.HasPrefix(key, prefix) {
				return errors.New("Redis key escaped scope")
			}
		}
		if len(keys) > 0 {
			count, err := client.Del(ctx, keys...).Result()
			if err != nil {
				return err
			}
			removed += count
		}
		cursor = next
		if cursor == 0 {
			break
		}
	}
	cursor = 0
	for {
		left, next, err := client.Scan(ctx, cursor, prefix+"*", 100).Result()
		if err != nil || len(left) > 0 {
			return errors.New("Redis own keys remain")
		}
		cursor = next
		if cursor == 0 {
			break
		}
	}
	nc, err := nats.Connect(env["NATS_URL"], nats.Timeout(3*time.Second), nats.NoReconnect())
	if err != nil {
		return err
	}
	defer nc.Close()
	js, err := nc.JetStream(nats.MaxWait(3 * time.Second))
	if err != nil {
		return err
	}
	streamRemoved, err := removeStreams(ctx, js, stream, "live."+nonce)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"redis_removed_keys": removed, "redis_namespace_empty": true, "nats_owned_stream_removed": streamRemoved, "nats_owned_stream_absent": true, "nats_owned_dlq_absent": true, "other_namespaces_untouched": true})
}

func removeStreams(ctx context.Context, js nats.JetStreamContext, name, prefix string) (bool, error) {
	expected, err := queue.DefaultStreamPolicies(prefix, name)
	if err != nil {
		return false, err
	}
	existing := map[string]time.Time{}
	inspect := func(want nats.StreamConfig) (time.Time, error) {
		info, err := js.StreamInfo(want.Name, nats.Context(ctx))
		if errors.Is(err, nats.ErrStreamNotFound) {
			return time.Time{}, nil
		}
		if err != nil {
			return time.Time{}, err
		}
		got := info.Config
		slices.Sort(got.Subjects)
		slices.Sort(want.Subjects)
		if got.Name != want.Name || !slices.Equal(want.Subjects, got.Subjects) || got.Mirror != nil || len(got.Sources) > 0 || got.SubjectTransform != nil || got.RePublish != nil || info.Created.IsZero() {
			return time.Time{}, errors.New("not an owned stream topology")
		}
		return info.Created, nil
	}
	for _, want := range expected {
		created, err := inspect(want)
		if err != nil {
			return false, err
		}
		if !created.IsZero() {
			existing[want.Name] = created
		}
	}
	for _, want := range expected {
		if created, ok := existing[want.Name]; ok {
			current, err := inspect(want)
			if err != nil || !current.Equal(created) {
				return false, errors.New("stream identity changed")
			}
			if err = js.DeleteStream(want.Name, nats.Context(ctx)); err != nil {
				return false, err
			}
		}
	}
	for _, want := range expected {
		if _, err = js.StreamInfo(want.Name, nats.Context(ctx)); !errors.Is(err, nats.ErrStreamNotFound) {
			return false, errors.New("stream deletion was not confirmed")
		}
	}
	return len(existing) > 0, nil
}

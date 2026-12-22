package querycache

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"mcmods-cn-backend/internal/config"
)

func TestRedisBlackholeAndLoadBudget(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	c := New(config.RedisConfig{Enabled: true, Addr: l.Addr().String(), LoadConcurrency: 1, RateLimitFailClosed: true})
	defer c.Close()
	start := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	if err := c.CheckRateLimit(ctx); err == nil || time.Since(start) > 600*time.Millisecond {
		t.Fatalf("blackhole took %v: %v", time.Since(start), err)
	}
	if !c.ConsumeRateLimit(ctx, "login", 5, time.Minute).Unavailable {
		t.Fatal("failed open")
	}
	if err := c.acquireLoad(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer c.releaseLoad()
	c.pauseQueries(errors.New("down"))
	_, err = c.GetOrLoad(t.Context(), "distinct", func(context.Context) ([]byte, error) { t.Fatal("over budget"); return nil, nil })
	if !errors.Is(err, ErrLoadBusy) {
		t.Fatal(err)
	}
}

func TestClusterTagAndSentinel(t *testing.T) {
	store := miniredis.RunT(t)
	cfg := config.RedisConfig{Enabled: true, Mode: "cluster", Namespace: "test", Addrs: []string{store.Addr()}, UnreadCounterEnabled: true}
	c := New(cfg)
	defer c.Close()
	if _, ok := c.redis.(*redis.ClusterClient); !ok {
		t.Fatal("not a cluster")
	}
	for _, key := range []string{"unread:global-epoch", "unread:user:1", "realtime:all", "presence:{x}"} {
		k, _ := c.redisKey(key)
		family, _, _ := strings.Cut(key, ":")
		if !strings.HasPrefix(k, "mcmods:test:v2:{"+family+"}:") {
			t.Fatal(k)
		}
	}
	cfg.Mode = "sentinel"
	cfg.MasterName = "test"
	// Construction does not depend on the local Redis fixture speaking Sentinel.
	sentinel := New(cfg)
	defer sentinel.Close()
	if _, ok := sentinel.redis.(*redis.Client); !ok {
		t.Fatal("expected failover client")
	}
	cfg.Mode = "standalone"
	cfg.Addr = store.Addr()
	c2 := New(cfg)
	defer c2.Close()
	for _, key := range []string{"abc*1", "abc2"} {
		c2.Set(t.Context(), key, []byte("hello"), time.Minute)
	}
	c2.InvalidatePrefix(t.Context(), "abc*")
	if store.Exists(c2.prefix+"abc*1") || !store.Exists(c2.prefix+"abc2") {
		t.Fatal(store.Keys())
	}
}

func TestTTLJitterWithinMaximum(t *testing.T) {
	values := map[time.Duration]bool{}
	for range 20 {
		d := jitterTTL(time.Minute)
		if d < 54*time.Second || d > time.Minute {
			t.Fatal(d)
		}
		values[d] = true
	}
	if len(values) < 2 {
		t.Fatal("no jitter")
	}
}

func TestRedisTLSRequiresTrustedServer(t *testing.T) {
	fixture := httptest.NewTLSServer(nil)
	defer fixture.Close()
	m := miniredis.NewMiniRedis()
	if err := m.StartTLS(&tls.Config{Certificates: fixture.TLS.Certificates, MinVersion: tls.VersionTLS12}); err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: fixture.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"127.0.0.1", "wrong.invalid"} {
		c := New(config.RedisConfig{Enabled: true, Addr: m.Addr(), TLS: true, CAFile: ca, ServerName: name})
		err := c.CheckRateLimit(t.Context())
		c.Close()
		if (err == nil) != (name == "127.0.0.1") {
			t.Fatalf("server identity %s: %v", name, err)
		}
	}
}

// Each process owns a private working directory and random credentials. Never
// reconfigure the provisioner's Redis instance or an external cluster.
func TestOwnedRedisSentinelAndCluster(t *testing.T) {
	binary := os.Getenv("MCMODS_TEST_REDIS_BINARY")
	if binary == "" {
		t.Skip("requires registered redis-server executable")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Second)
	defer cancel()
	var nonce [20]byte
	rand.Read(nonce[:])
	password := hex.EncodeToString(nonce[:])
	busPorts := map[string]int{}
	start := func(extra string, sentinel bool) string {
		t.Helper()
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := l.Addr().String()
		port := l.Addr().(*net.TCPAddr).Port
		if strings.Contains(extra, "cluster-enabled yes") {
			bus, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				l.Close()
				t.Fatal(err)
			}
			busPorts[addr] = bus.Addr().(*net.TCPAddr).Port
			extra += fmt.Sprintf("\ncluster-port %d", busPorts[addr])
			bus.Close()
		}
		l.Close()
		dir := t.TempDir()
		args := []string{"redis.conf"}
		if sentinel {
			args = append(args, "--sentinel")
		}
		conf := fmt.Sprintf("bind 127.0.0.1\nport %d\nrequirepass %s\nsave \"\"\nappendonly no\n%s\n", port, password, extra)
		if err = os.WriteFile(filepath.Join(dir, args[0]), []byte(conf), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Dir = dir
		if err = cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		client := redis.NewClient(&redis.Options{Addr: addr, Password: password, MaxRetries: -1, DialTimeout: 100 * time.Millisecond, DialerRetries: 1})
		defer client.Close()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			if client.Ping(ctx).Err() == nil {
				return addr
			}
		}
		t.Fatal("private redis failed startup")
		return ""
	}
	master := start("", false)
	_, port, _ := net.SplitHostPort(master)
	replica := start("replicaof 127.0.0.1 "+port+"\nmasterauth "+password, false)
	sentinel := start("sentinel monitor test 127.0.0.1 "+port+" 1\nsentinel auth-pass test "+password+"\nsentinel failover-timeout test 15000", true)
	cluster := start("cluster-enabled yes\ncluster-config-file nodes.conf\ncluster-announce-ip 127.0.0.1", false)
	admin := redis.NewClient(&redis.Options{Addr: cluster, Password: password})
	defer admin.Close()
	if err := admin.Do(ctx, "CLUSTER", "ADDSLOTSRANGE", 0, 16383).Err(); err != nil {
		t.Fatal(err)
	}
	for i, endpoint := range []string{sentinel, cluster} {
		mode := []string{"sentinel", "cluster"}[i]
		cfg := config.RedisConfig{Mode: mode, Enabled: true, Password: password, Addrs: []string{endpoint}, RateLimitFailClosed: true, UnreadCounterEnabled: true, Namespace: "test" + strconv.Itoa(i)}
		if i == 0 {
			cfg.MasterName = "test"
			cfg.SentinelPassword = password
		}
		c := New(cfg)
		defer c.Close()
		for deadline := time.Now().Add(6 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			err := c.CheckRateLimit(ctx)
			if err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s writable check: %v", mode, err)
			}
		}
		assertUnreadSummaryFollowsPeerUpdates(t, c)
		lease, result := c.AcquireRealtimeLease(ctx, 1, "sid", 1, 1, 1, time.Minute)
		if !result.Allowed || !lease.Refresh(ctx) {
			t.Fatal(mode, result)
		}
		lease.Release(ctx)
		q := QuotaKey{Current: "{a}", Previous: "{b}"}
		for n := range 2 {
			if r := c.ConsumeRateLimitPolicyWithKeys(ctx, q, 1, 1, time.Minute); r.Unavailable || r.Allowed != (n == 0) {
				t.Fatal(mode, r)
			}
		}
		throttle, ok, err := c.ClaimThrottleLeaseWithKeys(ctx, q, time.Minute)
		if err != nil || !ok || throttle.Release(ctx) != nil {
			t.Fatal(mode, "throttle", err)
		}
		c.TouchUserPresence(ctx, 7, "abc", time.Now(), time.Minute)
		if !c.UsersOnline(ctx, []int64{7}, time.Now(), time.Minute)[7] {
			t.Fatal(mode, "presence")
		}
		c.RemoveUserPresence(ctx, 7, "abc", time.Now(), time.Minute)
		for _, k := range []string{"group:a", "group:b", "other:a", "other:b"} {
			if !c.SetShared(ctx, k, []byte("x"), time.Minute) {
				t.Fatal(mode, k)
			}
		}
		c.InvalidatePrefix(ctx, "group:")
		if err = c.DeleteShared(ctx, "other:a", "other:b"); err != nil {
			t.Fatal(err)
		}
		for _, logical := range []string{"group:a", "group:b", "other:a", "other:b"} {
			key, _ := c.redisKey(logical)
			if count, err := c.redis.Exists(ctx, key).Result(); err != nil || count != 0 {
				t.Fatal(mode, count, err)
			}
		}
		connect := func(addr string) *redis.Client {
			client := redis.NewClient(&redis.Options{Addr: addr, Password: password, MaxRetries: -1, ReadTimeout: time.Second})
			t.Cleanup(func() { client.Close() })
			return client
		}
		await := func(name string, ok func() bool) {
			t.Helper()
			for end := time.Now().Add(22 * time.Second); time.Now().Before(end) && ctx.Err() == nil; time.Sleep(100 * time.Millisecond) {
				if ok() {
					return
				}
			}
			t.Fatal(mode, name, "timeout")
		}
		if mode == "sentinel" {
			controller, peer := connect(sentinel), connect(replica)
			await("replication", func() bool {
				info, _ := peer.Info(ctx, "replication").Result()
				peers, _ := controller.Do(ctx, "SENTINEL", "REPLICAS", "test").Slice()
				return strings.Contains(info, "master_link_status:up") && len(peers) == 1
			})
			await("begin promotion", func() bool { return controller.Do(ctx, "SENTINEL", "FAILOVER", "test").Err() == nil })
			await("new primary", func() bool {
				host, _ := controller.Do(ctx, "SENTINEL", "GET-MASTER-ADDR-BY-NAME", "test").StringSlice()
				return len(host) == 2 && net.JoinHostPort(host[0], host[1]) == replica && c.CheckRateLimit(ctx) == nil
			})
			await("write via new primary", func() bool {
				return c.SetShared(ctx, "promoted", []byte("y"), time.Minute) && peer.Get(ctx, c.prefix+"promoted").Val() == "y"
			})
			continue
		}
		// Move an empty domain slot; both masters are owned by this test.
		// Existing clients must refresh MOVED without reapplying uncertain writes.
		other := start("cluster-enabled yes\ncluster-config-file nodes.conf\ncluster-announce-ip 127.0.0.1", false)
		peer := connect(other)
		_, peerPort, _ := net.SplitHostPort(other)
		if err = admin.Do(ctx, "CLUSTER", "MEET", "127.0.0.1", peerPort, busPorts[other]).Err(); err != nil {
			t.Fatal(err)
		}
		await("gossip", func() bool {
			return strings.Contains(peer.ClusterInfo(ctx).Val(), "cluster_state:ok") && strings.Contains(admin.ClusterInfo(ctx).Val(), "cluster_known_nodes:2")
		})
		target := peer.Do(ctx, "CLUSTER", "MYID").Val()
		// Use another namespace so existing lease/quota keys stay untouched.
		cfg.Namespace = "movetest"
		moving := New(cfg)
		defer moving.Close()
		key, _ := moving.redisKey("moved")
		slot, err := admin.ClusterKeySlot(ctx, key).Result()
		if err != nil {
			t.Fatal(err)
		}
		if err = moving.CheckRateLimit(ctx); err != nil {
			t.Fatal(err)
		}
		moving.InvalidatePrefix(ctx, "")
		for _, node := range []*redis.Client{peer, admin} {
			if err = node.Do(ctx, "CLUSTER", "SETSLOT", slot, "NODE", target).Err(); err != nil {
				t.Fatal(err)
			}
		}
		await("slot migration", func() bool {
			return moving.SetShared(ctx, "moved", []byte("ok"), time.Minute) && peer.Get(ctx, key).Val() == "ok"
		})
		if err = moving.CheckRateLimit(ctx); err != nil {
			t.Fatal(err)
		}
		moving.InvalidatePrefix(ctx, "")
		if peer.Exists(ctx, key).Val() != 0 {
			t.Fatal("migrated slot not scanned")
		}
	}
}

func TestPeerFillAndLocalExpiry(t *testing.T) {
	store := miniredis.RunT(t)
	cfg := config.RedisConfig{Enabled: true, Addr: store.Addr()}
	first, second := New(cfg), New(cfg)
	defer first.Close()
	defer second.Close()
	key := "settings:v72:public"
	entered := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := first.GetOrLoadTTL(t.Context(), key, time.Minute, func(context.Context) ([]byte, error) {
			close(entered)
			time.Sleep(25 * time.Millisecond)
			return []byte("fresh"), nil
		})
		done <- err
	}()
	<-entered
	value, err := second.GetOrLoadTTL(t.Context(), key, time.Minute, func(context.Context) ([]byte, error) {
		return nil, errors.New("unexpected peer load")
	})
	if err != nil || string(value) != "fresh" {
		t.Fatal(string(value), err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	if err = store.Set(second.prefix+"short", "old"); err != nil {
		t.Fatal(err)
	}
	store.SetTTL(second.prefix+"short", time.Second)
	_, err = second.GetOrLoad(t.Context(), "short", func(context.Context) ([]byte, error) { return nil, errors.New("unexpected load") })
	store.FastForward(time.Second)
	if _, stale := second.Get(t.Context(), "short"); err != nil || stale || time.Until(second.local["short"].expiresAt) > time.Second {
		t.Fatal("local expiry extended", err)
	}
}

package config

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

func (r RedisConfig) validateTopology(local bool) error {
	switch r.Mode {
	case "", "standalone":
		if len(r.Addrs) > 0 || r.MasterName != "" {
			return errors.New("standalone requires REDIS_ADDR only")
		}
	case "sentinel", "cluster":
		if len(r.Addrs) == 0 {
			return errors.New("REDIS_ADDRS is required")
		}
		if r.Mode == "sentinel" && strings.TrimSpace(r.MasterName) == "" {
			return errors.New("REDIS_MASTER_NAME is required")
		}
		if r.Mode == "cluster" && (r.DB != 0 || strings.ContainsAny(r.Prefix, "{}")) {
			return errors.New("cluster requires REDIS_DB=0 and an untagged REDIS_PREFIX")
		}
	default:
		return errors.New("invalid REDIS_MODE")
	}
	if r.Mode != "sentinel" && (r.MasterName != "" || r.SentinelPassword != "" || r.SentinelUsername != "") {
		return errors.New("sentinel credentials require sentinel mode")
	}
	addresses := r.Addrs
	if len(addresses) == 0 {
		addresses = []string{r.Addr}
	}
	for _, addr := range addresses {
		host, port, err := net.SplitHostPort(addr)
		n, e := strconv.ParseUint(port, 10, 16)
		if err != nil || e != nil || n == 0 || host == "" || strings.ContainsAny(host, "/@ ") {
			return errors.New("invalid Redis host:port")
		}
	}
	if r.DB < 0 || r.DialAttempts < 0 || r.DialAttempts > 3 || r.PoolTimeout < 0 || r.PoolTimeout > time.Second || max(r.DialTimeout, r.WriteTimeout, r.ReadTimeout) > 5*time.Second {
		return errors.New("invalid Redis DB, attempts or timeout budget")
	}
	if r.InsecureSkipVerify && !local {
		return errors.New("REDIS_TLS_INSECURE_SKIP_VERIFY is restricted to single-process development/test")
	}
	_, err := r.TLSConfig()
	return err
}

// Sentinel discovery and Redis data connections use the same trust policy.
func (r RedisConfig) TLSConfig() (*tls.Config, error) {
	if !r.TLS {
		if r.CAFile != "" || r.CertFile != "" || r.KeyFile != "" || r.ServerName != "" || r.InsecureSkipVerify {
			return nil, errors.New("Redis TLS parameters require REDIS_TLS_ENABLED")
		}
		return nil, nil
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: r.ServerName, InsecureSkipVerify: r.InsecureSkipVerify}
	if r.CAFile != "" {
		raw, err := os.ReadFile(r.CAFile)
		pool := x509.NewCertPool()
		if err != nil || !pool.AppendCertsFromPEM(raw) {
			return nil, errors.New("invalid Redis CA file")
		}
		cfg.RootCAs = pool
	}
	if r.CertFile != "" || r.KeyFile != "" {
		cert, err := tls.LoadX509KeyPair(r.CertFile, r.KeyFile)
		if err != nil {
			return nil, errors.New("invalid Redis TLS certificate/key pair")
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	return cfg, nil
}

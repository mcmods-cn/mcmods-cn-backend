package config

import (
	"errors"
	"net/url"
	"strings"
)

func (c Config) Production() bool { return strings.EqualFold(strings.TrimSpace(c.Env), "production") }
func (s SMTPConfig) SecureTransport() bool {
	return !s.Enabled || s.UseTLS && (s.Port == 465 || s.Port == 587)
}
func (c Config) ValidateNATSTransport(n NATSConfig) error {
	if c.Production() && n.Enabled {
		for _, endpoint := range strings.Split(n.URL, ",") {
			u, e := url.Parse(strings.TrimSpace(endpoint))
			if e != nil || u.Scheme != "tls" || u.Hostname() == "" || u.RawQuery != "" || u.Fragment != "" {
				return errors.New("production NATS requires TLS for every endpoint")
			}
		}
	}
	return nil
}
func (c Config) ValidateDatabaseTransport() error {
	if !c.Production() {
		return nil
	}
	invalid := errors.New("production PostgreSQL requires a single verified host and sslmode=verify-full")
	u, e := url.Parse(c.DB.ConnString())
	if e != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Hostname() == "" || strings.Contains(u.Host, ",") {
		return invalid
	}
	q, e := url.ParseQuery(u.RawQuery)
	if e != nil || len(q["sslmode"]) != 1 || q.Get("sslmode") != "verify-full" {
		return invalid
	}
	for k := range q {
		switch strings.ToLower(k) {
		case "host", "hostaddr", "service", "servicefile", "sslnegotiation":
			return invalid
		}
	}
	return nil
}

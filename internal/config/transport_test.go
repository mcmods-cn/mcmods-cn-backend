package config

import "testing"

func TestF03EffectiveProductionTransports(t *testing.T) {
	c := Config{Env: "production"}
	for _, dsn := range []string{"postgres://db/app", "postgres://db/app?sslmode=disable", "postgres://db/app?sslmode=verify-full&sslmode=disable", "postgres://db/app?sslmode=verify-full&host=other"} {
		c.DB.URL = dsn
		if c.ValidateDatabaseTransport() == nil {
			t.Fatal("unsafe DSN")
		}
	}
	c.DB.URL = "postgres://db/app?sslmode=verify-full"
	if c.ValidateDatabaseTransport() != nil || c.ValidateNATSTransport(NATSConfig{Enabled: true, URL: "tls://data:4222,nats://other:4222"}) == nil {
		t.Fatal("transport validation")
	}
	for _, port := range []int{25, 465, 587} {
		for _, secure := range []bool{true, false} {
			if (SMTPConfig{Enabled: true, Port: port, UseTLS: secure}).SecureTransport() != (secure && port != 25) {
				t.Fatal(port, secure)
			}
		}
	}
}

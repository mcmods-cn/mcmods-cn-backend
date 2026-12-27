//go:build ignore

// Build explicitly with go build -o <temporary-path> ./tools/testing/oauth_browser.go.
// The Playwright live suite supplies a disposable database and a loopback OAuth
// provider. Nothing in the normal API binary can override provider destinations.
package main

import (
	"errors"
	"net/http"
	"net/netip"
	"os"

	"mcmods-cn-backend/internal/app"
	"mcmods-cn-backend/internal/config"
)

func main() {
	if os.Getenv("MCMODS_RUN_DB_INTEGRATION") != "1" || os.Getenv("FRONTEND_ORIGIN") != "https://www.example.test" ||
		os.Getenv("DB_SCHEMA_MODE") != "verify" || os.Getenv("APP_ENV") != "test" {
		panic("isolated browser test environment required")
	}
	os.Exit(config.RunIntegrationTests(browserServer{}))
}

type browserServer struct{}

func (browserServer) Run() int {
	for _, name := range []string{"APP_ADDR", "MCMODS_LIVE_PROVIDER"} {
		addr, err := netip.ParseAddrPort(os.Getenv(name))
		if err != nil || addr.Addr().String() != "127.0.0.1" || addr.Port() == 0 {
			panic("explicit IPv4 loopback listeners required")
		}
	}
	transport := &http.Transport{}
	transport.RegisterProtocol("https", &providerTransport{address: os.Getenv("MCMODS_LIVE_PROVIDER")})
	http.DefaultTransport = transport
	app.Run()
	return 0
}

type providerTransport struct {
	address string
	local   http.Transport
}

func (p *providerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	switch r.Method + " " + r.URL.String() {
	case "POST https://github.com/login/oauth/access_token", "GET https://api.github.com/user":
		local := r.Clone(r.Context())
		local.URL.Scheme, local.URL.Host, local.Host = "http", p.address, p.address
		return p.local.RoundTrip(local)
	default:
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, errors.New("unexpected HTTPS request in isolated OAuth browser test")
	}
}

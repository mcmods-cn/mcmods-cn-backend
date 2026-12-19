package httpapi

import (
	"net"
	"net/http"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

type clientLocation struct {
	IP          string `json:"ip"`
	CountryCode string `json:"countryCode"`
	City        string `json:"city"`
}

func (s *Server) visitorLocation(w http.ResponseWriter, r *http.Request) {
	location := s.requestClientLocation(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"ip":              location.IP,
		"countryCode":     location.CountryCode,
		"city":            location.City,
		"isMainlandChina": location.CountryCode == "CN",
	})
}

func (s *Server) requestClientLocation(r *http.Request) clientLocation {
	peer := normalizeIPAddress(remoteIP(r.RemoteAddr))
	if !networkContainsIP(s.trustedProxies, peer) {
		return clientLocation{IP: peer}
	}
	return requestClientLocationFromProxy(r, peer, s.trustedProxies)
}

func requestClientLocationFromProxy(r *http.Request, fallbackIP string, trustedProxies []*net.IPNet) clientLocation {
	// Multiple XFF lines are one ordered chain. Never let a vendor header
	// override the chain reconstructed by the ingress.
	ip := fallbackIP
	if values := r.Header.Values("X-Forwarded-For"); len(values) > 0 {
		ip = clientIPFromForwardedChain(fallbackIP, strings.Join(values, ","), trustedProxies)
	} else {
		ip = firstHeaderValue(r, "Ali-Real-Client-Ip", "Ali-Cdn-Real-Ip", "True-Client-IP")
	}
	ip = normalizeIPAddress(ip)
	if ip == "" {
		ip = normalizeIPAddress(fallbackIP)
	}

	countryCode := strings.ToUpper(firstHeaderValue(r, "Ali-Ip-Country", "IP-Country-Code", "CF-IPCountry"))
	if len(countryCode) > 8 || !validLocationText(countryCode) {
		countryCode = ""
	}

	return clientLocation{
		IP:          ip,
		CountryCode: countryCode,
		City:        decodeLocationHeader(firstHeaderValue(r, "Ali-Ip-City", "IP-City")),
	}
}

func parseTrustedProxyNetworks(values []string) []*net.IPNet {
	result := make([]*net.IPNet, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if ip := net.ParseIP(value); ip != nil {
			bits := 128
			if ip.To4() != nil {
				bits = 32
			}
			result = append(result, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
			continue
		}
		if _, network, err := net.ParseCIDR(value); err == nil {
			result = append(result, network)
		}
	}
	return result
}

func networkContainsIP(networks []*net.IPNet, value string) bool {
	ip := net.ParseIP(value)
	if ip == nil {
		return false
	}
	for _, network := range networks {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

func firstHeaderValue(r *http.Request, names ...string) string {
	for _, name := range names {
		if value := strings.TrimSpace(r.Header.Get(name)); value != "" {
			return value
		}
	}
	return ""
}

func clientIPFromForwardedChain(fallbackIP, forwarded string, trustedProxies []*net.IPNet) string {
	peerIP := normalizeIPAddress(fallbackIP)
	forwarded = strings.TrimSpace(forwarded)
	if forwarded == "" {
		return peerIP
	}
	lastTrustedIP := peerIP
	parts := strings.Split(forwarded, ",")
	for index := len(parts) - 1; index >= 0; index-- {
		candidate := normalizeIPAddress(parts[index])
		if candidate == "" {
			return peerIP
		}
		if !networkContainsIP(trustedProxies, candidate) {
			return candidate
		}
		lastTrustedIP = candidate
	}
	return lastTrustedIP
}

func remoteIP(address string) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(address))
	if err == nil {
		return host
	}
	return strings.TrimSpace(address)
}

func normalizeIPAddress(value string) string {
	ip := net.ParseIP(strings.TrimSpace(value))
	if ip == nil {
		return ""
	}
	return ip.String()
}

func decodeLocationHeader(value string) string {
	value = strings.TrimSpace(value)
	if decoded, err := url.QueryUnescape(value); err == nil {
		value = decoded
	}
	if !validLocationText(value) {
		return ""
	}
	return truncateValidUTF8(value, 128)
}

func validLocationText(value string) bool {
	return utf8.ValidString(value) && strings.IndexFunc(value, unicode.IsControl) < 0
}

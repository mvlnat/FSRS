package middleware

import (
	"net"
	"net/http"
	"strings"
)

func clientIPFromRequest(r *http.Request, trustProxy bool) string {
	remoteIP, fallback := remoteIPFromRequest(r)
	if trustProxy && isTrustedProxyRemoteIP(remoteIP) {
		if realIP := strings.TrimSpace(r.Header.Get("X-Real-IP")); realIP != "" {
			if parsedIP := net.ParseIP(realIP); parsedIP != nil {
				return parsedIP.String()
			}
		}
	}

	return fallback
}

func remoteIPFromRequest(r *http.Request) (net.IP, string) {
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		remoteAddr := strings.TrimSpace(r.RemoteAddr)
		if parsedIP := net.ParseIP(remoteAddr); parsedIP != nil {
			return parsedIP, parsedIP.String()
		}
		return nil, r.RemoteAddr
	}

	if parsedIP := net.ParseIP(ip); parsedIP != nil {
		return parsedIP, parsedIP.String()
	}

	return nil, ip
}

func isTrustedProxyRemoteIP(ip net.IP) bool {
	if ip == nil {
		return false
	}

	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
}

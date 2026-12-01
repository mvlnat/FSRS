package middleware

import (
	"net"
	"net/http"
	"strings"
)

func clientIPFromRequest(r *http.Request, trustProxy bool) string {
	if trustProxy {
		firstForwarded, _, _ := strings.Cut(r.Header.Get("X-Forwarded-For"), ",")
		for _, value := range []string{r.Header.Get("X-Real-IP"), firstForwarded} {
			if ip := net.ParseIP(strings.TrimSpace(value)); ip != nil {
				return ip.String()
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = strings.TrimSpace(r.RemoteAddr)
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.String()
	}
	return host
}

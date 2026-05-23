package main

import (
	"net/http"
	"testing"
)

func TestParseAllowedOrigins_NormalizesAndDeduplicates(t *testing.T) {
	origins, err := parseAllowedOrigins(" https://FSRS.ZIYANG.LI:443/ , http://localhost:5173,https://fsrs.ziyang.li ")
	if err != nil {
		t.Fatalf("parseAllowedOrigins: %v", err)
	}

	if len(origins) != 2 {
		t.Fatalf("got %d origins, want 2", len(origins))
	}
	if origins[0] != "https://fsrs.ziyang.li" {
		t.Fatalf("origin[0] = %q, want %q", origins[0], "https://fsrs.ziyang.li")
	}
	if origins[1] != "http://localhost:5173" {
		t.Fatalf("origin[1] = %q, want %q", origins[1], "http://localhost:5173")
	}
}

func TestNormalizeOrigin(t *testing.T) {
	tests := []struct {
		name   string
		origin string
		want   string
	}{
		{
			name:   "drops default HTTPS port",
			origin: "https://FSRS.ZIYANG.LI:443/",
			want:   "https://fsrs.ziyang.li",
		},
		{
			name:   "drops default HTTP port",
			origin: "http://LOCALHOST:80",
			want:   "http://localhost",
		},
		{
			name:   "keeps non-default port",
			origin: "http://localhost:5173",
			want:   "http://localhost:5173",
		},
		{
			name:   "keeps IPv6 brackets",
			origin: "http://[::1]:5173",
			want:   "http://[::1]:5173",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := normalizeOrigin(tt.origin)
			if err != nil {
				t.Fatalf("normalizeOrigin: %v", err)
			}
			if got != tt.want {
				t.Fatalf("origin = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestParseAllowedOrigins_RejectsWildcardOrigins(t *testing.T) {
	if _, err := parseAllowedOrigins("https://*.example.com"); err == nil {
		t.Fatal("expected wildcard origin to be rejected")
	}
}

func TestParseAllowedOrigins_RejectsOriginsWithPaths(t *testing.T) {
	if _, err := parseAllowedOrigins("https://fsrs.ziyang.li/app"); err == nil {
		t.Fatal("expected origin with path to be rejected")
	}
}

func TestParseAllowedOrigins_RejectsInvalidPorts(t *testing.T) {
	if _, err := parseAllowedOrigins("https://fsrs.ziyang.li:abc"); err == nil {
		t.Fatal("expected origin with invalid port to be rejected")
	}
}

func TestGetWebAuthnRPID(t *testing.T) {
	t.Run("derives hostname from app base URL", func(t *testing.T) {
		t.Setenv("WEBAUTHN_RP_ID", "")

		got, err := getWebAuthnRPID("https://FSRS.ZIYANG.LI:443")
		if err != nil {
			t.Fatalf("getWebAuthnRPID: %v", err)
		}
		if got != "fsrs.ziyang.li" {
			t.Fatalf("RPID = %q, want %q", got, "fsrs.ziyang.li")
		}
	})

	t.Run("derives localhost from development app base URL", func(t *testing.T) {
		t.Setenv("WEBAUTHN_RP_ID", "")

		got, err := getWebAuthnRPID("http://localhost:5173")
		if err != nil {
			t.Fatalf("getWebAuthnRPID: %v", err)
		}
		if got != "localhost" {
			t.Fatalf("RPID = %q, want %q", got, "localhost")
		}
	})

	t.Run("derives IP address from local app base URL", func(t *testing.T) {
		t.Setenv("WEBAUTHN_RP_ID", "")

		got, err := getWebAuthnRPID("http://127.0.0.1:5173")
		if err != nil {
			t.Fatalf("getWebAuthnRPID: %v", err)
		}
		if got != "127.0.0.1" {
			t.Fatalf("RPID = %q, want %q", got, "127.0.0.1")
		}
	})

	t.Run("derives IPv6 address from local app base URL", func(t *testing.T) {
		t.Setenv("WEBAUTHN_RP_ID", "")

		got, err := getWebAuthnRPID("http://[::1]:5173")
		if err != nil {
			t.Fatalf("getWebAuthnRPID: %v", err)
		}
		if got != "::1" {
			t.Fatalf("RPID = %q, want %q", got, "::1")
		}
	})

	t.Run("uses exact IP address override", func(t *testing.T) {
		t.Setenv("WEBAUTHN_RP_ID", "127.0.0.1")

		got, err := getWebAuthnRPID("http://127.0.0.1:5173")
		if err != nil {
			t.Fatalf("getWebAuthnRPID: %v", err)
		}
		if got != "127.0.0.1" {
			t.Fatalf("RPID = %q, want %q", got, "127.0.0.1")
		}
	})

	t.Run("uses exact IPv6 address override", func(t *testing.T) {
		t.Setenv("WEBAUTHN_RP_ID", "::1")

		got, err := getWebAuthnRPID("http://[::1]:5173")
		if err != nil {
			t.Fatalf("getWebAuthnRPID: %v", err)
		}
		if got != "::1" {
			t.Fatalf("RPID = %q, want %q", got, "::1")
		}
	})

	t.Run("rejects IP suffix override", func(t *testing.T) {
		t.Setenv("WEBAUTHN_RP_ID", "0.0.1")

		if _, err := getWebAuthnRPID("http://127.0.0.1:5173"); err == nil {
			t.Fatal("expected IP suffix RP ID override to be rejected")
		}
	})

	t.Run("rejects IP override for DNS host", func(t *testing.T) {
		t.Setenv("WEBAUTHN_RP_ID", "127.0.0.1")

		if _, err := getWebAuthnRPID("https://app.127.0.0.1"); err == nil {
			t.Fatal("expected IP RP ID override for DNS host to be rejected")
		}
	})

	t.Run("rejects IPv6 override for DNS host", func(t *testing.T) {
		t.Setenv("WEBAUTHN_RP_ID", "::1")

		if _, err := getWebAuthnRPID("https://example.com"); err == nil {
			t.Fatal("expected IPv6 RP ID override for DNS host to be rejected")
		}
	})

	t.Run("uses parent domain override", func(t *testing.T) {
		t.Setenv("WEBAUTHN_RP_ID", "ZIYANG.LI")

		got, err := getWebAuthnRPID("https://fsrs.ziyang.li")
		if err != nil {
			t.Fatalf("getWebAuthnRPID: %v", err)
		}
		if got != "ziyang.li" {
			t.Fatalf("RPID = %q, want %q", got, "ziyang.li")
		}
	})

	t.Run("rejects URL override", func(t *testing.T) {
		t.Setenv("WEBAUTHN_RP_ID", "https://fsrs.ziyang.li")

		if _, err := getWebAuthnRPID("https://fsrs.ziyang.li"); err == nil {
			t.Fatal("expected URL RP ID override to be rejected")
		}
	})

	t.Run("rejects override with port", func(t *testing.T) {
		t.Setenv("WEBAUTHN_RP_ID", "fsrs.ziyang.li:443")

		if _, err := getWebAuthnRPID("https://fsrs.ziyang.li"); err == nil {
			t.Fatal("expected RP ID override with port to be rejected")
		}
	})

	t.Run("rejects unrelated override", func(t *testing.T) {
		t.Setenv("WEBAUTHN_RP_ID", "example.com")

		if _, err := getWebAuthnRPID("https://fsrs.ziyang.li"); err == nil {
			t.Fatal("expected unrelated RP ID override to be rejected")
		}
	})

	t.Run("rejects single-label public suffix override", func(t *testing.T) {
		t.Setenv("WEBAUTHN_RP_ID", "li")

		if _, err := getWebAuthnRPID("https://fsrs.ziyang.li"); err == nil {
			t.Fatal("expected single-label RP ID override to be rejected")
		}
	})

	t.Run("rejects multi-label public suffix override", func(t *testing.T) {
		t.Setenv("WEBAUTHN_RP_ID", "co.uk")

		if _, err := getWebAuthnRPID("https://fsrs.co.uk"); err == nil {
			t.Fatal("expected public suffix RP ID override to be rejected")
		}
	})
}

func TestValidateJWTSecret(t *testing.T) {
	tests := []struct {
		name        string
		environment string
		jwtSecret   string
		wantErr     bool
	}{
		{
			name:        "development allows short secrets",
			environment: "development",
			jwtSecret:   "short",
		},
		{
			name:        "production rejects development default",
			environment: "production",
			jwtSecret:   defaultDevelopmentJWTSecret,
			wantErr:     true,
		},
		{
			name:        "production rejects short secret",
			environment: "production",
			jwtSecret:   "too-short",
			wantErr:     true,
		},
		{
			name:        "production rejects change placeholder",
			environment: "production",
			jwtSecret:   "CHANGE_THIS_TO_RANDOM_32_CHAR_STRING",
			wantErr:     true,
		},
		{
			name:        "production rejects replacement placeholder",
			environment: "production",
			jwtSecret:   "replace-with-a-random-32-byte-production-secret",
			wantErr:     true,
		},
		{
			name:        "production accepts strong secret",
			environment: "production",
			jwtSecret:   "0123456789abcdef0123456789abcdef",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateJWTSecret(tt.environment, tt.jwtSecret)
			if tt.wantErr && err == nil {
				t.Fatal("expected error, got nil")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("expected no error, got %v", err)
			}
		})
	}
}

func TestNewHTTPServerSetsDefensiveTimeouts(t *testing.T) {
	server := newHTTPServer(":8080", http.NewServeMux())

	if server.ReadHeaderTimeout != readHeaderTimeout {
		t.Fatalf("ReadHeaderTimeout = %s, want %s", server.ReadHeaderTimeout, readHeaderTimeout)
	}
	if server.ReadTimeout != readTimeout {
		t.Fatalf("ReadTimeout = %s, want %s", server.ReadTimeout, readTimeout)
	}
	if server.WriteTimeout != writeTimeout {
		t.Fatalf("WriteTimeout = %s, want %s", server.WriteTimeout, writeTimeout)
	}
	if server.IdleTimeout != idleTimeout {
		t.Fatalf("IdleTimeout = %s, want %s", server.IdleTimeout, idleTimeout)
	}
}

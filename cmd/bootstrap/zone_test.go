package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const (
	lookupToken = "synthetic-zone-lookup"
	zoneID      = "0123456789abcdef0123456789abcdef"
	zoneRecord  = `{"name":"example.test","id":"` + zoneID + `"}`
	zonePage    = `{"success":true,"errors":[],"result":[` + zoneRecord + `],"result_info":{"page":1,"count":1,"total_pages":1,"total_count":1}}`
)

func TestZoneFinderTrustedBase(t *testing.T) {
	for _, base := range []string{"https://api.cloudflare.com", "https://api.cloudflare.com/"} {
		if !trustedZoneBase(base, false) || trustedZoneBase(base, true) {
			t.Fatalf("incorrect trust for production base %q", base)
		}
	}
	for _, base := range []string{
		"", "http://api.cloudflare.com", "https://api.cloudflare.com.evil.test",
		"https://api.cloudflare.com@evil.test", "https://api.cloudflare.com:8080",
		"https://api.cloudflare.com/path", "https://api.cloudflare.com?query", "https://evil.test",
		"http://10.0.2.2:8080", "http://127.0.0.1:8080@evil.test", "http://127.0.0.1:8080/path",
	} {
		if trustedZoneBase(base, false) || trustedZoneBase(base, true) {
			t.Errorf("trusted unapproved base %q", base)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("a configured mock alone must never receive credentials")
	}))
	defer server.Close()
	id, err := zoneFinder(server.URL)(t.Context(), "example.test", lookupToken)
	assertZoneFallback(t, id, err)
}

func TestZoneFinderQuery(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/client/v4/zones" ||
			r.Header.Get("Authorization") != "Bearer "+lookupToken || len(r.URL.Query()) != 1 {
			t.Error("expected bearer-authenticated zone GET with only a name query")
		}
		switch r.URL.RawQuery {
		case "name=example.test":
			fmt.Fprint(w, zonePage)
		case "name=example.test%26page%3D2":
			fmt.Fprint(w, `{"success":true,"result":[]}`)
		default:
			t.Error("unexpected zone query or unescaped input")
		}
	}))
	defer server.Close()
	find := newZoneFinder(server.URL, server.Client())
	id, err := find(t.Context(), "example.test", lookupToken)
	if err != nil || id != zoneID {
		t.Fatalf("exact match failed: %v", err)
	}
	id, err = find(t.Context(), "example.test&page=2", lookupToken)
	assertZoneFallback(t, id, err)
}

func TestZoneFinderRejectsEchoedToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, zonePage)
	}))
	defer server.Close()
	id, err := newZoneFinder(server.URL, server.Client())(t.Context(), "example.test", zoneID)
	assertZoneFallback(t, id, err)
}

func TestZoneFinderFallback(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		body string
	}{
		{"unauthorized", 401, lookupToken},
		{"denied", 403, lookupToken},
		{"rate limited", 429, lookupToken},
		{"unavailable", 503, lookupToken},
		{"partial content", 206, zonePage},
		{"redirect", 307, zonePage},
		{"malformed", 200, "raw-body"},
		{"trailing data", 200, zonePage + " raw-body"},
		{"oversize", 200, zonePage + strings.Repeat(" ", 1<<20)},
		{"unsuccessful", 200, strings.Replace(zonePage, "true", "false", 1)},
		{"with errors", 200, strings.Replace(zonePage, "[]", `[{"message":"raw-body"}]`, 1)},
		{"empty", 200, strings.Replace(zonePage, zoneRecord, "", 1)},
		{"ambiguous", 200, strings.Replace(zonePage, zoneRecord, zoneRecord+","+zoneRecord, 1)},
		{"different name", 200, strings.Replace(zonePage, "example.test", "other.test", 1)},
		{"empty ID", 200, strings.Replace(zonePage, zoneID, "", 1)},
		{"unsafe ID", 200, strings.Replace(zonePage, zoneID, `raw-body\u001b`, 1)},
		{"missing metadata", 200, `{"success":true,"result":[` + zoneRecord + `]}`},
		{"second page", 200, strings.Replace(zonePage, `"page":1`, `"page":2`, 1)},
		{"inconsistent count", 200, strings.Replace(zonePage, `"count":1`, `"count":0`, 1)},
		{"more pages", 200, strings.Replace(zonePage, `"total_pages":1`, `"total_pages":2`, 1)},
		{"more results", 200, strings.Replace(zonePage, `"total_count":1`, `"total_count":2`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/client/v4/zones" {
					t.Error("followed redirect")
				}
				w.Header().Set("Location", "/raw-header")
				w.WriteHeader(tc.code)
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			id, err := newZoneFinder(server.URL, server.Client())(t.Context(), "example.test", lookupToken)
			assertZoneFallback(t, id, err)
		})
	}
}

func TestZoneFinderCancellation(t *testing.T) {
	for _, tc := range []string{"cancelled", "timed out"} {
		t.Run(tc, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc == "cancelled" {
					cancel()
				}
				<-r.Context().Done()
			}))
			defer server.Close()
			if tc == "timed out" {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, 100*time.Millisecond)
				defer stop()
			}
			id, err := newZoneFinder(server.URL, server.Client())(ctx, "example.test", lookupToken)
			assertZoneFallback(t, id, err)
			if !strings.Contains(err.Error(), tc) {
				t.Fatalf("expected lookup to report %s", tc)
			}
		})
	}
}

func assertZoneFallback(t *testing.T, id string, err error) {
	t.Helper()
	if id != "" || err == nil || !strings.Contains(err.Error(), "manual") {
		t.Fatal("expected no suggestion and manual fallback advice")
	}
	for _, unsafe := range []string{lookupToken, "Authorization", "raw-header", "raw-body", zoneID} {
		if strings.Contains(err.Error(), unsafe) {
			t.Fatal("error disclosed sensitive response or credentials")
		}
	}
}

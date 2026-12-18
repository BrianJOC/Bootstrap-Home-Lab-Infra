package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"
)

func zoneFinder(base string) func(context.Context, string, string) (string, error) {
	return newZoneFinder(base, nil)
}

// An environment override alone must never route a real credential to a mock.
// An explicitly injected client can only reach a loopback test server.
func trustedZoneBase(base string, mock bool) bool {
	if !mock {
		return strings.TrimSuffix(base, "/") == "https://api.cloudflare.com"
	}
	addr, err := netip.ParseAddrPort(strings.TrimPrefix(base, "http://"))
	return strings.HasPrefix(base, "http://") && err == nil && addr.Addr().Zone() == "" && addr.Addr().IsLoopback()
}

func newZoneFinder(base string, mock *http.Client) func(context.Context, string, string) (string, error) {
	client := http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	if mock != nil {
		client.Transport = mock.Transport
	}
	return func(ctx context.Context, name, token string) (string, error) {
		if !trustedZoneBase(base, mock != nil) {
			return "", errors.New("lookup unavailable for this endpoint. Enter the zone ID manually")
		}
		if strings.TrimSpace(name) == "" || strings.TrimSpace(token) == "" {
			return "", errors.New("provide a zone name and token or enter the ID manually")
		}
		endpoint := strings.TrimSuffix(base, "/") + "/client/v4/zones?name=" + url.QueryEscape(name)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return "", errors.New("invalid lookup request. Enter the zone ID manually")
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := client.Do(req)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return "", errors.New("lookup cancelled. Enter the zone ID manually")
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return "", errors.New("lookup timed out. Enter the zone ID manually")
			}
			return "", errors.New("lookup unavailable. Enter the zone ID manually")
		}
		defer resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return "", errors.New("zone lookup denied. Enter the zone ID manually")
		case http.StatusTooManyRequests:
			return "", errors.New("rate limited. Retry later or enter the zone ID manually")
		case http.StatusOK:
			return readZoneMatch(resp.Body, name, token)
		default:
			return "", errors.New("zone lookup failed. Enter the zone ID manually")
		}
	}
}

var zoneIDPattern = regexp.MustCompile(`^[a-fA-F0-9]{32}$`)

func readZoneMatch(body io.Reader, name, token string) (string, error) {
	var page struct {
		Success bool
		Errors  []json.RawMessage
		Result  []struct{ ID, Name string }
		Info    struct {
			Page, Count int
			TotalCount  int `json:"total_count"`
			TotalPages  int `json:"total_pages"`
		} `json:"result_info"`
	}
	const maxBytes = 1 << 20
	data, err := io.ReadAll(io.LimitReader(body, maxBytes+1))
	if err != nil || len(data) > maxBytes || json.Unmarshal(data, &page) != nil || !page.Success || len(page.Errors) != 0 {
		return "", errors.New("invalid zone response. Enter the zone ID manually")
	}
	if len(page.Result) != 1 || page.Result[0].Name != name ||
		page.Info.Page != 1 || page.Info.Count != 1 || page.Info.TotalCount != 1 || page.Info.TotalPages != 1 {
		return "", errors.New("no unique exact zone. Check the name or enter the ID manually")
	}
	id := page.Result[0].ID
	if !zoneIDPattern.MatchString(id) || id == strings.TrimSpace(token) {
		return "", errors.New("invalid zone ID. Enter the zone ID manually")
	}
	return id, nil
}

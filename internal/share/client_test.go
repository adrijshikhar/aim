package share

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestClient_ResolveBaseURL(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		override string
		expected string
	}{
		{
			name:     "plain ip without port",
			input:    "10.8.19.251",
			expected: "http://10.8.19.251:4319",
		},
		{
			name:     "ip with duplicate port danger",
			input:    "10.8.19.251:4319",
			expected: "http://10.8.19.251:4319",
		},
		{
			name:     "ip with non-default port",
			input:    "10.8.19.251:8080",
			expected: "http://10.8.19.251:8080",
		},
		{
			name:     "ipv6 address without port bracketed",
			input:    "fd7a:115c:a1e0::1",
			expected: "http://[fd7a:115c:a1e0::1]:4319",
		},
		{
			name:     "ipv6 address with port bracketed",
			input:    "[fd7a:115c:a1e0::1]:4319",
			expected: "http://[fd7a:115c:a1e0::1]:4319",
		},
		{
			name:     "hostname without port",
			input:    "Adrijs-MacBook-Pro-Personal.local",
			expected: "http://Adrijs-MacBook-Pro-Personal.local:4319",
		},
		{
			name:     "hostname with port",
			input:    "Adrijs-MacBook-Pro-Personal.local:4319",
			expected: "http://Adrijs-MacBook-Pro-Personal.local:4319",
		},
		{
			name:     "full http url with port",
			input:    "http://10.8.19.251:4319",
			expected: "http://10.8.19.251:4319",
		},
		{
			name:     "full http url with trailing slash",
			input:    "http://10.8.19.251:4319/",
			expected: "http://10.8.19.251:4319",
		},
		{
			name:     "override takes precedence",
			input:    "10.8.19.251:4319",
			override: "http://127.0.0.1:54321",
			expected: "http://127.0.0.1:54321",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := NewClient(4319, nil)
			if tc.override != "" {
				client.SetBaseURLOverride(tc.override)
			}
			got := client.resolveBaseURL(tc.input)
			if got != tc.expected {
				t.Errorf("resolveBaseURL(%q) = %q, want %q", tc.input, got, tc.expected)
			}
		})
	}
}

func TestClient_NetworkFailureModes(t *testing.T) {
	tests := []struct {
		name       string
		handler    http.HandlerFunc
		ctxTimeout time.Duration
		call       func(ctx context.Context, c *Client, target string) error
		wantErrMsg string
	}{
		{
			name: "request lease 404 not found",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "profile not found", http.StatusNotFound)
			},
			call: func(ctx context.Context, c *Client, target string) error {
				_, err := c.RequestLease(ctx, target, "missing", "claude", 2)
				return err
			},
			wantErrMsg: "404",
		},
		{
			name: "request lease 500 internal server error",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "server boom", http.StatusInternalServerError)
			},
			call: func(ctx context.Context, c *Client, target string) error {
				_, err := c.RequestLease(ctx, target, "work", "claude", 2)
				return err
			},
			wantErrMsg: "500",
		},
		{
			name: "request lease corrupt json response",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("{invalid-json-body"))
			},
			call: func(ctx context.Context, c *Client, target string) error {
				_, err := c.RequestLease(ctx, target, "work", "claude", 2)
				return err
			},
			wantErrMsg: "invalid character",
		},
		{
			name: "request lease context timeout",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				<-r.Context().Done()
			},
			ctxTimeout: 20 * time.Millisecond,
			call: func(ctx context.Context, c *Client, target string) error {
				_, err := c.RequestLease(ctx, target, "work", "claude", 2)
				return err
			},
			wantErrMsg: "context deadline exceeded",
		},
		{
			name: "poll lease 404 expired",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "request not found or expired", http.StatusNotFound)
			},
			call: func(ctx context.Context, c *Client, target string) error {
				_, err := c.PollLease(ctx, target, "req_expired")
				return err
			},
			wantErrMsg: "not found or expired",
		},
		{
			name: "poll lease corrupt json",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("<html>bad gateway</html>"))
			},
			call: func(ctx context.Context, c *Client, target string) error {
				_, err := c.PollLease(ctx, target, "req_123")
				return err
			},
			wantErrMsg: "invalid character",
		},
		{
			name: "check lease status 500 error",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "db failure", http.StatusInternalServerError)
			},
			call: func(ctx context.Context, c *Client, target string) error {
				_, err := c.CheckLeaseStatus(ctx, target, "ls_123")
				return err
			},
			wantErrMsg: "500",
		},
		{
			name: "cancel request 404 error",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "not found", http.StatusNotFound)
			},
			call: func(ctx context.Context, c *Client, target string) error {
				return c.CancelLeaseRequest(ctx, target, "req_123")
			},
			wantErrMsg: "404",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(tc.handler)
			defer ts.Close()

			client := NewClient(4319, nil)
			client.SetBaseURLOverride(ts.URL)

			ctx := context.Background()
			if tc.ctxTimeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.ctxTimeout)
				defer cancel()
			}

			err := tc.call(ctx, client, ts.URL)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErrMsg)
			}
			if !strings.Contains(err.Error(), tc.wantErrMsg) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.wantErrMsg)
			}
		})
	}
}

func TestClient_EscapesQueryParams(t *testing.T) {
	var gotRawQuery string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRawQuery = r.URL.RawQuery
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"pending"}`))
	}))
	defer ts.Close()

	c := NewClient(4319, nil)
	c.SetBaseURLOverride(ts.URL)

	if _, err := c.PollLease(context.Background(), ts.URL, "req_1&evil=2"); err != nil {
		t.Fatalf("PollLease failed: %v", err)
	}
	if !strings.Contains(gotRawQuery, "request_id=req_1%26evil%3D2") {
		t.Errorf("PollLease did not escape request_id: raw query = %q", gotRawQuery)
	}

	if _, err := c.CheckLeaseStatus(context.Background(), ts.URL, "ls_1&admin=true"); err != nil {
		t.Fatalf("CheckLeaseStatus failed: %v", err)
	}
	if !strings.Contains(gotRawQuery, "lease_id=ls_1%26admin%3Dtrue") {
		t.Errorf("CheckLeaseStatus did not escape lease_id: raw query = %q", gotRawQuery)
	}
}

func TestClient_CancelLeaseRequest_LimitsErrorBody(t *testing.T) {
	bigBody := strings.Repeat("x", 4096)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, bigBody, http.StatusBadRequest)
	}))
	defer ts.Close()

	c := NewClient(4319, nil)
	c.SetBaseURLOverride(ts.URL)

	err := c.CancelLeaseRequest(context.Background(), ts.URL, "req_big")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if len(err.Error()) > 1200 {
		t.Fatalf("expected error body to be bounded by LimitReader, got len=%d", len(err.Error()))
	}
}

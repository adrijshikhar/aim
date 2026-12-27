package share

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// A web page can point its own host name at 127.0.0.1 (DNS rebinding) and then
// talk to this server from the user's browser. The Host header gives it away.
func TestServer_LoopbackRefusesForeignHostNames(t *testing.T) {
	srv, store := newLenderNode(t, true)
	addr, _ := serveNode(t, srv, listenLoopback(t))
	send := func(method, path, host, body string) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, "http://"+addr+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		got, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, string(got)
	}
	const request = `{"requester_id":"page","profile_name":"work","agent":"claude","requested_hours":1}`

	for _, host := range []string{"evil.example", "evil.example:4319", "127.0.0.1.evil.example:4319", "localhost.evil.example", "10.8.19.251:4319"} {
		if status, body := send(http.MethodPost, "/api/share/request", host, request); status != http.StatusForbidden || strings.Contains(body, "payload") {
			t.Errorf("request as %s: status %d, body %q", host, status, body)
		}
		for _, path := range []string{"/api/share/pending", "/api/share/poll?request_id=req_1"} {
			if status, _ := send(http.MethodGet, path, host, ""); status != http.StatusForbidden {
				t.Errorf("%s as %s: status %d, want 403", path, host, status)
			}
		}
	}
	if leases := store.GetGrantedLeases(); len(leases) != 0 {
		t.Errorf("a refused request still granted a lease: %+v", leases)
	}

	for _, host := range []string{"localhost:4319", "127.0.0.1:4319", "127.0.0.1", "[::1]:4319"} {
		if status, _ := send(http.MethodGet, "/api/share/pending", host, ""); status != http.StatusOK {
			t.Errorf("pending as %s: status %d, want 200", host, status)
		}
	}
}

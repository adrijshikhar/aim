package share

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"
)

func TestDiscoveryPingPeer(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/share/ping" {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"node_id":"alice","hostname":"alices-mac","vpn_ip":"10.8.16.9","profiles":["work"]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()

	u, _ := url.Parse(ts.URL)
	port, _ := strconv.Atoi(u.Port())

	store := NewStore(t.TempDir())
	discovery := NewDiscovery(store, port)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	peer, err := discovery.PingPeerWithURL(ctx, ts.URL)
	if err != nil {
		t.Fatalf("failed to ping peer: %v", err)
	}
	if peer.ID != "alice" || len(peer.Profiles) != 1 || peer.Profiles[0] != "work" {
		t.Errorf("unexpected peer info: %+v", peer)
	}

	peers := store.GetPeers()
	if len(peers) != 1 || peers[0].ID != "alice" {
		t.Errorf("expected peer saved in store, got %+v", peers)
	}
}

func TestDiscoveryService_RefreshPeers(t *testing.T) {
	t.Run("empty peer list returns nil", func(t *testing.T) {
		store := NewStore(t.TempDir())
		defer func() { _ = store.Close() }()
		d := NewDiscovery(store, 0)
		got, err := d.RefreshPeers(context.Background())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("expected 0 peers, got %+v", got)
		}
	})

	t.Run("refreshes reachable peer via VPNIP fallback and preserves unreachable peer", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/share/ping" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"node_id":"node-ok","hostname":"ok-host","vpn_ip":"127.0.0.1","profiles":["work"]}`))
		}))
		defer ts.Close()

		u, _ := url.Parse(ts.URL)
		port, _ := strconv.Atoi(u.Port())

		store := NewStore(t.TempDir())
		defer func() { _ = store.Close() }()
		if err := store.SavePeer(PeerInfo{
			ID:       "node-ok",
			HostName: "127.0.0.1",
			VPNIP:    "127.0.0.1",
			Profiles: []string{"old"},
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.SavePeer(PeerInfo{
			ID:       "node-down",
			HostName: "nonexistent.invalid",
			VPNIP:    "127.0.0.2:1",
			Profiles: []string{"cached"},
		}); err != nil {
			t.Fatal(err)
		}

		d := NewDiscovery(store, port)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		got, err := d.RefreshPeers(ctx)
		if err != nil {
			t.Fatalf("RefreshPeers error: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("expected 2 peers, got %d (%+v)", len(got), got)
		}

		byID := make(map[string]PeerInfo, len(got))
		for _, p := range got {
			byID[p.ID] = p
		}
		if okPeer := byID["node-ok"]; len(okPeer.Profiles) != 1 || okPeer.Profiles[0] != "work" {
			t.Errorf("expected node-ok profiles updated to [work], got %+v", okPeer)
		}
		if downPeer := byID["node-down"]; len(downPeer.Profiles) != 1 || downPeer.Profiles[0] != "cached" {
			t.Errorf("expected unreachable node-down preserved, got %+v", downPeer)
		}
	})
}

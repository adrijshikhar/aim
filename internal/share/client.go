package share

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const clientTimeout = 10 * time.Second

// Client talks to the share server of a peer.
type Client struct {
	port            int
	peers           PeerSource
	baseURLOverride string
	dialContext     func(ctx context.Context, network, addr string) (net.Conn, error) // nil dials normally
}

// NewClient returns a client that identifies peers by the keys pinned in peers.
// Without a pinned key it refuses to ask another machine for credentials, so a
// nil peers is only of use for loopback.
func NewClient(port int, peers PeerSource) *Client {
	return &Client{port: port, peers: peers}
}

// SetBaseURLOverride sets an explicit base URL for testing with httptest.Server.
func (c *Client) SetBaseURLOverride(url string) {
	c.baseURLOverride = url
}

func (c *Client) resolveBaseURL(target string) string {
	if c.baseURLOverride != "" {
		return strings.TrimRight(c.baseURLOverride, "/")
	}
	if strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") {
		return strings.TrimRight(target, "/")
	}
	if host, port, err := net.SplitHostPort(target); err == nil {
		return fmt.Sprintf("http://%s", net.JoinHostPort(host, port))
	}
	port := c.port
	if port <= 0 {
		port = 4319
	}
	return fmt.Sprintf("http://%s", net.JoinHostPort(target, strconv.Itoa(port)))
}

func (c *Client) RequestLease(ctx context.Context, peerIP, profile, agent string, hours int) (*LeaseResponse, error) {
	reqBody := LeaseRequest{
		RequesterID:    localNodeName(),
		RequesterIP:    peerIP,
		ProfileName:    profile,
		Agent:          agent,
		RequestedHours: hours,
	}
	data, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}

	resp, err := c.sendPinned(ctx, peerIP, http.MethodPost, "/api/share/request", data)
	if lost, ok := errors.AsType[*unreachableError](err); ok && lost.connected {
		// The lender may have granted the lease already. Asking again would make it grant another one, so this is
		// no unreachableError, after which AskPeer would try the next address.
		return nil, fmt.Errorf("the connection to %s was lost before its answer arrived (%v), so the request may have been received; "+
			"check with your teammate before you ask again", lost.host, lost.cause)
	}
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		trimmed := strings.TrimSpace(string(body))
		if trimmed != "" {
			return nil, fmt.Errorf("peer returned %s: %s", resp.Status, trimmed)
		}
		return nil, fmt.Errorf("peer returned status %s", resp.Status)
	}

	var leaseResp LeaseResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&leaseResp); err != nil {
		return nil, err
	}
	return &leaseResp, nil
}

func (c *Client) PollLease(ctx context.Context, peerIP, requestID string) (*LeaseResponse, error) {
	resp, err := c.sendPinned(ctx, peerIP, http.MethodGet, "/api/share/poll?request_id="+url.QueryEscape(requestID), nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("request %s not found or expired", requestID)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		trimmed := strings.TrimSpace(string(body))
		if trimmed != "" {
			return nil, fmt.Errorf("peer returned %s: %s", resp.Status, trimmed)
		}
		return nil, fmt.Errorf("peer returned status %s", resp.Status)
	}

	var leaseResp LeaseResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&leaseResp); err != nil {
		return nil, err
	}
	return &leaseResp, nil
}

func (c *Client) CancelLeaseRequest(ctx context.Context, peerIP, requestID string) error {
	reqBody := map[string]string{"request_id": requestID}
	data, _ := json.Marshal(reqBody)
	// The request ID is all it takes to collect the credentials once the lender approves.
	resp, err := c.sendPinned(ctx, peerIP, http.MethodPost, "/api/share/cancel", data)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("remote host returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// ReleaseLease tells the lender that a lease was given back. borrowerID is the name it was borrowed under.
func (c *Client) ReleaseLease(ctx context.Context, peerIP, leaseID, borrowerID string) error {
	data, err := json.Marshal(map[string]string{"lease_id": leaseID, "borrower_id": cmp.Or(borrowerID, localNodeName())})
	if err != nil {
		return err
	}
	resp, err := c.sendPinned(ctx, peerIP, http.MethodPost, "/api/share/lease/release", data)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusOK:
		return nil
	case resp.StatusCode >= http.StatusInternalServerError:
		return fmt.Errorf("%w: host returned status %s", errUnavailable, resp.Status)
	default:
		return fmt.Errorf("host returned status %s", resp.Status)
	}
}

// localNodeName is how this machine introduces itself to a lender.
func localNodeName() string {
	if name, err := os.Hostname(); err == nil && name != "" {
		return name
	}
	return "local-node"
}

type LeaseStatusResponse struct {
	LeaseID string `json:"lease_id"`
	Active  bool   `json:"active"`
	Revoked bool   `json:"revoked"`
	Expired bool   `json:"expired"`
}

func (c *Client) CheckLeaseStatus(ctx context.Context, peerIP, leaseID string) (*LeaseStatusResponse, error) {
	resp, err := c.sendPinned(ctx, peerIP, http.MethodGet, "/api/share/lease/status?lease_id="+url.QueryEscape(leaseID), nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return &LeaseStatusResponse{LeaseID: leaseID, Active: false, Revoked: true, Expired: true}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: host returned status %s", errUnavailable, resp.Status)
	}

	var statusResp LeaseStatusResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&statusResp); err != nil {
		return nil, err
	}
	return &statusResp, nil
}

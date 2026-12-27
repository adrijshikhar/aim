package share

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"
)

type SharedProfileConfig struct {
	Name        string        `json:"name"`
	Agent       string        `json:"agent"`
	Agents      []string      `json:"agents,omitempty"`
	AutoApprove bool          `json:"auto_approve"`
	MaxLeaseTTL time.Duration `json:"max_lease_ttl"`
	Enabled     bool          `json:"enabled"`
}

type PeerInfo struct {
	ID             string                `json:"id"`
	HostName       string                `json:"hostname"`
	VPNIP          string                `json:"vpn_ip"`
	Port           int                   `json:"port"`
	LastSeen       time.Time             `json:"last_seen"`
	Profiles       []string              `json:"profiles"`
	SharedProfiles []SharedProfileConfig `json:"shared_profiles,omitempty"`
	PublicKey      ed25519.PublicKey     `json:"public_key,omitempty"`
	// Addresses are the names and IPs the user typed to add this peer. The fields above, apart from VPNIP, are
	// what the peer says about itself.
	Addresses []string `json:"addresses,omitempty"`
}

type peerInfoWire struct {
	ID             string                `json:"id"`
	HostName       string                `json:"hostname"`
	VPNIP          string                `json:"vpn_ip"`
	Port           int                   `json:"port"`
	LastSeen       time.Time             `json:"last_seen"`
	Profiles       []string              `json:"profiles"`
	SharedProfiles []SharedProfileConfig `json:"shared_profiles,omitempty"`
	PublicKey      string                `json:"public_key,omitempty"`
	Addresses      []string              `json:"addresses,omitempty"`
}

func (p PeerInfo) MarshalJSON() ([]byte, error) {
	var pubKeyHex string
	if len(p.PublicKey) > 0 {
		pubKeyHex = hex.EncodeToString(p.PublicKey)
	}
	return json.Marshal(peerInfoWire{
		ID:             p.ID,
		HostName:       p.HostName,
		VPNIP:          p.VPNIP,
		Port:           p.Port,
		LastSeen:       p.LastSeen,
		Profiles:       p.Profiles,
		SharedProfiles: p.SharedProfiles,
		PublicKey:      pubKeyHex,
		Addresses:      p.Addresses,
	})
}

func (p *PeerInfo) UnmarshalJSON(data []byte) error {
	type rawPeer struct {
		ID             string                `json:"id"`
		HostName       string                `json:"hostname"`
		VPNIP          string                `json:"vpn_ip"`
		Port           int                   `json:"port"`
		LastSeen       time.Time             `json:"last_seen"`
		Profiles       []string              `json:"profiles"`
		SharedProfiles []SharedProfileConfig `json:"shared_profiles,omitempty"`
		RawPubKey      any                   `json:"public_key,omitempty"`
		Addresses      []string              `json:"addresses,omitempty"`
	}
	var raw rawPeer
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	p.ID = raw.ID
	p.HostName = raw.HostName
	p.VPNIP = raw.VPNIP
	p.Port = raw.Port
	p.LastSeen = raw.LastSeen
	p.Profiles = raw.Profiles
	p.SharedProfiles = raw.SharedProfiles
	p.Addresses = raw.Addresses
	p.PublicKey = nil

	if raw.RawPubKey != nil {
		switch v := raw.RawPubKey.(type) {
		case string:
			if b, err := hex.DecodeString(v); err == nil && len(b) == ed25519.PublicKeySize {
				p.PublicKey = ed25519.PublicKey(b)
			} else if b, err := base64.StdEncoding.DecodeString(v); err == nil && len(b) == ed25519.PublicKeySize {
				p.PublicKey = ed25519.PublicKey(b)
			}
		case []any:
			if len(v) == ed25519.PublicKeySize {
				b := make([]byte, len(v))
				for i, num := range v {
					n, ok := num.(float64)
					if !ok || n != float64(byte(n)) {
						return fmt.Errorf("the public key of peer %q is damaged", raw.HostName)
					}
					b[i] = byte(n)
				}
				p.PublicKey = ed25519.PublicKey(b)
			}
		}
		// Without this, a damaged key would leave an entry that takes the next key it is offered.
		if p.PublicKey == nil && raw.RawPubKey != "" {
			return fmt.Errorf("the public key of peer %q is damaged", raw.HostName)
		}
	}
	return nil
}

type LeaseRecord struct {
	ID          string    `json:"id"`
	RequesterID string    `json:"requester_id"`
	RequesterIP string    `json:"requester_ip"`
	ProfileName string    `json:"profile_name"`
	Agent       string    `json:"agent"`
	GrantedAt   time.Time `json:"granted_at"`
	ExpiresAt   time.Time `json:"expires_at"`
	Active      bool      `json:"active"`
}

type SharePayload struct {
	Files map[string]string `json:"files"` // relative_path -> base64_content
}

type LeaseRequest struct {
	RequesterID    string `json:"requester_id"`
	RequesterIP    string `json:"requester_ip"`
	ProfileName    string `json:"profile_name"`
	Agent          string `json:"agent"`
	RequestedHours int    `json:"requested_hours"`
}

type PendingRequestInfo struct {
	RequestID string       `json:"request_id"`
	Request   LeaseRequest `json:"request"`
	CreatedAt time.Time    `json:"created_at"`
	ExpiresAt time.Time    `json:"expires_at"`
}

// RequestLifetime is how long a lease request waits for approval. The dashboard also gives a borrower that long to
// collect an approved lease before it takes the lease for returned.
const RequestLifetime = 30 * time.Minute

type ShareRequestRecord struct {
	ID             string    `json:"id"`
	Direction      string    `json:"direction"` // "incoming" or "outgoing"
	PeerID         string    `json:"peer_id"`
	PeerIP         string    `json:"peer_ip"`
	ProfileName    string    `json:"profile_name"`
	Agent          string    `json:"agent"`
	RequestedHours int       `json:"requested_hours"`
	Status         string    `json:"status"` // "pending", "approved", "denied", "cancelled", "expired"
	CreatedAt      time.Time `json:"created_at"`
	ExpiresAt      time.Time `json:"expires_at"`
	LeaseID        string    `json:"lease_id,omitempty"`
	ErrorMessage   string    `json:"error_message,omitempty"`
	// LenderKey is the key of the peer that an outgoing request went to. Only GetShareRequest returns it.
	LenderKey ed25519.PublicKey `json:"-"`
}

// Lease describes the lease that an outgoing request asks for, so that AskLender leads to the peer that got the
// request. Its name or address can belong to another machine by now.
func (r *ShareRequestRecord) Lease() *LeaseMeta {
	return &LeaseMeta{SourcePeer: r.PeerID, SourceProfile: r.ProfileName, LenderKey: r.LenderKey}
}

func (r *ShareRequestRecord) ToPendingInfo() PendingRequestInfo {
	return PendingRequestInfo{
		RequestID: r.ID,
		Request: LeaseRequest{
			RequesterID:    r.PeerID,
			RequesterIP:    r.PeerIP,
			ProfileName:    r.ProfileName,
			Agent:          r.Agent,
			RequestedHours: r.RequestedHours,
		},
		CreatedAt: r.CreatedAt,
		ExpiresAt: r.ExpiresAt,
	}
}

type LeaseResponse struct {
	Status       string        `json:"status"` // "approved", "pending", "denied"
	RequestID    string        `json:"request_id,omitempty"`
	LeaseID      string        `json:"lease_id,omitempty"`
	ProfileName  string        `json:"profile_name,omitempty"`
	Agent        string        `json:"agent,omitempty"`
	Agents       []string      `json:"agents,omitempty"`
	ExpiresAt    time.Time     `json:"expires_at,omitempty"`
	Payload      *SharePayload `json:"payload,omitempty"`
	Message      string        `json:"message,omitempty"`
	Signature    string        `json:"signature,omitempty"`
	LenderNodeID string        `json:"lender_node_id,omitempty"`
	BorrowerID   string        `json:"borrower_id,omitempty"`
}

type GrantedLease struct {
	LeaseID      string    `json:"lease_id"`
	ProfileName  string    `json:"profile_name"`
	Agent        string    `json:"agent"`
	Agents       []string  `json:"agents,omitempty"`
	BorrowerID   string    `json:"borrower_id"`
	BorrowerIP   string    `json:"borrower_ip"`
	GrantedAt    time.Time `json:"granted_at"`
	ExpiresAt    time.Time `json:"expires_at"`
	Revoked      bool      `json:"revoked"`
	AutoApproved bool      `json:"auto_approved"`
	Signature    string    `json:"signature,omitempty"`
	LenderNodeID string    `json:"lender_node_id,omitempty"`
}

type SchedulePolicy struct {
	ID        string    `json:"id"`
	Enabled   bool      `json:"enabled"`
	Scope     string    `json:"scope"`                // "global" or profile name e.g. "office"
	Mode      string    `json:"mode"`                 // "auto" or "request"
	StartTime string    `json:"start_time"`           // "HH:MM" e.g. "00:00"
	EndTime   string    `json:"end_time"`             // "HH:MM" e.g. "08:00"
	StartDate string    `json:"start_date,omitempty"` // "YYYY-MM-DD"
	EndDate   string    `json:"end_date,omitempty"`   // "YYYY-MM-DD"
	CreatedAt time.Time `json:"created_at"`
}

func (p *SchedulePolicy) IsActive(t time.Time) bool {
	if !p.Enabled {
		return false
	}

	// 1. Case: Continuous Calendar Interval (Start Date & Time through End Date & Time)
	if p.StartDate != "" && p.EndDate != "" {
		startTime := p.StartTime
		if startTime == "" {
			startTime = "00:00"
		}
		endTime := p.EndTime
		if endTime == "" {
			endTime = "23:59"
		}
		if len(startTime) == 5 {
			startTime += ":00"
		}
		if len(endTime) == 5 {
			endTime += ":00"
		}

		startStr := p.StartDate + "T" + startTime
		endStr := p.EndDate + "T" + endTime

		start, err1 := time.ParseInLocation("2006-01-02T15:04:05", startStr, t.Location())
		end, err2 := time.ParseInLocation("2006-01-02T15:04:05", endStr, t.Location())
		if err1 == nil && err2 == nil {
			return (t.Equal(start) || t.After(start)) && (t.Equal(end) || t.Before(end))
		}
		return false
	}

	// 2. Case: Recurring Daily time-of-day window (e.g. 00:00 to 08:00 or overnight 22:00 to 06:00)
	if p.StartTime != "" && p.EndTime != "" {
		var sh, sm, eh, em int
		_, errS := fmt.Sscanf(p.StartTime, "%d:%d", &sh, &sm)
		_, errE := fmt.Sscanf(p.EndTime, "%d:%d", &eh, &em)
		if errS == nil && errE == nil {
			nowMinutes := t.Hour()*60 + t.Minute()
			startMinutes := sh*60 + sm
			endMinutes := eh*60 + em

			if startMinutes <= endMinutes {
				return nowMinutes >= startMinutes && nowMinutes < endMinutes
			}
			// Overnight window, e.g. 22:00 to 06:00
			return nowMinutes >= startMinutes || nowMinutes < endMinutes
		}
	}

	return false
}

type AuditEntry struct {
	ID        string    `json:"id"`
	Timestamp time.Time `json:"timestamp"`
	Action    string    `json:"action"` // "LEASE_REQUESTED", "LEASE_GRANTED", "LEASE_DENIED", "LEASE_REVOKED", "GLOBAL_MODE"
	Actor     string    `json:"actor"`  // peer hostname or "local"
	Profile   string    `json:"profile,omitempty"`
	Agent     string    `json:"agent,omitempty"`
	Details   string    `json:"details"`
}

// Package tailscale talks only to the board's tailscaled Unix socket. The
// daemon owns node keys and networking; the Agent never imports those keys.
package tailscale

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strings"
	"time"
)

const DefaultSocket = "/run/aico-tailscale/tailscaled.sock"

type Peer struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Connection string `json:"connection"`
}

// Status deliberately omits public keys, profiles, endpoints and user records.
type Status struct {
	State    string   `json:"state"`
	Version  string   `json:"version,omitempty"`
	IPv4     string   `json:"ipv4,omitempty"`
	DNSName  string   `json:"dns_name,omitempty"`
	LoginURL string   `json:"login_url,omitempty"`
	Health   []string `json:"health,omitempty"`
	Peers    []Peer   `json:"peers"`
}

type Client struct {
	http *http.Client
	base string
}

func NewClient(socket string) *Client {
	return &Client{base: "http://local-tailscaled.sock", http: &http.Client{
		Timeout:       4 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		}},
	}}
}

func (c *Client) request(ctx context.Context, method, path string, body any, out any) error {
	var input io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		input = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+"/localapi/v0/"+path, input)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		// Daemon diagnostics can include login URLs; never reflect them to logs.
		return fmt.Errorf("tailscaled returned HTTP %d", response.StatusCode)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(out)
}

func (c *Client) Status(ctx context.Context) (Status, error) {
	var raw struct {
		Version      string
		BackendState string
		AuthURL      string
		TailscaleIPs []string
		Health       []string
		Self         *struct{ DNSName string }
		Peer         map[string]struct {
			ID        string
			HostName  string
			DNSName   string
			CurAddr   string
			Relay     string
			PeerRelay string
			Active    bool
			Online    bool
		}
	}
	if err := c.request(ctx, http.MethodGet, "status", nil, &raw); err != nil {
		return Status{}, err
	}
	if raw.BackendState == "" {
		return Status{}, errors.New("invalid tailscaled status")
	}
	status := Status{State: raw.BackendState, Version: raw.Version, Health: raw.Health, Peers: []Peer{}}
	for _, value := range raw.TailscaleIPs {
		ip, err := netip.ParseAddr(value)
		if err == nil && netip.MustParsePrefix("100.64.0.0/10").Contains(ip) {
			status.IPv4 = ip.String()
			break
		}
	}
	if raw.Self != nil {
		status.DNSName = strings.TrimSuffix(raw.Self.DNSName, ".")
	}
	if u, err := url.Parse(raw.AuthURL); err == nil && u.Scheme == "https" && u.User == nil && u.Port() == "" && (u.Hostname() == "login.tailscale.com" || u.Hostname() == "controlplane.tailscale.com") {
		status.LoginURL = u.String()
	}
	for _, p := range raw.Peer {
		if !p.Active || !p.Online || p.ID == "" {
			continue
		}
		connection := "unknown"
		switch {
		case p.CurAddr != "":
			connection = "direct"
		case p.PeerRelay != "":
			connection = "peer-relay"
		case p.Relay != "":
			connection = "relay"
		}
		name := p.HostName
		if name == "" {
			name = strings.TrimSuffix(p.DNSName, ".")
		}
		status.Peers = append(status.Peers, Peer{ID: p.ID, Name: name, Connection: connection})
	}
	sort.Slice(status.Peers, func(i, j int) bool {
		if status.Peers[i].Name == status.Peers[j].Name {
			return status.Peers[i].ID < status.Peers[j].ID
		}
		return status.Peers[i].Name < status.Peers[j].Name
	})
	if len(status.Peers) > 16 {
		status.Peers = status.Peers[:16]
	}
	return status, nil
}

// Connect leaves system DNS, LAN routes, exit-node routing and Tailscale SSH
// under the board's existing management. It never accepts a reusable auth key.
func (c *Client) Connect(ctx context.Context) error {
	// systemd starts tailscaled, which restores its selected profile itself.
	// LocalAPI start resets that backend and can briefly report NoState even
	// for a valid saved login. Resume through preferences instead.
	prefs := map[string]any{
		"WantRunning": true, "WantRunningSet": true,
		"CorpDNS": false, "CorpDNSSet": true,
		"RouteAll": false, "RouteAllSet": true,
		"RunSSH": false, "RunSSHSet": true,
		"AdvertiseRoutes": []string{}, "AdvertiseRoutesSet": true,
		"ExitNodeID": "", "ExitNodeIDSet": true,
		"ExitNodeIP": "", "ExitNodeIPSet": true,
		"NetfilterMode": 0, "NetfilterModeSet": true,
	}
	if err := c.request(ctx, http.MethodPatch, "prefs", prefs, nil); err != nil {
		return err
	}
	settleCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		status, err := c.Status(settleCtx)
		if err != nil {
			if settleCtx.Err() != nil && ctx.Err() == nil {
				return nil // The UI can keep observing a slow profile restore.
			}
			return err
		}
		switch status.State {
		case "NeedsLogin":
			if status.LoginURL != "" {
				return nil // Reuse an authorization already in progress.
			}
			return c.request(ctx, http.MethodPost, "login-interactive", nil, nil)
		case "NoState":
			// NoState means initialization is still in progress, not logout.
			select {
			case <-settleCtx.Done():
				return ctx.Err()
			case <-ticker.C:
			}
		default:
			return nil
		}
	}
}

func (c *Client) Logout(ctx context.Context) error {
	return c.request(ctx, http.MethodPost, "logout", nil, nil)
}

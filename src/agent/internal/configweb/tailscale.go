package configweb

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"time"

	"aico-agent/internal/tailscale"
)

type tailscaleClient interface {
	Status(context.Context) (tailscale.Status, error)
	Connect(context.Context) error
	Logout(context.Context) error
}

type tailscaleStatus struct {
	tailscale.Status
	Installed   bool   `json:"installed"`
	Supported   bool   `json:"supported"`
	Enabled     bool   `json:"enabled"`
	CanConnect  bool   `json:"can_connect"`
	AgentURL    string `json:"agent_url,omitempty"`
	SettingsURL string `json:"settings_url,omitempty"`
}

func (s *Server) tailscaleStatus(ctx context.Context) tailscaleStatus {
	status := tailscaleStatus{Status: tailscale.Status{State: "NotInstalled", Peers: []tailscale.Peer{}}}
	binary, err := os.Stat(s.options.TailscaleBinaryPath)
	status.Installed = err == nil && binary.Mode().IsRegular() && binary.Mode().Perm()&0111 != 0
	if !status.Installed {
		return status
	}
	tun, err := os.Stat(s.options.TailscaleTUNPath)
	status.Supported = err == nil && tun.Mode()&os.ModeCharDevice != 0
	if !status.Supported {
		status.State = "NeedsFirmwareUpdate"
		return status
	}
	_, err = os.Stat(s.options.TailscaleEnabledPath)
	status.Enabled = err == nil
	status.CanConnect = s.lanAccess.Enabled() && s.lanAccess.PasswordSet()
	current, err := s.tailscaleClient.Status(ctx)
	if err != nil {
		status.State = "Stopped"
		if status.Enabled {
			status.State = "Unavailable"
		}
		return status
	}
	status.Status = current
	if current.State == "Running" && current.IPv4 != "" {
		status.AgentURL = "http://" + current.IPv4 + ":8080/"
		host := current.IPv4
		if s.options.Port > 0 && s.options.Port != 80 {
			host = net.JoinHostPort(host, strconv.Itoa(s.options.Port))
		}
		status.SettingsURL = "http://" + host + "/"
	}
	return status
}

func (s *Server) controlTailscale(ctx context.Context, action string) error {
	runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err := exec.CommandContext(runCtx, s.options.TailscaleControlScript, action).Run()
	if err == nil || action != "start" {
		return err
	}
	// CommandContext can kill the helper before its own failure handler runs.
	// Disable autostart here as well, then cancel any pending systemd start
	// using a separate deadline even if the original request timed out.
	markerErr := os.Remove(s.options.TailscaleEnabledPath)
	if os.IsNotExist(markerErr) {
		markerErr = nil
	}
	cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancelCleanup()
	stopErr := exec.CommandContext(cleanupCtx, s.options.TailscaleControlScript, "stop").Run()
	return errors.Join(err, markerErr, stopErr)
}

func (s *Server) handleTailscale(w http.ResponseWriter, r *http.Request, endpoint apiEndpoint) {
	w.Header().Set("Cache-Control", "no-store")
	if s.options.LocalAgent || s.options.ContainerAgent {
		writeJSONError(w, http.StatusNotFound, "Tailscale integration is available on boards only")
		return
	}
	if !s.securityManager(r) {
		writeJSONError(w, http.StatusForbidden, "connect over USB or sign in to manage remote access")
		return
	}
	if endpoint == apiTailscaleStatus {
		writeJSON(w, http.StatusOK, s.tailscaleStatus(r.Context()))
		return
	}
	if !sameOrigin(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request rejected")
		return
	}
	// Serialize enrollment against disabling LAN access or clearing its password.
	if !s.lanAccessMu.TryLock() {
		writeJSONError(w, http.StatusConflict, "remote access is changing; try again")
		return
	}
	defer s.lanAccessMu.Unlock()
	// A remote disconnect can tear down its own HTTP connection. Finish the
	// requested state transition independently of that connection's lifetime.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 25*time.Second)
	defer cancel()
	if endpoint == apiTailscaleDisconnect {
		if err := s.controlTailscale(ctx, "stop"); err != nil {
			writeJSONError(w, 503, "could not stop Tailscale")
			return
		}
		writeJSON(w, http.StatusOK, s.tailscaleStatus(ctx))
		return
	}
	status := s.tailscaleStatus(ctx)
	if !status.Installed || !status.Supported {
		writeJSONError(w, 503, "Tailscale and TUN support require a device firmware update")
		return
	}
	if endpoint == apiTailscaleConnect && !status.CanConnect {
		writeJSONError(w, http.StatusConflict, "enable LAN access and set a device password before connecting")
		return
	}
	if err := s.controlTailscale(ctx, "start"); err != nil {
		writeJSONError(w, 503, "could not start Tailscale")
		return
	}
	var err error
	if endpoint == apiTailscaleLogout {
		err = s.tailscaleClient.Logout(ctx)
		err = errors.Join(err, s.controlTailscale(ctx, "stop"))
	} else {
		err = s.tailscaleClient.Connect(ctx)
	}
	if err != nil {
		writeJSONError(w, 503, "Tailscale request failed; check the device connection and try again")
		return
	}
	writeJSON(w, http.StatusOK, s.tailscaleStatus(ctx))
}

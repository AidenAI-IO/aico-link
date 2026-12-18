package configweb

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"aico-agent/internal/lanaccess"
	"aico-agent/internal/netproxy"
	"aico-agent/internal/tailscale"
	"aico-agent/internal/usbuplink"
	"aico-agent/internal/wifiproxy"
)

const (
	defaultAgentConfigPath           = "/userdata/agent/agent.toml"
	defaultWiFiConfigPath            = "/userdata/wpa_supplicant.conf"
	defaultWiFiConfigEnvironmentPath = "/run/aico/wpa_supplicant-config.env"
	defaultWiFiRegionStatePath       = "/userdata/system/wifi-region.json"
	defaultSystemEnvPath             = "/userdata/system/env"
	defaultWebRoot                   = "/usr/share/aico/config-web"
	defaultMaintenanceLockPath       = "/run/aico/backup.lock"
	defaultBackupJobStateDir         = "/run/aico/backup/jobs"
	defaultUSBAddress                = "192.168.42.1"
	defaultUSBSubnet                 = "192.168.42.0/24"
)

// Options contains the filesystem and process integration points used by the
// configuration portal. Paths are flags so host tests can run without device
// files, while production keeps the established locations.
type Options struct {
	LocalAgent                bool
	ContainerAgent            bool
	BindAddress               string
	Port                      int
	AgentConfigPath           string
	WiFiConfigPath            string
	WiFiConfigEnvironmentPath string
	WiFiInterface             string
	WiFiBackend               string
	WiFiRegionStatePath       string
	WiFiRegionAutoApplyBeacon bool
	OTAStatePath              string
	CmdlinePath               string
	SystemEnvPath             string
	WiFiProxyConfigPath       string
	USBInternetSocketPath     string
	LocalProxyAddress         string
	LocalProxyEnvironmentPath string
	StorageStatePath          string
	WebRoot                   string
	BackupUserdataRoot        string
	BackupSDRoot              string
	MaintenanceLockPath       string
	BackupJobStateDir         string
	USBAddress                string
	USBSubnet                 string
	USBInterface              string
	HardwareIDPath            string
	SystemctlBinary           string
	RootHomeMountPoint        string
	RootHomeScript            string
	BluetoothStateMountPoint  string
	BluetoothStateScript      string
	OTAConfigPath             string

	// LAN access: LANGuard applies the LAN access switch and the device password.
	// The switch and device password are shared with the Agent; LANAccessSync
	// applies them to SSH and the aico login; USBTerminalPort fronts the
	// loopback-bound ttyd on the USB link only (0 disables it).
	LANGuard           bool
	LANAccessPath      string
	DevicePasswordPath string
	SessionSecretPath  string
	LANAccessSync      string
	USBTerminalPort    int
	TerminalTarget     string

	// Tailscale remains a separate, opt-in system service with its own keys.
	TailscaleSocketPath    string
	TailscaleControlScript string
	TailscaleBinaryPath    string
	TailscaleTUNPath       string
	TailscaleEnabledPath   string

	// HTTPSPort also serves the portal over HTTPS (0 disables it), with
	// certificates from the board's local authority in TLSDir, which the
	// Agent shares.
	HTTPSPort int
	TLSDir    string

	AgentBinary            string
	AgentInitScript        string
	FrameServiceInitScript string
	WiFiProxyInitScript    string
	AgentHTTPBaseURL       string
	OTABinary              string
	HybridUpdateService    string
	HybridUpdateMarkerPath string
	BootIDPath             string
	EnvRunBinary           string
	OTAUpdateLockPath      string
	OTAUpdateLogPath       string
	OTAHealthLogPath       string
	DmesgBinary            string

	BusinessPackageQueryBinary string
}

func DefaultOptions() Options {
	agentBinary := strings.TrimSpace(os.Getenv("AICO_AGENT_BIN"))
	if agentBinary == "" {
		if executable, err := os.Executable(); err == nil {
			agentBinary = executable
		} else {
			agentBinary = "/usr/lib/aico/agent"
		}
	}
	return Options{
		BindAddress:               "0.0.0.0",
		Port:                      80,
		AgentConfigPath:           defaultAgentConfigPath,
		WiFiRegionStatePath:       defaultWiFiRegionStatePath,
		WiFiConfigPath:            defaultWiFiConfigPath,
		WiFiConfigEnvironmentPath: defaultWiFiConfigEnvironmentPath,
		WiFiInterface:             "wlan0",
		WiFiBackend:               "legacy",
		OTAStatePath:              "/userdata/ota/state.json",
		CmdlinePath:               "/proc/cmdline",
		SystemEnvPath:             defaultSystemEnvPath,
		WiFiProxyConfigPath:       wifiproxy.DefaultConfigPath,
		USBInternetSocketPath:     usbuplink.DefaultSocketPath,
		LocalProxyAddress:         wifiproxy.DefaultListenAddress,
		LocalProxyEnvironmentPath: envOrDefault("AICO_WIFI_PROXY_ENVIRONMENT", wifiproxy.DefaultEnvironmentPath),
		StorageStatePath:          "/run/aico/storage.state",
		WebRoot:                   defaultWebRoot,
		BackupUserdataRoot:        "/userdata",
		BackupSDRoot:              "/mnt/sdcard",
		MaintenanceLockPath:       defaultMaintenanceLockPath,
		BackupJobStateDir:         defaultBackupJobStateDir,
		USBAddress:                defaultUSBAddress,
		USBSubnet:                 defaultUSBSubnet,
		USBInterface:              "usb0",
		HardwareIDPath:            envOrDefault("AICO_HARDWARE_ID_PATH", "/sys/firmware/devicetree/base/serial-number"),
		SystemctlBinary:           envOrDefault("AICO_SYSTEMCTL_BIN", "systemctl"),
		RootHomeMountPoint:        "/root",
		RootHomeScript:            envOrDefault("AICO_ROOT_HOME_SCRIPT", "/usr/lib/aico/aico-root-home"),
		BluetoothStateMountPoint:  "/var/lib/bluetooth",
		BluetoothStateScript:      envOrDefault("AICO_BLUETOOTH_STATE_SCRIPT", "/usr/lib/aico/aico-bluetooth-state"),
		OTAConfigPath:             envOrDefault("AICO_OTA_CONFIG", "/userdata/debian/ota/config.json"),
		AgentBinary:               agentBinary,
		LANAccessPath:             lanaccess.DefaultEnabledPath,
		DevicePasswordPath:        lanaccess.DefaultPasswordPath,
		SessionSecretPath:         lanaccess.DefaultSecretPath,
		LANAccessSync:             envOrDefault("AICO_LAN_ACCESS_SYNC", "/usr/lib/aico/aico-lan-access-sync"),
		TerminalTarget:            "http://127.0.0.1:3000",
		TailscaleSocketPath:       tailscale.DefaultSocket,
		TailscaleControlScript:    "/usr/lib/aico/aico-tailscale-control",
		TailscaleBinaryPath:       "/usr/lib/aico/tailscaled",
		TailscaleTUNPath:          "/dev/net/tun",
		TailscaleEnabledPath:      "/userdata/system/tailscale/enabled",
		AgentInitScript:           envOrDefault("AICO_AGENT_INIT_SCRIPT", "/usr/lib/aico/aico-agent-control"),
		FrameServiceInitScript:    envOrDefault("AICO_FRAME_SERVICE_INIT_SCRIPT", "/usr/lib/aico/aico-frame-control"),
		WiFiProxyInitScript:       envOrDefault("AICO_WIFI_PROXY_INIT_SCRIPT", "/usr/lib/aico/aico-wifi-proxy-control"),
		// Leave the Agent HTTP target empty by default so the portal follows the
		// address reported by the agent control helper. AICO_AGENT_HTTP_BASE_URL
		// remains an explicit override for development and tests.
		AgentHTTPBaseURL:       strings.TrimSpace(os.Getenv("AICO_AGENT_HTTP_BASE_URL")),
		OTABinary:              envOrDefault("AICO_OTA_BIN", "/usr/lib/aico/ota"),
		HybridUpdateService:    envOrDefault("AICO_HYBRID_UPDATE_SERVICE", "aico-hybrid-update.service"),
		HybridUpdateMarkerPath: envOrDefault("AICO_HYBRID_UPDATE_MARKER", "/userdata/ota/hybrid-update.pending"),
		BootIDPath:             envOrDefault("AICO_BOOT_ID_PATH", "/proc/sys/kernel/random/boot_id"),
		EnvRunBinary:           envOrDefault("AICO_ENV_RUN_BIN", "/usr/lib/aico/aico-managed-env-run"),
		OTAUpdateLockPath:      envOrDefault("AICO_CONFIG_WEB_OTA_UPDATE_LOCK", "/tmp/config_web_ota_update.lock"),
		OTAUpdateLogPath:       envOrDefault("AICO_CONFIG_WEB_OTA_UPDATE_LOG", "/userdata/ota/config_web_ota_update.log"),
		OTAHealthLogPath:       envOrDefault("AICO_CONFIG_WEB_OTA_HEALTH_LOG", "/var/log/ota/ota.log"),
		DmesgBinary:            envOrDefault("AICO_CONFIG_WEB_DMESG_BIN", "dmesg"),

		BusinessPackageQueryBinary: envOrDefault("AICO_DPKG_QUERY_BIN", "dpkg-query"),
	}
}

func envOrDefault(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}

func (o Options) Addr() string {
	return net.JoinHostPort(o.BindAddress, strconv.Itoa(o.Port))
}

func (o Options) Validate() error {
	if o.LocalAgent || o.ContainerAgent {
		return validateLocalAgentOptions(o)
	}
	switch o.BindAddress {
	case "0.0.0.0", "127.0.0.1", "192.168.42.1":
	default:
		return fmt.Errorf("unsupported bind address %q", o.BindAddress)
	}
	if o.Port < 1 || o.Port > 65535 {
		return fmt.Errorf("port must be between 1 and 65535")
	}
	if o.HTTPSPort < 0 || o.HTTPSPort > 65535 || (o.HTTPSPort != 0 && (o.HTTPSPort == o.Port || o.HTTPSPort == o.USBTerminalPort)) {
		return fmt.Errorf("https-port must be 0 or a port between 1 and 65535 other than port and usb-terminal-port")
	}
	if o.HTTPSPort != 0 && strings.TrimSpace(o.TLSDir) == "" {
		return fmt.Errorf("https-port requires tls-dir")
	}
	if o.WiFiBackend != "legacy" && o.WiFiBackend != "systemd-networkd" {
		return fmt.Errorf("unsupported Wi-Fi backend %q", o.WiFiBackend)
	}
	for name, value := range map[string]string{
		"config":                  o.AgentConfigPath,
		"wifi-config":             o.WiFiConfigPath,
		"wifi-config-environment": o.WiFiConfigEnvironmentPath,
		"wifi-interface":          o.WiFiInterface,
		"ota-state":               o.OTAStatePath,
		"cmdline":                 o.CmdlinePath,
		"system-env":              o.SystemEnvPath,
		"wifi-proxy-config":       o.WiFiProxyConfigPath,
		"local-proxy-environment": o.LocalProxyEnvironmentPath,
		"storage-state":           o.StorageStatePath,
		"web-root":                o.WebRoot,
		"backup-userdata-root":    o.BackupUserdataRoot,
		"backup-sd-root":          o.BackupSDRoot,
		"maintenance-lock":        o.MaintenanceLockPath,
		"backup-job-state-dir":    o.BackupJobStateDir,
		"usb-address":             o.USBAddress,
		"usb-subnet":              o.USBSubnet,
		"systemctl":               o.SystemctlBinary,
	} {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("--%s must not be empty", name)
		}
	}
	usbAddress := net.ParseIP(strings.TrimSpace(o.USBAddress))
	if usbAddress == nil {
		return fmt.Errorf("invalid --usb-address %q", o.USBAddress)
	}
	_, usbNetwork, err := net.ParseCIDR(strings.TrimSpace(o.USBSubnet))
	if err != nil {
		return fmt.Errorf("invalid --usb-subnet: %w", err)
	}
	if !usbNetwork.Contains(usbAddress) {
		return fmt.Errorf("--usb-address must belong to --usb-subnet")
	}
	for name, value := range map[string]string{
		"backup-userdata-root": o.BackupUserdataRoot,
		"backup-sd-root":       o.BackupSDRoot,
		"maintenance-lock":     o.MaintenanceLockPath,
		"backup-job-state-dir": o.BackupJobStateDir,
	} {
		if !filepath.IsAbs(value) || filepath.Clean(value) != value {
			return fmt.Errorf("--%s must be an absolute clean path", name)
		}
	}
	if o.LocalProxyAddress != "" {
		host, portText, err := net.SplitHostPort(o.LocalProxyAddress)
		if err != nil {
			return fmt.Errorf("invalid --local-proxy-address: %w", err)
		}
		port, err := strconv.Atoi(portText)
		if err != nil || port < 1 || port > 65535 {
			return fmt.Errorf("invalid --local-proxy-address port %q", portText)
		}
		if !netproxy.IsLoopbackHost(host) {
			return fmt.Errorf("--local-proxy-address must use a loopback host")
		}
	}
	return nil
}

func (o Options) ConfigDir() string {
	return filepath.Dir(o.AgentConfigPath)
}

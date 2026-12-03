package config

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
	"relayproxy/agent/gateway"
	"relayproxy/agent/routing"
	"relayproxy/agent/systemproxy"
	"relayproxy/internal/proxy"
)

type ServerConfig struct {
	RelayACL *RelayACLConfig `yaml:"relay_acl"`
	Server   struct {
		QUIC struct {
			Listen string `yaml:"listen"` // e.g. ":443"
		} `yaml:"quic"`
		TLS struct {
			Listen string `yaml:"listen"` // e.g. ":443"
		} `yaml:"tls"`
		Admin struct {
			Listen     string `yaml:"listen"`                // e.g. ":8443"
			TLSEnabled *bool  `yaml:"tls_enabled,omitempty"` // nil inherits server.tls_enabled
		} `yaml:"admin"`
		Security struct {
			AllowPlainTCP bool `yaml:"allow_plain_tcp"` // development only; required to disable tunnel TLS
		} `yaml:"security"`
		CertFile   string `yaml:"cert_file"`
		KeyFile    string `yaml:"key_file"`
		TLSEnabled *bool  `yaml:"tls_enabled"` // nil or true = TLS on; false = plaintext
	} `yaml:"server"`

	Database struct {
		Driver string `yaml:"driver"` // V1: "sqlite" only
		DSN    string `yaml:"dsn"`    // e.g. "relayproxy.db"
	} `yaml:"database"`

	Tunnel struct {
		HeartbeatSec            int `yaml:"heartbeat_sec"`
		MaxConnectionsPerDevice int `yaml:"max_connections_per_device"`
		MaxConnections          int `yaml:"max_connections"` // global tunnel sessions
		Bandwidth               struct {
			UpMbps                  int  `yaml:"up_mbps"`         // server -> agent per-client cap; 0 = unlimited
			DownMbps                int  `yaml:"down_mbps"`       // agent -> server per-client cap; 0 = unlimited
			TotalUpMbps             int  `yaml:"total_up_mbps"`   // sum of Server -> Agent Relay QUIC Brutal target; 0 = unlimited
			TotalDownMbps           int  `yaml:"total_down_mbps"` // sum of Agent -> Server Relay QUIC Brutal target; 0 = unlimited
			IgnoreClientBandwidth   bool `yaml:"ignore_client_bandwidth"`
			DisableLossCompensation bool `yaml:"disable_loss_compensation"`
		} `yaml:"bandwidth"`
	} `yaml:"tunnel"`

	RDP struct {
		LeaseSec            int    `yaml:"lease_sec"`
		RendezvousListen    string `yaml:"rendezvous_listen"`
		RendezvousAdvertise string `yaml:"rendezvous_advertise"`
		Ingress             struct {
			Enabled         *bool    `yaml:"enabled"`
			Listen          string   `yaml:"listen"`
			PortStart       int      `yaml:"port_start"`
			PortEnd         int      `yaml:"port_end"`
			SourceCIDRs     []string `yaml:"source_cidrs"`
			RateLimitPerMin int      `yaml:"rate_limit_per_minute"`
		} `yaml:"ingress"`
		GeoIP struct {
			Enabled     bool   `yaml:"enabled"`
			SourceURL   string `yaml:"source_url"`
			UpdateHours int    `yaml:"update_hours"`
		} `yaml:"geoip"`
	} `yaml:"rdp"`

	P2P struct {
		Enabled              *bool  `yaml:"enabled"`
		RendezvousListen     string `yaml:"rendezvous_listen"`
		RendezvousAdvertise  string `yaml:"rendezvous_advertise"`
		LeaseSec             int    `yaml:"lease_sec"`
		MaxSessionsPerDevice int    `yaml:"max_sessions_per_device"`
		PortStart            int    `yaml:"port_start"`
		PortEnd              int    `yaml:"port_end"`
		UPnPEnabled          *bool  `yaml:"upnp_enabled"`
	} `yaml:"p2p"`

	Direct struct {
		Enabled   *bool `yaml:"enabled"`
		PortStart int   `yaml:"port_start"`
		PortEnd   int   `yaml:"port_end"`
	} `yaml:"direct"`

	// Exit lets the Relay server itself act as a network egress node. It is
	// disabled by default so existing deployments keep their current routing.
	Exit struct {
		Enabled             *bool `yaml:"enabled"`
		AllowInternet       *bool `yaml:"allow_internet"`
		AllowPrivateNetwork bool  `yaml:"allow_private_network"`
		AllowLoopback       bool  `yaml:"allow_loopback"`
		Upstream            struct {
			Mode     string `yaml:"mode"`
			Address  string `yaml:"address"`
			Username string `yaml:"username,omitempty"`
			Password string `yaml:"password,omitempty"`
		} `yaml:"upstream"`
		Access AccessConfig `yaml:"access"`
	} `yaml:"exit"`

	PWA struct {
		Enabled bool `yaml:"enabled"`
	} `yaml:"pwa,omitempty"`

	BrowserSync struct {
		Enabled      bool     `yaml:"enabled"`
		ExtensionIDs []string `yaml:"extension_ids"`
		// Migration shim for old Server YAML. Read the previous explicit
		// listener fields so KnownFields(true) accepts existing installations,
		// then clear the retired block during normalization. It never appears
		// in newly written configurations.
		LegacyNetworkProxy *struct {
			Listen         string   `yaml:"listen"`
			Advertise      string   `yaml:"advertise"`
			AllowedExitIDs []string `yaml:"allowed_exit_ids"`
		} `yaml:"network_proxy,omitempty"`
	} `yaml:"browser_sync"`

	Logging struct {
		Level string `yaml:"level"`
	} `yaml:"logging"`
}

type AgentConfigFile struct {
	Server struct {
		Address     string `yaml:"address"` // e.g. "127.0.0.1" or "relay.example.com"
		QUICPort    int    `yaml:"quic_port"`
		TCPPort     int    `yaml:"tcp_port"`
		TLSEnabled  *bool  `yaml:"tls_enabled"`            // nil or true = TLS on; false = plaintext TCP
		InsecureTLS bool   `yaml:"insecure_tls,omitempty"` // development only: skip server certificate verification
		Security    struct {
			AllowPlainTCP    bool `yaml:"allow_plain_tcp,omitempty"`    // development only; required when tls_enabled=false
			AllowInsecureTLS bool `yaml:"allow_insecure_tls,omitempty"` // development only; required when insecure_tls=true
		} `yaml:"security,omitempty"`
	} `yaml:"server"`

	Device struct {
		Name       string `yaml:"name"`
		IdentityID string `yaml:"identity_id"`
	} `yaml:"device"`

	Transport struct {
		Mode      string `yaml:"mode"` // "auto", "quic_only", "tcp_only"
		Bandwidth struct {
			UpMbps                  int  `yaml:"up_mbps"`   // local agent -> peer target; 0 = BBR
			DownMbps                int  `yaml:"down_mbps"` // desired peer -> agent target; 0 = BBR
			DisableLossCompensation bool `yaml:"disable_loss_compensation"`
		} `yaml:"bandwidth"`
	} `yaml:"transport"`

	Mode string `yaml:"-"` // runtime-only capability view; grants come from the server

	Proxy struct {
		E2EEMode          string `yaml:"e2ee_mode,omitempty"` // off | opportunistic (default) | required; remote Relay proxy TCP/stream-UDP/Exit DNS
		MaxConnections    int    `yaml:"max_connections"`     // per listener, including UDP associations
		IdleTimeoutSec    int    `yaml:"idle_timeout_sec"`
		UDPIdleTimeoutSec int    `yaml:"udp_idle_timeout_sec"`
		SOCKS5            struct {
			Enabled *bool  `yaml:"enabled"` // Default: false; local listener is opt-in
			Listen  string `yaml:"listen"`
			Port    int    `yaml:"port"`
		} `yaml:"socks5"`
		HTTP struct {
			Enabled *bool  `yaml:"enabled"` // Default: false; local listener is opt-in
			Listen  string `yaml:"listen"`
			Port    int    `yaml:"port"`
		} `yaml:"http"`
		DefaultExitID string               `yaml:"default_exit_id"`
		CustomExits   []routing.CustomExit `yaml:"custom_exits,omitempty"`
	} `yaml:"proxy"`

	BrowserSync struct {
		LocalProxy struct {
			Enabled bool   `yaml:"enabled"`
			Listen  string `yaml:"listen"`
		} `yaml:"local_proxy"`
	} `yaml:"browser_sync"`

	RDP struct {
		Enabled *bool  `yaml:"enabled"`
		Address string `yaml:"address"` // target-local RDP service; defaults to 127.0.0.1:3389
	} `yaml:"rdp"`

	P2P struct {
		Enabled         *bool  `yaml:"enabled"`
		Mode            string `yaml:"mode"` // auto | direct_only | relay_only | p2p_only
		PunchTimeoutMs  int    `yaml:"punch_timeout_ms"`
		KeepaliveSec    int    `yaml:"keepalive_sec"`
		IdleTimeoutSec  int    `yaml:"idle_timeout_sec"`
		MaxExitSessions int    `yaml:"max_exit_sessions"`
		Fallback        *bool  `yaml:"fallback"`
		UPnPAllowed     *bool  `yaml:"upnp_allowed"` // local opt-in; Server enable alone never opens router ports
	} `yaml:"p2p"`

	Direct struct {
		Public struct {
			Advertise string `yaml:"advertise"`
		} `yaml:"public"`
	} `yaml:"direct"`

	Gateway gateway.Config `yaml:"gateway"`
	Routing routing.Config `yaml:"routing"` // 新增路由配置

	Exit struct {
		Enabled             *bool  `yaml:"enabled"`
		AllowInternet       bool   `yaml:"allow_internet"`
		AllowPrivateNetwork bool   `yaml:"allow_private_network"`
		AllowLoopback       bool   `yaml:"allow_loopback"`
		UpstreamExitID      string `yaml:"upstream_exit_id,omitempty"`
		BrowserNetworkShare bool   `yaml:"browser_network_share,omitempty"` // opt-in; false by default
		Upstream            struct {
			Mode     string `yaml:"mode"` // direct | socks5 | http | https
			Address  string `yaml:"address"`
			Username string `yaml:"username,omitempty"`
			Password string `yaml:"password,omitempty"`
		} `yaml:"upstream"`
		Access struct {
			// Mode is "" (no gate), "allow" (whitelist) or "deny" (blacklist).
			Mode    string   `yaml:"mode"`
			Domains []string `yaml:"domains"` // domain patterns: glob (*/?), ".suffix", exact
			CIDRs   []string `yaml:"cidrs"`   // IP ranges: CIDR / single IP / "start-end"
		} `yaml:"access"`
	} `yaml:"exit"`

	SystemProxy systemproxy.Settings `yaml:"system_proxy"`

	Network struct {
		// Mode: "" (off, use SOCKS5/HTTP) or "divert" (system intercept via
		// WinDivert / iptables / Network Extension). Legacy "tun" is rejected.
		Mode                    string   `yaml:"mode"`
		ExcludeProcesses        []string `yaml:"exclude_processes"`
		HandleDirectConnections *bool    `yaml:"handle_direct_connections,omitempty"` // deprecated; accepted then ignored
	} `yaml:"network"`

	GUI struct {
		Enabled                     *bool  `yaml:"enabled"`                        // Default: true — launch the desktop window on start
		MinimizeToTray              *bool  `yaml:"minimize_to_tray"`               // Default: true — closing the window hides to the tray
		StartMinimized              bool   `yaml:"start_minimized"`                // Default: false — boot straight into the tray
		Theme                       string `yaml:"theme"`                          // "dark", "light", or "system"
		VerificationPopupTimeoutSec *int   `yaml:"verification_popup_timeout_sec"` // Default: 15; 0 disables automatic dismissal
	} `yaml:"gui"`

	Web struct {
		Enabled *bool  `yaml:"enabled"`
		Listen  string `yaml:"listen"`
		Port    int    `yaml:"port"`
		Token   string `yaml:"token,omitempty"` // Optional; when set, must contain at least 32 bytes
	} `yaml:"web"`

	Logging struct {
		Level string `yaml:"level"`
	} `yaml:"logging"`
}

func LoadServerConfig(path string) (*ServerConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read server config file failed: %w", err)
	}
	return parseServerConfig(data)
}

func parseServerConfig(data []byte) (*ServerConfig, error) {
	cfg := &ServerConfig{}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(cfg); err != nil && err != io.EOF {
		return nil, fmt.Errorf("unmarshal server config failed: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		if err != nil {
			return nil, fmt.Errorf("unmarshal server config failed: %w", err)
		}
		return nil, fmt.Errorf("server config must contain a single YAML document")
	}

	if err := NormalizeServerConfig(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

func applyServerDefaults(cfg *ServerConfig) {
	if cfg.Server.TLSEnabled == nil {
		cfg.Server.TLSEnabled = BoolPtr(true)
	}
	if cfg.Server.QUIC.Listen == "" {
		cfg.Server.QUIC.Listen = ":443"
	}
	if cfg.Server.TLS.Listen == "" {
		cfg.Server.TLS.Listen = ":443"
	}
	if cfg.Server.Admin.Listen == "" {
		cfg.Server.Admin.Listen = ":8443"
	}
	if cfg.Database.Driver == "" {
		cfg.Database.Driver = "sqlite"
	}
	if cfg.Database.DSN == "" {
		cfg.Database.DSN = "relayproxy.db"
	}
	if cfg.Tunnel.HeartbeatSec == 0 {
		cfg.Tunnel.HeartbeatSec = 15
	}
	if cfg.Tunnel.MaxConnectionsPerDevice == 0 {
		cfg.Tunnel.MaxConnectionsPerDevice = 1024
	}
	if cfg.Tunnel.MaxConnections == 0 {
		cfg.Tunnel.MaxConnections = 2048
	}
	if cfg.RDP.LeaseSec == 0 {
		cfg.RDP.LeaseSec = 60
	}
	if cfg.RDP.RendezvousListen == "" {
		cfg.RDP.RendezvousListen = ""
	}
	if cfg.RDP.Ingress.PortStart == 0 {
		cfg.RDP.Ingress.PortStart = 33900
	}
	if cfg.RDP.Ingress.PortEnd == 0 {
		cfg.RDP.Ingress.PortEnd = 34000
	}
	if cfg.RDP.Ingress.Listen == "" {
		cfg.RDP.Ingress.Listen = "0.0.0.0:0"
	}
	if cfg.RDP.Ingress.RateLimitPerMin == 0 {
		cfg.RDP.Ingress.RateLimitPerMin = 120
	}
	if cfg.RDP.GeoIP.SourceURL == "" {
		cfg.RDP.GeoIP.SourceURL = "https://cdn.jsdelivr.net/gh/Loyalsoldier/v2ray-rules-dat@release/geoip.dat"
	}
	if cfg.RDP.GeoIP.UpdateHours == 0 {
		cfg.RDP.GeoIP.UpdateHours = 24
	}
	if cfg.RDP.Ingress.Enabled == nil {
		cfg.RDP.Ingress.Enabled = BoolPtr(false)
	}
	if cfg.P2P.Enabled == nil {
		cfg.P2P.Enabled = BoolPtr(true)
	}
	if cfg.P2P.UPnPEnabled == nil {
		cfg.P2P.UPnPEnabled = BoolPtr(false)
	}
	if cfg.P2P.LeaseSec == 0 {
		cfg.P2P.LeaseSec = 60
	}
	if cfg.P2P.MaxSessionsPerDevice == 0 {
		cfg.P2P.MaxSessionsPerDevice = 8
	}
	if cfg.Direct.Enabled == nil {
		cfg.Direct.Enabled = BoolPtr(true)
	}
	if cfg.Exit.Enabled == nil {
		cfg.Exit.Enabled = BoolPtr(false)
	}
	if cfg.Exit.AllowInternet == nil {
		cfg.Exit.AllowInternet = BoolPtr(true)
	}
	if cfg.Exit.Upstream.Mode == "" {
		cfg.Exit.Upstream.Mode = "direct"
	}
	if cfg.Exit.Access.Domains == nil {
		cfg.Exit.Access.Domains = []string{}
	}
	if cfg.Exit.Access.CIDRs == nil {
		cfg.Exit.Access.CIDRs = []string{}
	}
	if cfg.RelayACL == nil {
		cfg.RelayACL = &RelayACLConfig{}
	}
	if cfg.RelayACL.AllowInternet == nil {
		cfg.RelayACL.AllowInternet = BoolPtr(true)
	}
	if cfg.RelayACL.Access.Domains == nil {
		cfg.RelayACL.Access.Domains = []string{}
	}
	if cfg.RelayACL.Access.CIDRs == nil {
		cfg.RelayACL.Access.CIDRs = []string{}
	}
}

func LoadAgentConfig(path string) (*AgentConfigFile, error) {
	cfg, _, err := LoadAgentConfigWithRevision(path)
	return cfg, err
}

// LoadAgentConfigWithRevision binds the decoded config to the exact file read.
// The revision lets a UI reject a stale read/modify/write operation.
func decodeAgentConfig(data []byte, knownFields bool) (*AgentConfigFile, error) {
	cfg := &AgentConfigFile{}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(knownFields)
	if err := decoder.Decode(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// legacyAgentCredentialKeys are pre-identity credentials under "device:".
// They are never migrated: starting with a fresh identity while silently
// ignoring an old token would hide from the user why the server rejects them.
var legacyAgentCredentialKeys = []string{"id", "token", "pair_code", "pairing_code"}

func detectLegacyAgentCredentials(data []byte) error {
	var raw struct {
		Device map[string]any `yaml:"device"`
	}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil // structural problems are reported by the strict decode
	}
	var found []string
	for _, key := range legacyAgentCredentialKeys {
		if _, ok := raw.Device[key]; ok {
			found = append(found, "device."+key)
		}
	}
	if len(found) == 0 {
		return nil
	}
	return fmt.Errorf("配置文件包含旧版凭据字段 %s：当前版本使用设备身份与服务端审批，不再支持旧凭据。请删除这些字段或创建新的配置文件", strings.Join(found, "、"))
}

func isUnknownAgentConfigFieldError(err error) bool {
	if err == nil {
		return false
	}
	message := err.Error()
	return strings.Contains(message, "field ") && strings.Contains(message, " not found in type ")
}

func LoadAgentConfigWithRevision(path string) (*AgentConfigFile, string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, "", fmt.Errorf("read agent config file failed: %w", err)
	}
	if err := detectLegacyAgentCredentials(data); err != nil {
		return nil, "", err
	}

	cfg, err := decodeAgentConfig(data, true)
	if err != nil && isUnknownAgentConfigFieldError(err) {
		// Desktop UI releases must remain able to start with Agent YAML written
		// by older RelayProxy versions. Retry only unknown-field failures in
		// compatibility mode; malformed values and type errors stay fatal.
		cfg, err = decodeAgentConfig(data, false)
	}
	if err != nil {
		return nil, "", fmt.Errorf("unmarshal agent config failed: %w", err)
	}

	// Older Agent builds used "tun" for system interception. The current
	// Windows implementation is WinDivert-backed, but the user intent is still
	// the same: capture system traffic. Migrate in memory instead of refusing
	// to launch the new GUI.
	if strings.EqualFold(strings.TrimSpace(cfg.Network.Mode), "tun") {
		cfg.Network.Mode = "divert"
	}

	if err := NormalizeAgentConfig(cfg); err != nil {
		return nil, "", err
	}
	return cfg, fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func SaveAgentConfig(path string, cfg *AgentConfigFile) error {
	if cfg == nil {
		return fmt.Errorf("config cannot be nil")
	}
	prepared := CloneAgentConfig(cfg)
	if err := NormalizeAgentConfig(prepared); err != nil {
		return err
	}
	data, err := yaml.Marshal(prepared)
	if err != nil {
		return fmt.Errorf("marshal agent config failed: %w", err)
	}
	if err := atomicWriteConfig(path, data); err != nil {
		return fmt.Errorf("write agent config failed: %w", err)
	}
	return nil
}

// SaveBootstrapAgentConfig writes the intentionally tiny first-run file. All
// omitted values are safe defaults applied in memory by NormalizeAgentConfig.
func SaveBootstrapAgentConfig(path, serverAddress string) error {
	bootstrap := struct {
		Server struct {
			Address string `yaml:"address"`
		} `yaml:"server"`
	}{}
	bootstrap.Server.Address = strings.TrimSpace(serverAddress)
	if bootstrap.Server.Address == "" {
		bootstrap.Server.Address = "127.0.0.1"
	}
	data, err := yaml.Marshal(bootstrap)
	if err != nil {
		return fmt.Errorf("marshal bootstrap agent config failed: %w", err)
	}
	if err := atomicWriteConfig(path, data); err != nil {
		return fmt.Errorf("write bootstrap agent config failed: %w", err)
	}
	return nil
}

func applyAgentDefaults(cfg *AgentConfigFile) {
	if cfg.Server.Address == "" {
		cfg.Server.Address = "127.0.0.1"
	}
	if cfg.Server.TCPPort == 0 {
		cfg.Server.TCPPort = 443
	}
	if cfg.Server.QUICPort == 0 {
		cfg.Server.QUICPort = 443
	}
	if cfg.Transport.Mode == "" {
		cfg.Transport.Mode = "auto"
	}
	if cfg.Mode == "" {
		cfg.Mode = "CLIENT"
	}
	if cfg.Proxy.SOCKS5.Listen == "" {
		cfg.Proxy.SOCKS5.Listen = "127.0.0.1"
	}
	if cfg.Proxy.MaxConnections == 0 {
		cfg.Proxy.MaxConnections = proxy.DefaultMaxConnections
	}
	if cfg.Proxy.IdleTimeoutSec == 0 {
		cfg.Proxy.IdleTimeoutSec = int(proxy.DefaultIdleTimeout.Seconds())
	}
	if cfg.Proxy.UDPIdleTimeoutSec == 0 {
		cfg.Proxy.UDPIdleTimeoutSec = int(proxy.DefaultIdleTimeout.Seconds())
	}
	if cfg.Proxy.SOCKS5.Port == 0 {
		cfg.Proxy.SOCKS5.Port = 1080
	}
	if cfg.Proxy.HTTP.Listen == "" {
		cfg.Proxy.HTTP.Listen = "127.0.0.1"
	}
	if cfg.Proxy.HTTP.Port == 0 {
		cfg.Proxy.HTTP.Port = 8080
	}
	if cfg.RDP.Address == "" {
		cfg.RDP.Address = "127.0.0.1:3389"
	}
	if cfg.P2P.Mode == "" {
		cfg.P2P.Mode = "auto"
	}
	if cfg.P2P.PunchTimeoutMs == 0 {
		cfg.P2P.PunchTimeoutMs = 5000
	}
	if cfg.P2P.KeepaliveSec == 0 {
		cfg.P2P.KeepaliveSec = 10
	}
	if cfg.P2P.IdleTimeoutSec == 0 {
		cfg.P2P.IdleTimeoutSec = 120
	}
	if cfg.P2P.MaxExitSessions == 0 {
		cfg.P2P.MaxExitSessions = 4
	}
	if cfg.P2P.UPnPAllowed == nil {
		cfg.P2P.UPnPAllowed = BoolPtr(false)
	}
	if cfg.GUI.Theme == "" {
		cfg.GUI.Theme = "system"
	}
	if cfg.GUI.VerificationPopupTimeoutSec == nil {
		value := 15
		cfg.GUI.VerificationPopupTimeoutSec = &value
	}
	if cfg.BrowserSync.LocalProxy.Listen == "" {
		cfg.BrowserSync.LocalProxy.Listen = "127.0.0.1:21291"
	}
	if cfg.Web.Listen == "" {
		cfg.Web.Listen = "127.0.0.1"
	}
	if cfg.Web.Port == 0 {
		cfg.Web.Port = 9090
	}
	// Local HTTP/SOCKS5 listeners are opt-in. Avoid binding conventional
	// ports on first launch, where another application may already own them.
	if cfg.Proxy.SOCKS5.Enabled == nil {
		cfg.Proxy.SOCKS5.Enabled = BoolPtr(false)
	}
	if cfg.Proxy.HTTP.Enabled == nil {
		cfg.Proxy.HTTP.Enabled = BoolPtr(false)
	}

	// Materialize every effective boolean default. Keeping these fields nil made
	// the runtime behave as enabled while a later full save serialized them as
	// YAML null, leaving the generated configuration ambiguous to operators and
	// other tooling.
	for _, field := range []**bool{
		&cfg.Server.TLSEnabled,
		&cfg.SystemProxy.AutoFollow,
		&cfg.SystemProxy.HTTP,
		&cfg.SystemProxy.SOCKS5,
		&cfg.SystemProxy.ProxyIPLiterals,
		&cfg.RDP.Enabled,
		&cfg.P2P.Enabled,
		&cfg.P2P.Fallback,
		&cfg.Exit.Enabled,
		&cfg.GUI.Enabled,
		&cfg.GUI.MinimizeToTray,
		&cfg.Web.Enabled,
	} {
		if *field == nil {
			*field = BoolPtr(true)
		}
	}
	if cfg.Network.ExcludeProcesses == nil {
		cfg.Network.ExcludeProcesses = []string{"relayproxy", "relayproxy.exe", "RelayProxy.exe"}
	}
	if cfg.Exit.Upstream.Mode == "" {
		cfg.Exit.Upstream.Mode = "direct"
	}
	if cfg.Exit.Access.Domains == nil {
		cfg.Exit.Access.Domains = []string{}
	}
	if cfg.Exit.Access.CIDRs == nil {
		cfg.Exit.Access.CIDRs = []string{}
	}

	// Only a completely omitted routing configuration receives the sample
	// rules. An explicit mode, fallback or empty list expresses user intent.
	if cfg.Routing.Mode == "" && cfg.Routing.DefaultAction == "" && cfg.Routing.Rules == nil {
		cfg.Routing = routing.DefaultConfig()
	}
	if cfg.Routing.Mode == "" {
		cfg.Routing.Mode = routing.ModeRule
	}
	if cfg.Routing.DefaultAction == "" {
		cfg.Routing.DefaultAction = routing.ActionProxy
	}
	if cfg.Routing.Rules == nil {
		cfg.Routing.Rules = []routing.Rule{}
	}

}

// IsGUIEnabled reports whether the desktop window should be launched.
func (c *AgentConfigFile) IsGUIEnabled() bool {
	if c.GUI.Enabled != nil {
		return *c.GUI.Enabled
	}
	return true
}

// IsMinimizeToTray reports whether closing the window should hide it to the
// system tray instead of quitting.
func (c *AgentConfigFile) IsMinimizeToTray() bool {
	if c.GUI.MinimizeToTray != nil {
		return *c.GUI.MinimizeToTray
	}
	return true
}

// VerificationPopupTimeout returns the configured verification-code popup
// lifetime in seconds. Zero explicitly disables automatic dismissal.
func (c AgentConfigFile) VerificationPopupTimeout() int {
	if c.GUI.VerificationPopupTimeoutSec == nil {
		return 15
	}
	return *c.GUI.VerificationPopupTimeoutSec
}

// IsWebEnabled reports whether the embedded management page should be served.
// It defaults to enabled on loopback so a headless agent remains manageable.
func (c *AgentConfigFile) IsWebEnabled() bool {
	if c.Web.Enabled != nil {
		return *c.Web.Enabled
	}
	return true
}

func BoolPtr(v bool) *bool {
	return &v
}

// IsTLSEnabled reports whether the server should use TLS for agent tunnels.
// Defaults to true when the field is nil (omitted from config).
func (c *ServerConfig) IsTLSEnabled() bool {
	if c.Server.TLSEnabled != nil {
		return *c.Server.TLSEnabled
	}
	return true
}

// IsAdminTLSEnabled lets the management UI use HTTP independently of encrypted
// agent tunnels. Omitted settings retain the existing deployment behavior.
func (c *ServerConfig) IsAdminTLSEnabled() bool {
	if c.Server.Admin.TLSEnabled != nil {
		return *c.Server.Admin.TLSEnabled
	}
	return c.IsTLSEnabled()
}

func (c *ServerConfig) NeedsCertificate() bool {
	return c.IsTLSEnabled() || c.IsAdminTLSEnabled()
}

// IsServerTLSEnabled reports whether the agent should connect using TLS.
// Defaults to true when the field is nil (omitted from config).
func (c *AgentConfigFile) IsServerTLSEnabled() bool {
	if c.Server.TLSEnabled != nil {
		return *c.Server.TLSEnabled
	}
	return true
}

package app

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"reflect"
	p2presume "relayproxy/internal/p2p/resume"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"relayproxy/agent/client"
	"relayproxy/agent/divert"
	"relayproxy/agent/exit"
	"relayproxy/agent/fileshare"
	"relayproxy/agent/gateway"
	proxyp2p "relayproxy/agent/p2p"
	"relayproxy/agent/rdp"
	"relayproxy/agent/rdp/hostalias"
	rdpp2p "relayproxy/agent/rdp/p2p"
	"relayproxy/agent/routing"
	"relayproxy/internal/acl"
	"relayproxy/internal/deviceidentity"
	"relayproxy/internal/e2ee"
	"relayproxy/internal/exitgroup"
	"relayproxy/internal/netpath"
	"relayproxy/internal/netutil"
	"relayproxy/internal/protocol"
	"relayproxy/internal/proxy"
	"relayproxy/internal/proxy/httpproxy"
	"relayproxy/internal/proxy/socks5"
	"relayproxy/internal/traffic"
	"relayproxy/internal/tunnel"
)

// LogEntry represents a captured log line for UI display
type LogEntry struct {
	Timestamp string `json:"timestamp"`
	Message   string `json:"message"`
}

type LogBuffer struct {
	mu      sync.RWMutex
	entries []LogEntry
	maxSize int
	tap     func(LogEntry)
}

func NewLogBuffer(maxSize int) *LogBuffer {
	if maxSize <= 0 {
		maxSize = 1000
	}
	return &LogBuffer{maxSize: maxSize}
}

func (b *LogBuffer) Write(p []byte) (n int, err error) {
	b.Add(string(p))
	return len(p), nil
}

func (b *LogBuffer) Add(msg string) {
	msg = strings.TrimRight(msg, "\r\n")
	if msg == "" {
		return
	}
	entry := LogEntry{
		Timestamp: time.Now().Format("15:04:05"),
		Message:   msg,
	}
	b.mu.Lock()
	if len(b.entries) >= b.maxSize {
		b.entries = b.entries[1:]
	}
	b.entries = append(b.entries, entry)
	tap := b.tap
	b.mu.Unlock()

	// Deliver outside the lock: the tap fans out to the WebView2 UI and must
	// never block a logging goroutine on a mutex held by a reader.
	if tap != nil {
		tap(entry)
	}
}

// SetTap registers a listener that receives every log entry as it is added.
// Passing nil removes the current listener.
func (b *LogBuffer) SetTap(tap func(LogEntry)) {
	b.mu.Lock()
	b.tap = tap
	b.mu.Unlock()
}

// Clear drops all buffered entries.
func (b *LogBuffer) Clear() {
	b.mu.Lock()
	b.entries = nil
	b.mu.Unlock()
}

func (b *LogBuffer) Get(limit int) []LogEntry {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if limit <= 0 || limit > len(b.entries) {
		limit = len(b.entries)
	}
	start := len(b.entries) - limit
	res := make([]LogEntry, limit)
	copy(res, b.entries[start:])
	return res
}

// GlobalLogBuffer captures logs for the UI
var GlobalLogBuffer = NewLogBuffer(1000)

func init() {
	// Tee log output to the in-memory ring buffer first and the console second.
	// The console writer must be best-effort: in a -H=windowsgui build stdout is
	// not attached, and an io.MultiWriter would stop at that first error.
	log.SetOutput(io.MultiWriter(GlobalLogBuffer, BestEffort(os.Stdout)))
}

type AgentConfig struct {
	Identity                *deviceidentity.Identity
	E2EEPeerPinPath         string
	IdentityID              string
	DeviceID                string
	DeviceName              string
	ServerAddress           string
	ServerName              string // TLS certificate name; defaults to ServerAddress
	TLSRootCAs              *x509.CertPool
	RouterMode              bool // Restrict this runtime to the headless proxy.exit role
	RouterMaxConnections    int  // Local safety ceiling for Router exit streams
	QUICPort                int
	TCPPort                 int
	Mode                    string // "CLIENT", "EXIT", "BOTH"
	TransportMode           string // "auto", "quic_only", "tcp_only"
	E2EEMode                string // "off", "opportunistic" (default), "required"
	BrutalUploadBPS         uint64
	BrutalDownloadBPS       uint64
	DisableLossCompensation bool
	SOCKS5Enabled           *bool  // Default: false; local listener is opt-in
	SOCKS5Listen            string // "127.0.0.1:1080"
	HTTPEnabled             *bool  // Default: false; local listener is opt-in
	HTTPListen              string // "127.0.0.1:8080"
	ProxyMaxConnections     int
	ProxyIdleTimeout        time.Duration
	ProxyUDPIdleTimeout     time.Duration
	DefaultExitID           string
	CustomExits             []routing.CustomExit
	ExitUpstreamID          string
	BrowserNetworkShare     bool // signed Agent-local opt-in; default false
	BrowserLocalEnabled     bool
	BrowserLocalListen      string
	ExitEnabled             *bool
	ExitUpstream            exit.UpstreamConfig
	RDPEnabled              *bool
	RDPAddress              string // target-local RDP service, default 127.0.0.1:3389
	P2PEnabled              *bool
	P2PMode                 string
	P2PPunchTimeout         time.Duration
	P2PKeepalive            time.Duration
	P2PIdleTimeout          time.Duration
	P2PMaxSessions          int
	P2PFallback             *bool
	P2PUPnPAllowed          *bool
	PublicDirectAdvertise   string
	AllowInternet           bool
	AllowPrivateNet         bool
	AllowLoopback           bool     // Allow localhost/loopback for testing
	AccessMode              string   // "" (no gate), "allow" (whitelist) or "deny" (blacklist)
	AccessDomains           []string // domain patterns for the access list (glob / .suffix / exact)
	AccessCIDRs             []string // IP ranges for the access list (CIDR / single IP / start-end)
	NetworkMode             string   // "" (off) | "divert"
	DivertConfig            divert.Config
	Gateway                 gateway.Config
	Routing                 routing.Config
	InsecureTLS             bool // Allow self-signed TLS certificates for development/testing
	PlainTCP                bool // Disable TLS entirely; connect via plaintext TCP + yamux
	AllowInsecureTLS        bool // Explicit development-only opt-in for InsecureTLS
	AllowPlainTCP           bool // Explicit development-only opt-in for PlainTCP
	ConnectTimeout          time.Duration
}

func (c AgentConfig) IsSOCKS5Enabled() bool {
	return c.SOCKS5Enabled != nil && *c.SOCKS5Enabled
}

func (c AgentConfig) IsHTTPEnabled() bool {
	return c.HTTPEnabled != nil && *c.HTTPEnabled
}

func (c AgentConfig) IsExitEnabled() bool {
	if c.ExitEnabled != nil {
		return *c.ExitEnabled
	}
	return true
}

func (c AgentConfig) IsRDPEnabled() bool {
	if c.RDPEnabled != nil {
		return *c.RDPEnabled
	}
	return true
}

func (c AgentConfig) IsP2PEnabled() bool {
	if c.P2PEnabled != nil {
		return *c.P2PEnabled
	}
	return true
}

func (c AgentConfig) IsP2PFallbackEnabled() bool {
	if c.P2PFallback != nil {
		return *c.P2PFallback
	}
	return true
}

type ProxyExitSummary struct {
	DeviceID            string `json:"deviceId"`
	Name                string `json:"name"`
	IdentityName        string `json:"identityName,omitempty"`
	AuthorizationSource string `json:"authorizationSource,omitempty"`
	Online              bool   `json:"online"`
}

type AgentStatus struct {
	Gateway              gateway.Status             `json:"gateway"`
	Connected            bool                       `json:"connected"`
	Transport            string                     `json:"transport"`
	TunnelDiagnostics    *tunnel.SessionDiagnostics `json:"tunnelDiagnostics,omitempty"`
	LatencyMs            int64                      `json:"latency"`
	DeviceID             string                     `json:"deviceId"`
	DeviceName           string                     `json:"deviceName"`
	IdentityName         string                     `json:"identityName,omitempty"`
	PolicyRevision       int64                      `json:"policyRevision,omitempty"`
	Mode                 string                     `json:"mode"`
	ApprovedCapabilities []string                   `json:"approvedCapabilities,omitempty"`
	SelectedExit         string                     `json:"selectedExit"`
	ProxyExits           []ProxyExitSummary         `json:"proxyExits"`
	ProxyExitRevision    uint64                     `json:"proxyExitRevision,omitempty"`
	SOCKS5Running        bool                       `json:"socks5Running"`
	HTTPRunning          bool                       `json:"httpRunning"`
	ExitRunning          bool                       `json:"exitRunning"`
	NetworkMode          string                     `json:"networkMode"`
	DivertRunning        bool                       `json:"divertRunning"`
	DivertStage          string                     `json:"divertStage"`
	DivertError          string                     `json:"divertError,omitempty"`
	DivertDiagnostics    divert.Diagnostics         `json:"divertDiagnostics"`
	DNSProtection        divert.DNSProtectionStatus `json:"dnsProtection"`
	ActiveStreams        int64                      `json:"activeStreams"`
	ApprovalState        string                     `json:"approvalState"`
	RDPSessions          []RDPSessionStatus         `json:"rdpSessions"`
	RDPListenAddr        string                     `json:"rdpListenAddr,omitempty"`
	RDPTargetID          string                     `json:"rdpTargetId,omitempty"`
	RDPUDPEnabled        bool                       `json:"rdpUdpEnabled"`
	RDPUDPActive         bool                       `json:"rdpUdpActive"`
	RDPUDPReason         string                     `json:"rdpUdpReason,omitempty"`
	RDPPathTCP           string                     `json:"rdpPathTcp,omitempty"`
	RDPPathUDP           string                     `json:"rdpPathUdp,omitempty"`
	DirectPathInfo       *protocol.ConnectionPath   `json:"directPathInfo,omitempty"`
	P2PPathInfo          *protocol.ConnectionPath   `json:"p2pPathInfo,omitempty"`
	ActiveProxyPaths     []protocol.ConnectionPath  `json:"activeProxyPaths"`
	DirectState          string                     `json:"directState,omitempty"`
	DirectPath           string                     `json:"directPath,omitempty"`
	DirectError          string                     `json:"directError,omitempty"`
	DirectEndpoint       string                     `json:"directEndpoint,omitempty"`
	DirectRTTMs          int64                      `json:"directRttMs,omitempty"`
	DirectFallbackCount  uint64                     `json:"directFallbackCount,omitempty"`
	DirectBytesUp        uint64                     `json:"directBytesUp,omitempty"`
	DirectBytesDown      uint64                     `json:"directBytesDown,omitempty"`
	DirectQUIC           *tunnel.QUICDiagnostics    `json:"directQuic,omitempty"`
	P2PState             string                     `json:"p2pState,omitempty"`
	P2PPath              string                     `json:"p2pPath,omitempty"`
	P2PFailureKind       string                     `json:"p2pFailureKind,omitempty"`
	P2PRetryAfterMS      int64                      `json:"p2pRetryAfterMs,omitempty"`
	P2PError             string                     `json:"p2pError,omitempty"`
	P2PSessionID         uint64                     `json:"p2pSessionId,omitempty"`
	P2PExitID            string                     `json:"p2pExitId,omitempty"`
	P2PRTTMs             int64                      `json:"p2pRttMs,omitempty"`
	P2PCandidateSummary  string                     `json:"p2pCandidateSummary,omitempty"`
	P2PFallbackCount     uint64                     `json:"p2pFallbackCount,omitempty"`
	P2PBytesUp           uint64                     `json:"p2pBytesUp,omitempty"`
	P2PBytesDown         uint64                     `json:"p2pBytesDown,omitempty"`
	P2PQUIC              *tunnel.QUICDiagnostics    `json:"p2pQuic,omitempty"`
	UPnPEnabled          bool                       `json:"upnpEnabled"`
	UPnPState            string                     `json:"upnpState"`
	UPnPError            string                     `json:"upnpError,omitempty"`
	UPnPAddress          string                     `json:"upnpAddress,omitempty"`
	NativeUDP            tunnel.DatagramUsage       `json:"nativeUdp"`
}

// ErrRestartRequired means a saved startup setting has not changed the running
// agent. In particular, a role change must never reuse the previous exit handler.
var ErrRestartRequired = errors.New("agent role change requires restart")

// RDPSessionStatus describes one independent per-device RDP tunnel.
type RDPSessionStatus struct {
	DeviceID    string                    `json:"deviceId"`
	Name        string                    `json:"name"`
	ListenAddr  string                    `json:"listenAddr"`
	HostAlias   string                    `json:"hostAlias,omitempty"`
	HostsError  string                    `json:"hostsError,omitempty"`
	UDPEnabled  bool                      `json:"udpEnabled"`
	UDPActive   bool                      `json:"udpActive"`
	UDPReason   string                    `json:"udpReason,omitempty"`
	PathInfoTCP []protocol.ConnectionPath `json:"pathInfoTcp,omitempty"`
	PathInfoUDP *protocol.ConnectionPath  `json:"pathInfoUdp,omitempty"`
	PathTCP     string                    `json:"pathTcp"`
	PathUDP     string                    `json:"pathUdp"`
}

type Agent struct {
	gatewaySrv *gateway.Server

	cfg                  AgentConfig
	tunnelMgr            *tunnel.TunnelManager
	dialer               *routing.RoutingDialer
	rawDialer            *client.TunnelDialer
	routingEngine        *routing.Engine
	traffic              *traffic.Registry
	messages             *MessageBuffer
	exitHandler          *exit.Handler
	socksServer          *socks5.Server
	httpServer           *httpproxy.Server
	browserLocalServer   *browserLocalProxy
	divertSrv            *divert.Server
	dnsSrv               *divert.Server
	divertStage          atomic.Pointer[string]
	divertError          atomic.Pointer[string]
	divertMu             sync.Mutex
	divertEpoch          uint64 // guarded by divertMu
	ctrlStream           tunnel.TunnelStream
	readySession         tunnel.TunnelSession
	epoch                uint64
	started              bool
	selectedExit         atomic.Pointer[string]
	latencyMs            atomic.Int64
	handshakeOK          atomic.Bool
	approvalState        atomic.Pointer[string]
	approvedMode         string
	approvedCapabilities []string
	identityName         string
	serverInstanceID     string
	e2eePeerPins         *e2ee.PeerKeyPinStore
	policyRevision       int64
	proxyExits           []protocol.ProxyExit
	proxyExitRevision    uint64
	rdpTargets           []rdp.Target
	rdpConnections       map[string]*rdp.Connection
	rdpActiveTarget      string
	rdpP2P               *rdpp2p.Manager
	proxyP2P             *proxyp2p.Manager
	proxyDirect          *publicDirectClientManager
	closed               atomic.Bool
	ctx                  context.Context
	cancel               context.CancelFunc
	wg                   sync.WaitGroup
	mu                   sync.RWMutex
	policyMu             sync.RWMutex
	lifecycleMu          sync.Mutex
	closeOnce            sync.Once
	closeErr             error
	fileShareStore       *fileshare.FileStore
	fileDirect           *fileDirectRuntime
	fileP2PRendezvous    string
	fileWarmMu           sync.Mutex
	fileWarmHints        map[string]fileDirectWarmHint
	fileWarmSlots        chan struct{}
	rdpConnectMu         sync.Mutex
}

func (a *Agent) setDivertStage(stage string, err error) {
	stageValue := strings.TrimSpace(stage)
	a.divertStage.Store(&stageValue)
	if err == nil {
		a.divertError.Store(nil)
		return
	}
	message := err.Error()
	a.divertError.Store(&message)
	log.Printf("[divert] stage=%s error=%v", stageValue, err)
}

func NewAgent(cfg AgentConfig) (*Agent, error) {
	cfg = cloneAgentConfig(cfg)
	if cfg.RouterMode {
		// Router is an exit-only appliance profile. Keep this enforcement in the
		// runtime as well as the CLI so accidental config changes cannot enable
		// desktop, client, file, RDP, gateway, or E2EE features.
		disabled := false
		cfg.Mode = "EXIT"
		cfg.TransportMode = "tcp_only"
		cfg.E2EEMode = "off"
		cfg.E2EEPeerPinPath = ""
		cfg.SOCKS5Enabled, cfg.HTTPEnabled = &disabled, &disabled
		cfg.RDPEnabled, cfg.P2PEnabled = &disabled, &disabled
		cfg.P2PFallback, cfg.P2PUPnPAllowed = &disabled, &disabled
		cfg.P2PMode = "relay_only"
		cfg.BrowserNetworkShare = false
		cfg.BrowserLocalEnabled = false
		cfg.PublicDirectAdvertise = ""
		cfg.NetworkMode = ""
		cfg.Gateway = gateway.Config{}
		cfg.AllowInternet = true
		cfg.AllowPrivateNet = true
		cfg.AllowLoopback = false
		cfg.AccessMode = ""
		cfg.AccessDomains = nil
		cfg.AccessCIDRs = nil
		cfg.DefaultExitID = ""
		cfg.CustomExits = nil
		cfg.ExitUpstreamID = ""
		cfg.ExitUpstream = exit.UpstreamConfig{}
		cfg.Routing = routing.Config{}
		enabled := true
		cfg.ExitEnabled = &enabled
		if cfg.RouterMaxConnections <= 0 {
			cfg.RouterMaxConnections = 64
		}
	}
	if strings.TrimSpace(cfg.ServerName) == "" {
		cfg.ServerName = cfg.ServerAddress
	}
	if cfg.PlainTCP && !cfg.AllowPlainTCP {
		return nil, errors.New("plaintext TCP transport requires explicit security.allow_plain_tcp=true (development only)")
	}
	if cfg.InsecureTLS && !cfg.AllowInsecureTLS {
		return nil, errors.New("insecure TLS verification requires explicit security.allow_insecure_tls=true or --insecure-tls (development only)")
	}
	var peerPinStore *e2ee.PeerKeyPinStore
	if strings.TrimSpace(cfg.E2EEPeerPinPath) != "" {
		var err error
		peerPinStore, err = e2ee.OpenPeerKeyPinStore(cfg.E2EEPeerPinPath)
		if err != nil {
			return nil, fmt.Errorf("open E2EE peer key pin store: %w", err)
		}
	}
	cfg.E2EEMode = strings.ToLower(strings.TrimSpace(cfg.E2EEMode))
	switch cfg.E2EEMode {
	case "":
		cfg.E2EEMode = "opportunistic"
	case "off", "opportunistic", "required":
	default:
		return nil, fmt.Errorf("unsupported E2EE mode %q", cfg.E2EEMode)
	}
	if cfg.E2EEMode == "required" {
		if cfg.PlainTCP || cfg.InsecureTLS {
			return nil, errors.New("E2EE required mode requires verified Relay TLS")
		}
		if peerPinStore == nil {
			return nil, errors.New("E2EE required mode requires a persistent E2EE peer key pin store")
		}
	}
	if cfg.Identity == nil {
		var err error
		cfg.Identity, err = deviceidentity.Generate()
		if err != nil {
			return nil, err
		}
	}
	if len(cfg.Identity.PublicKey) == 0 || len(cfg.Identity.PrivateKey) == 0 || cfg.Identity.InstallationID == "" {
		return nil, errors.New("device identity is incomplete")
	}
	if cfg.DeviceName == "" {
		cfg.DeviceName = "Relay-Agent"
	}
	cfg.Mode = strings.ToUpper(strings.TrimSpace(cfg.Mode))
	if cfg.Mode == "" {
		cfg.Mode = "CLIENT"
	}
	switch cfg.Mode {
	case "CLIENT", "EXIT", "BOTH":
	default:
		return nil, fmt.Errorf("invalid agent mode %q", cfg.Mode)
	}
	if cfg.TransportMode == "" {
		cfg.TransportMode = "auto"
	}
	switch tunnel.Mode(cfg.TransportMode) {
	case tunnel.ModeAuto, tunnel.ModeQUICOnly, tunnel.ModeTCPOnly:
	default:
		return nil, fmt.Errorf("invalid transport mode %q", cfg.TransportMode)
	}
	cfg.NetworkMode = strings.ToLower(strings.TrimSpace(cfg.NetworkMode))
	if cfg.NetworkMode != "" && cfg.NetworkMode != "divert" {
		return nil, fmt.Errorf("unsupported network mode %q", cfg.NetworkMode)
	}
	if cfg.SOCKS5Listen == "" {
		cfg.SOCKS5Listen = "127.0.0.1:1080"
	}
	if cfg.HTTPListen == "" {
		cfg.HTTPListen = "127.0.0.1:8080"
	}
	if cfg.ProxyMaxConnections <= 0 {
		cfg.ProxyMaxConnections = proxy.DefaultMaxConnections
	}
	if cfg.ProxyIdleTimeout <= 0 {
		cfg.ProxyIdleTimeout = proxy.DefaultIdleTimeout
	}
	if cfg.ProxyUDPIdleTimeout <= 0 {
		cfg.ProxyUDPIdleTimeout = proxy.DefaultIdleTimeout
	}
	if strings.TrimSpace(cfg.RDPAddress) == "" {
		cfg.RDPAddress = "127.0.0.1:3389"
	}
	cfg.P2PMode = strings.ToLower(strings.TrimSpace(cfg.P2PMode))
	if cfg.P2PMode == "" {
		cfg.P2PMode = "auto"
	}
	switch cfg.P2PMode {
	case "auto", "direct_only", "relay_only", "p2p_only":
	default:
		return nil, fmt.Errorf("invalid P2P mode %q", cfg.P2PMode)
	}
	if cfg.P2PPunchTimeout <= 0 {
		cfg.P2PPunchTimeout = 5 * time.Second
	}
	if cfg.P2PKeepalive <= 0 {
		cfg.P2PKeepalive = 10 * time.Second
	}
	if cfg.P2PIdleTimeout <= 0 {
		cfg.P2PIdleTimeout = 120 * time.Second
	}
	if cfg.P2PMaxSessions <= 0 {
		cfg.P2PMaxSessions = 4
	}
	if cfg.ConnectTimeout < 0 {
		return nil, errors.New("connect timeout must not be negative")
	}
	if cfg.ConnectTimeout == 0 {
		cfg.ConnectTimeout = 10 * time.Second
	}
	if err := routing.ValidateCustomExits(cfg.CustomExits); err != nil {
		return nil, err
	}
	if err := routing.ValidateCustomReferences(cfg.CustomExits, cfg.DefaultExitID, cfg.ExitUpstreamID, cfg.Routing.Rules, append([]string{cfg.Routing.DNSExitID, cfg.Gateway.ExitID}, routing.DNSRuleExitIDs(cfg.Routing.DNSRules)...)...); err != nil {
		return nil, err
	}
	if err := routing.ValidateSubscriptionExitReferences(cfg.CustomExits, cfg.Routing.Subscriptions); err != nil {
		return nil, err
	}
	if cfg.ExitUpstreamID != "" && !exitgroup.IsID(cfg.ExitUpstreamID) {
		item, _ := routing.FindCustomExit(cfg.CustomExits, cfg.ExitUpstreamID)
		cfg.ExitUpstream = exit.UpstreamConfig{Mode: item.Protocol, Address: item.Address, Username: item.Username, Password: item.Password}
	}
	cfg.ExitUpstream = exit.NormalizeUpstreamConfig(cfg.ExitUpstream)
	if err := exit.ValidateUpstreamConfig(cfg.ExitUpstream); err != nil {
		return nil, fmt.Errorf("invalid exit upstream: %w", err)
	}

	engine, err := routing.NewEngine(cfg.Routing)
	if err != nil {
		return nil, err
	}
	cfg.Routing = engine.Config()
	if err := gateway.Validate(cfg.Gateway); err != nil {
		return nil, err
	}
	if err := exitgroup.Validate(cfg.Routing.DeviceGroups, cfg.DefaultExitID, cfg.Gateway.ExitID, cfg.ExitUpstreamID); err != nil {
		return nil, err
	}
	cfg.DivertConfig.Mode = cfg.NetworkMode
	if err := divert.ValidateConfig(cfg.DivertConfig); err != nil {
		return nil, err
	}
	// Compile the pending exit policy even in CLIENT mode. A bad ACL is never
	// interpreted as an absent checker or deferred until after pairing.
	checker, err := acl.NewChecker(acl.Policy{
		ID: "default_exit_policy", Name: "Default Exit Policy",
		AllowInternet: cfg.AllowInternet, AllowPrivateNetwork: cfg.AllowPrivateNet,
		AllowLoopback: cfg.AllowLoopback,
		AccessMode:    acl.AccessMode(cfg.AccessMode),
		AccessHosts:   cfg.AccessDomains, AccessCIDRs: cfg.AccessCIDRs,
	})
	if err != nil {
		return nil, fmt.Errorf("invalid exit ACL: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	a := &Agent{cfg: cfg, ctx: ctx, cancel: cancel, routingEngine: engine, traffic: traffic.NewRegistry(0, 0), messages: NewMessageBuffer(defaultMessageHistorySize)}
	a.setDivertStage("disabled", nil)
	a.initPublicDirectClient()
	a.rawDialer = client.NewTunnelDialer(func() tunnel.TunnelSession {
		a.mu.RLock()
		defer a.mu.RUnlock()
		if a.closed.Load() {
			return nil
		}
		return a.readySession
	}, func() string {
		a.mu.RLock()
		defer a.mu.RUnlock()
		return a.cfg.DeviceID
	})
	a.e2eePeerPins = peerPinStore
	var verifyE2EEPeerKey func(exitDeviceID string, publicKey []byte) error
	if peerPinStore != nil {
		verifyE2EEPeerKey = func(exitDeviceID string, publicKey []byte) error {
			a.mu.RLock()
			serverID := a.serverInstanceID
			pins := a.e2eePeerPins
			a.mu.RUnlock()
			if pins == nil {
				return errors.New("E2EE peer key pin store is not configured")
			}
			return pins.VerifyOrPin(serverID, exitDeviceID, ed25519.PublicKey(publicKey))
		}
	}
	a.rawDialer.ConfigureE2EE(e2ee.Identity{
		PublicKey: ed25519.PublicKey(cfg.Identity.PublicKey), PrivateKey: ed25519.PrivateKey(cfg.Identity.PrivateKey),
	}, func(exitDeviceID string) ([]byte, bool) {
		a.mu.RLock()
		defer a.mu.RUnlock()
		for _, peer := range a.proxyExits {
			if peer.DeviceID == exitDeviceID && peer.SupportsE2EE {
				return append([]byte(nil), peer.PublicKey...), true
			}
		}
		return nil, false
	}, verifyE2EEPeerKey)
	a.rawDialer.ConfigureE2EEMode(cfg.E2EEMode)
	a.rawDialer.ConfigureDirectPolicy(cfg.P2PMode, cfg.IsP2PFallbackEnabled())
	resumeClient := cfg.IsP2PEnabled() && cfg.P2PMode != "relay_only" && cfg.P2PMode != "p2p_only" && cfg.IsP2PFallbackEnabled()
	a.rawDialer.ConfigureStreamResume(resumeClient, p2presume.DefaultReplayLimit)
	a.configureProxyPathProvider()
	a.dialer = routing.NewRoutingDialer(engine, a.rawDialer, &a.policyMu)
	a.rawDialer.ConfigureExitGroups(cfg.Routing.DeviceGroups, a.groupExitUsable)
	a.dialer.SetCustomExits(cfg.CustomExits)
	a.dialer.Traffic, a.dialer.LookupProcess = a.traffic, divert.LookupLocalProcess
	a.SelectExit(cfg.DefaultExitID)
	if (cfg.Mode == "EXIT" || cfg.Mode == "BOTH") && cfg.IsExitEnabled() {
		var handlerE2EEPublicKey ed25519.PublicKey
		var handlerE2EEPrivateKey ed25519.PrivateKey
		if !cfg.RouterMode {
			handlerE2EEPublicKey = ed25519.PublicKey(cfg.Identity.PublicKey)
			handlerE2EEPrivateKey = ed25519.PrivateKey(cfg.Identity.PrivateKey)
		}
		a.exitHandler = exit.NewHandler(exit.HandlerConfig{
			ACLChecker: checker, ConnectTimeout: cfg.ConnectTimeout, Upstream: cfg.ExitUpstream,
			UpstreamExitID: cfg.ExitUpstreamID, UpstreamDialer: a.groupUpstreamDialer(cfg.ExitUpstreamID),
			AllowBrowserNetwork: cfg.BrowserNetworkShare,
			SystemDNSAllowed:    func() bool { return !engine.FakeIPEnabled() && !engine.ProxyDNSEnabled() },
			ResumeEnabled:       cfg.IsP2PEnabled() && cfg.P2PMode != "relay_only",
			ResumeGrace:         15 * time.Second, ResumeMaxSessions: 128, ResumeReplayLimit: p2presume.DefaultReplayLimit,
			E2EEPublicKey: handlerE2EEPublicKey, E2EEPrivateKey: handlerE2EEPrivateKey,
		})
	}
	var tunnelTLS *tls.Config
	if !cfg.PlainTCP {
		tunnelTLS = &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: cfg.InsecureTLS, ServerName: cfg.ServerName, RootCAs: cfg.TLSRootCAs}
	}
	a.tunnelMgr = tunnel.NewTunnelManager(tunnel.ManagerConfig{
		ServerAddress: cfg.ServerAddress, QUICPort: cfg.QUICPort, TCPPort: cfg.TCPPort,
		Mode: tunnel.Mode(cfg.TransportMode), ConnectTimeout: cfg.ConnectTimeout,
		TLSConfig: tunnelTLS, PlainTCP: cfg.PlainTCP,
	}, a.onTunnelStateChange)

	if cfg.Mode == "CLIENT" || cfg.Mode == "BOTH" {
		guard := divert.LoopGuard{RelayHost: cfg.ServerAddress, RelayPorts: []int{cfg.QUICPort, cfg.TCPPort}}
		if cfg.IsSOCKS5Enabled() {
			guard.LocalProxy = append(guard.LocalProxy, cfg.SOCKS5Listen)
		}
		if cfg.IsHTTPEnabled() {
			guard.LocalProxy = append(guard.LocalProxy, cfg.HTTPListen)
		}
		for _, item := range cfg.CustomExits {
			guard.LocalProxy = append(guard.LocalProxy, item.Address)
		}
		a.dnsSrv, err = divert.New(divert.Options{
			Config: cfg.DivertConfig, Dialer: routing.SelectedExitDialer{Routing: a.dialer}, Guard: guard, PolicyMu: &a.policyMu,
			Traffic: a.traffic, DefaultExitID: a.rawDialer.GetDefaultExitID,
			FakeIPEnabled:         engine.FakeIPEnabled,
			ProxyDNSEnabled:       engine.ProxyDNSEnabled,
			DNSAssociationEnabled: engine.DNSAssociationEnabled,
			BlockDoHEndpoints:     engine.BlockDoHEndpoints,
			ForwardOtherDNS:       engine.ForwardOtherDNS,
			DNSExitID:             engine.DNSExitID,
			DNSRoute: func(host string) (bool, string) {
				if !engine.ProxyDNSEnabled() {
					return false, ""
				}
				p := a.dnsPolicyForHost(host)
				return p.Action == routing.DNSActionLocal, p.ExitID
			},
			DNSResolver: engine.DNSResolver,
			DNSBlocked:  engine.DNSBlocked,
			ResolveTarget: func(ctx context.Context, flow divert.Flow, d divert.Decision) (string, error) {
				host := flow.IP
				if flow.Host != "" && (flow.DomainSource == "dns" || flow.DomainSource == "fakeip" || flow.DomainSource == "network-extension") {
					host = flow.Host
				}
				return a.dialer.ResolveRuleTarget(ctx, host, routing.Decision{DNSResolver: d.DNSResolver, DNSIP: d.DNSIP, DNSExitID: d.DNSExitID, ExitID: d.ExitID})
			},
			ExchangeExitSystemDNS: a.rawDialer.ExchangeExitSystemDNS,
			DNSDirectDomains: func() []string {
				// Real-IP DNS uses the engine's unified precedence. FakeIP keeps
				// the legacy plaintext exceptions before synthetic allocation.
				if engine.ProxyDNSEnabled() {
					return nil
				}
				return engine.DNSDirectDomains()
			},
			DNSHostIP:              engine.DNSHostIP,
			DNSHostMappingsEnabled: engine.DNSHostMappingsEnabled,
			DNSUpstreams: func() []divert.DNSUpstream {
				configured := engine.DNSUpstreams()
				result := make([]divert.DNSUpstream, 0, len(configured))
				for _, upstream := range configured {
					result = append(result, divert.DNSUpstream{URL: upstream.URL, BootstrapIP: upstream.BootstrapIP})
				}
				return result
			},
			DoHBlockedIPs: engine.DoHBlockedIPs,
			ProxyReady: func() bool {
				return a.handshakeOK.Load()
			},
			LocalExitReady: a.dialer.CustomExitReady,
			RelayIPs: func() []string {
				sess := a.tunnelMgr.Session()
				if sess == nil || sess.RemoteAddr() == nil {
					return nil
				}
				host, _, err := net.SplitHostPort(sess.RemoteAddr().String())
				if err != nil {
					return nil
				}
				return []string{host}
			},
			SharedPolicy: func(flow divert.Flow) divert.Decision {
				d := engine.DecideFlow(routing.Flow{Entry: "divert", Process: flow.Process, ProcessAliases: flow.ProcessAliases, Host: flow.Host, IP: flow.IP, Port: flow.Port, Protocol: string(flow.Protocol)})
				return divert.Decision{Action: divert.Action(d.Action), ExitID: d.ExitID, Rule: d.Rule, DatagramRequired: d.DatagramRequired, HandleDirect: d.HandleDirect, DNSResolver: d.DNSResolver, DNSIP: d.DNSIP, DNSExitID: d.DNSExitID}
			},
		})
		if err != nil {
			cancel()
			_ = a.tunnelMgr.Close()
			return nil, fmt.Errorf("invalid divert configuration: %w", err)
		}
		a.dialer.ResolveDNS = a.dnsSrv.ResolveDNS
		if cfg.NetworkMode == "divert" {
			a.divertSrv = a.dnsSrv
			a.setDivertStage("waiting_relay", nil)
		}
	}
	return a, nil
}

// Serialize capture changes independently of Agent.mu: platform shutdown may
// wait for workers that still need Agent state to cancel their tunnel dials.
func (a *Agent) syncDivert() error {
	if a.divertSrv == nil {
		return nil
	}
	a.divertMu.Lock()
	defer a.divertMu.Unlock()
	a.mu.RLock()
	epoch := a.epoch
	a.mu.RUnlock()
	if a.divertEpoch != epoch {
		// Even an already-approved replacement session may have a different
		// peer IP. Rebuild the kernel bypass instead of reusing the old filter.
		a.divertSrv.Pause()
		a.divertEpoch = epoch
	}
	if !a.handshakeOK.Load() || a.closed.Load() {
		a.divertSrv.Pause()
		a.setDivertStage("waiting_relay", nil)
		return nil
	}
	if a.divertSrv.Running() {
		return nil
	}
	recovering := a.divertSrv.Diagnostics().LastError != ""
	a.setDivertStage("starting", nil)
	if err := a.divertSrv.Start(); err != nil {
		a.setDivertStage("error", err)
		log.Printf("[Agent] Transparent proxy not armed: %v", err)
		return err
	}
	a.mu.RLock()
	currentEpoch := a.epoch
	a.mu.RUnlock()
	if currentEpoch != epoch || !a.handshakeOK.Load() || a.closed.Load() {
		a.divertSrv.Pause()
		a.setDivertStage("waiting_relay", nil)
		return nil
	}
	a.setDivertStage("running", nil)
	if recovering {
		log.Printf("[Agent] Transparent proxy capture recovered")
	}
	return nil
}

func (a *Agent) onTunnelStateChange(oldState, newState tunnel.State, sess tunnel.TunnelSession) {
	log.Printf("[Agent] Tunnel state change: %s -> %s", oldState, newState)
	// A late callback from a replaced transport cannot clear the current Ready state.
	if a.tunnelMgr == nil || a.tunnelMgr.State() != newState || a.tunnelMgr.Session() != sess {
		return
	}
	a.mu.Lock()
	if a.closed.Load() || a.tunnelMgr.State() != newState || a.tunnelMgr.Session() != sess {
		a.mu.Unlock()
		return
	}
	a.epoch++
	epoch := a.epoch
	a.handshakeOK.Store(false)
	if a.divertSrv != nil {
		// TunnelManager serializes state callbacks. Capture workers may be
		// finishing a failed dial that also reports session loss to that manager;
		// wait for them outside the state callback to avoid a lock cycle.
		a.wg.Add(1)
		go func() {
			defer a.wg.Done()
			a.syncDivert()
		}()
	}
	a.readySession = nil
	a.approvedMode = ""
	oldControl := a.ctrlStream
	oldRDP := a.rdpConnections
	oldP2P := a.rdpP2P
	oldProxyP2P := a.proxyP2P
	a.ctrlStream = nil
	a.rdpConnections = nil
	a.rdpActiveTarget = ""
	a.rdpP2P = nil
	a.proxyP2P = nil
	a.rdpTargets = nil
	// Keep the last authoritative exit inventory across transient transport
	// reconnects. The UI marks it stale while disconnected, and the next
	// Welcome/heartbeat/push replaces it. Clearing here caused visible list
	// flicker and could leave startup/reconnect screens empty for a full
	// heartbeat interval.
	if newState != tunnel.StateConnected || sess == nil {
		a.mu.Unlock()
		if oldControl != nil {
			_ = oldControl.Close()
		}
		for _, conn := range oldRDP {
			_ = conn.Close()
		}
		if oldP2P != nil {
			_ = oldP2P.Close()
		}
		if oldProxyP2P != nil {
			_ = oldProxyP2P.Close()
		}
		return
	}
	cfg, handler := cloneAgentConfig(a.cfg), a.exitHandler
	a.wg.Add(1)
	a.mu.Unlock()
	if oldControl != nil {
		_ = oldControl.Close()
	}
	for _, conn := range oldRDP {
		_ = conn.Close()
	}
	if oldP2P != nil {
		_ = oldP2P.Close()
	}
	if oldProxyP2P != nil {
		_ = oldProxyP2P.Close()
	}
	go func() {
		defer a.wg.Done()
		err := a.serveSession(sess, cfg, handler, epoch)
		if err != nil && !a.closed.Load() {
			log.Printf("[Agent] Session ended: %v", err)
		}
		a.mu.Lock()
		if a.epoch == epoch && a.readySession == sess {
			a.readySession = nil
			a.ctrlStream = nil
			a.approvedMode = ""
			a.handshakeOK.Store(false)
		}
		a.mu.Unlock()
		a.tunnelMgr.MarkSessionLost(sess)
	}()
}

func (a *Agent) serveSession(sess tunnel.TunnelSession, cfg AgentConfig, handler *exit.Handler, epoch uint64) error {
	if strings.TrimSpace(cfg.IdentityID) == "" {
		return errors.New("identity id is required")
	}
	ctx, cancel := context.WithCancel(a.ctx)
	defer cancel()
	stopClose := context.AfterFunc(ctx, func() { _ = sess.Close() })
	defer stopClose()
	defer sess.Close()

	deadline := time.Now().Add(cfg.ConnectTimeout)
	openCtx, cancelOpen := context.WithDeadline(ctx, deadline)
	ctrl, err := sess.OpenStream(openCtx)
	cancelOpen()
	if err != nil {
		return fmt.Errorf("open control stream: %w", err)
	}
	ctrl = a.tunnelMgr.TrackControlStream(sess, ctrl)
	defer ctrl.Close()
	if err := ctrl.SetDeadline(deadline); err != nil {
		return err
	}
	if err := protocol.WriteStreamHeader(ctrl, &protocol.StreamHeader{
		Magic: protocol.MagicHeader, Version: protocol.CurrentVersion, Type: protocol.FrameTypeControl,
	}); err != nil {
		return fmt.Errorf("write control header: %w", err)
	}
	requested, transportCaps := buildDeviceCapabilities(cfg, handler != nil, tunnel.SupportsDatagrams(sess))
	clientNonce := make([]byte, 32)
	if _, err := rand.Read(clientNonce); err != nil {
		return fmt.Errorf("generate client nonce: %w", err)
	}
	hello := protocol.DeviceHello{
		ProtocolVersion: protocol.IdentityDeviceProtocolVersion,
		IdentityID:      strings.ToLower(strings.TrimSpace(cfg.IdentityID)),
		InstallationID:  cfg.Identity.InstallationID,
		PublicKey:       append([]byte(nil), cfg.Identity.PublicKey...),
		ClientNonce:     clientNonce, DeviceName: cfg.DeviceName, Platform: runtime.GOOS,
		Arch: runtime.GOARCH, ClientVersion: "2.0.0",
		RequestedCapabilities: requested, TransportCapabilities: transportCaps,
		BrutalUploadBPS: cfg.BrutalUploadBPS, BrutalDownloadBPS: cfg.BrutalDownloadBPS,
	}
	if err := protocol.WriteJSON(ctrl, hello); err != nil {
		return fmt.Errorf("send hello: %w", err)
	}
	var challenge protocol.AuthChallenge
	if err := protocol.ReadJSON(ctrl, &challenge); err != nil {
		return fmt.Errorf("read authentication challenge: %w", err)
	}
	if challenge.ProtocolVersion != protocol.IdentityDeviceProtocolVersion || challenge.ChallengeID == "" ||
		challenge.ServerInstanceID == "" || len(challenge.ServerNonce) != 32 || time.Now().Unix() > challenge.ExpiresAt {
		return errors.New("server returned an invalid authentication challenge")
	}
	proof := protocol.AuthProof{ChallengeID: challenge.ChallengeID, Signature: cfg.Identity.Sign(protocol.DeviceAuthPayload(hello, challenge))}
	if err := protocol.WriteJSON(ctrl, proof); err != nil {
		return fmt.Errorf("send authentication proof: %w", err)
	}
	var accepted protocol.DeviceAccepted
	if err := protocol.ReadJSON(ctrl, &accepted); err != nil {
		return fmt.Errorf("read device approval: %w", err)
	}
	a.setApprovalState(accepted.State)
	if !accepted.Success {
		return fmt.Errorf("server rejected connection: [%s] %s", accepted.ErrorCode, accepted.ErrorMessage)
	}
	if accepted.State != "approved" || accepted.DeviceID == "" {
		return errors.New("server returned an incomplete device approval")
	}
	a.tunnelMgr.RecordControlReady(sess)
	tunnel.SetPeerCapabilities(sess, accepted.TransportCapabilities)
	if accepted.BrutalUploadBPS > 0 && tunnel.UseBrutal(sess, accepted.BrutalUploadBPS, cfg.DisableLossCompensation) {
		log.Printf("[Transport] Relay QUIC upload switched to Brutal target=%d B/s", accepted.BrutalUploadBPS)
	}
	if err := ctrl.SetDeadline(time.Time{}); err != nil {
		return err
	}
	a.mu.Lock()
	if a.closed.Load() || a.epoch != epoch || a.tunnelMgr.Session() != sess {
		a.mu.Unlock()
		return errors.New("session superseded during authentication")
	}
	a.cfg.DeviceID = accepted.DeviceID
	a.serverInstanceID = challenge.ServerInstanceID
	a.identityName = accepted.IdentityName
	a.policyRevision = accepted.PolicyRevision
	a.approvedMode = modeForApprovedCapabilities(accepted.ApprovedCapabilities)
	a.approvedCapabilities = append([]string(nil), accepted.ApprovedCapabilities...)
	a.fileP2PRendezvous = accepted.P2PRendezvousAddress
	a.rdpTargets = rdpTargetsFromProtocol(accepted.RDPTargets)
	if accepted.ProxyExitRevision != 0 {
		a.proxyExitRevision = accepted.ProxyExitRevision
	}
	if accepted.ProxyExits != nil {
		a.proxyExits = proxyExitsFromProtocol(*accepted.ProxyExits)
	}
	a.ctrlStream, a.readySession = ctrl, sess
	a.handshakeOK.Store(true)
	publicDirect := a.proxyDirect
	a.mu.Unlock()
	a.rawDialer.SetE2EEServerSupported(slices.Contains(accepted.TransportCapabilities, protocol.CapabilityE2EEV1))
	if publicDirect != nil {
		publicDirect.SetBrutalProfile(accepted.BrutalUploadBPS, accepted.BrutalDownloadBPS)
	}
	if accepted.ProxyExits != nil {
		a.updatePublicDirectInventory(proxyExitsFromProtocol(*accepted.ProxyExits))
	}

	a.syncDivert()
	log.Printf("[Agent] Device approved. SessionID: %s, Heartbeat: %ds", accepted.SessionID, accepted.HeartbeatSec)

	var p2pManager *rdpp2p.Manager
	if cfg.IsRDPEnabled() && (slices.Contains(accepted.ApprovedCapabilities, protocol.CapabilityRDPClient) || slices.Contains(accepted.ApprovedCapabilities, protocol.CapabilityRDPHost)) {
		lease := time.Duration(accepted.RDPLeaseSec) * time.Second
		if lease <= 0 {
			lease = 60 * time.Second
		}
		p2pManager = rdpp2p.NewManager(ctx, func(controlCtx context.Context, message protocol.RDPControlMessage) (protocol.RDPControlMessage, error) {
			return a.sendRDPControlRequest(controlCtx, sess, message)
		}, cfg.RDPAddress, lease, accepted.RendezvousAddress)
		p2pManager.SetTargetMode(slices.Contains(accepted.ApprovedCapabilities, protocol.CapabilityRDPHost))
		if err := p2pManager.Start(); err != nil {
			log.Printf("[RDP] direct path registration unavailable, relay fallback remains active: %v", err)
			_ = p2pManager.Close()
			p2pManager = nil
		} else {
			keepManager := false
			a.mu.Lock()
			if a.epoch == epoch && a.readySession == sess {
				a.rdpP2P = p2pManager
				keepManager = true
			}
			a.mu.Unlock()
			if !keepManager {
				// The authenticated session was superseded while the local
				// listeners were starting. Nothing owns this manager in that
				// case, so close it immediately instead of leaking its listeners.
				_ = p2pManager.Close()
				p2pManager = nil
			}
		}
	}

	var proxyP2PManager *proxyp2p.Manager
	if cfg.IsP2PEnabled() && cfg.P2PMode != "relay_only" &&
		slices.Contains(accepted.TransportCapabilities, protocol.CapabilityProxyP2P) &&
		(slices.Contains(accepted.ApprovedCapabilities, protocol.CapabilityProxyClient) ||
			slices.Contains(accepted.ApprovedCapabilities, protocol.CapabilityProxyExit)) {
		lease := time.Duration(accepted.P2PLeaseSec) * time.Second
		if lease <= 0 {
			lease = 60 * time.Second
		}
		proxyP2PManager = proxyp2p.NewQUICManagerWithOptions(ctx, func(controlCtx context.Context, message protocol.P2PControlMessage) (protocol.P2PControlMessage, error) {
			return a.sendP2PControlRequest(controlCtx, sess, message)
		}, accepted.P2PRendezvousAddress, lease, proxyp2p.QUICManagerOptions{
			PunchTimeout:            cfg.P2PPunchTimeout,
			KeepAlive:               cfg.P2PKeepalive,
			IdleTimeout:             cfg.P2PIdleTimeout,
			MaxExitSessions:         cfg.P2PMaxSessions,
			PortStart:               accepted.P2PPortStart,
			PortEnd:                 accepted.P2PPortEnd,
			UPnPEnabled:             accepted.P2PUPnPEnabled && cfg.P2PUPnPAllowed != nil && *cfg.P2PUPnPAllowed,
			BrutalUploadBPS:         accepted.BrutalUploadBPS,
			BrutalDownloadBPS:       accepted.BrutalDownloadBPS,
			DisableLossCompensation: cfg.DisableLossCompensation,
		})
		keepManager := false
		a.mu.Lock()
		if a.epoch == epoch && a.readySession == sess {
			a.proxyP2P = proxyP2PManager
			keepManager = true
		}
		a.mu.Unlock()
		if !keepManager {
			_ = proxyP2PManager.Close()
			proxyP2PManager = nil
		} else if slices.Contains(accepted.ApprovedCapabilities, protocol.CapabilityProxyClient) &&
			strings.TrimSpace(cfg.DefaultExitID) != "" {
			proxyP2PManager.PrewarmClient(cfg.DefaultExitID)
		}
	}

	allowRDP := slices.Contains(accepted.ApprovedCapabilities, protocol.CapabilityRDPHost)
	allowExit := handler != nil && slices.Contains(accepted.ApprovedCapabilities, protocol.CapabilityProxyExit)
	maxConnections := accepted.MaxConnections
	if cfg.RouterMode && (maxConnections <= 0 || cfg.RouterMaxConnections < maxConnections) {
		maxConnections = cfg.RouterMaxConnections
	}
	stopPublicDirect := func() {}
	publicDirectExitEnabled := allowExit && publicDirectAllowedForMode(cfg.P2PMode)
	if publicDirectExitEnabled {
		stop, err := a.startPublicDirectExit(ctx, sess, accepted, handler, maxConnections)
		if err != nil {
			log.Printf("[PublicDirect] listener unavailable; P2P/Relay fallback remains active: %v", err)
		} else {
			stopPublicDirect = stop
		}
	}

	var workers sync.WaitGroup
	workers.Add(1)
	go func() {
		defer workers.Done()
		a.heartbeatLoop(ctx, ctrl, sess, accepted.HeartbeatSec, epoch)
	}()
	// Every approved Agent accepts server-originated message streams, including
	// CLIENT-only devices that do not expose proxy-exit or RDP services.
	workers.Add(1)
	go func() {
		defer workers.Done()
		a.acceptIncomingStreams(ctx, sess, epoch, func() *exit.Handler {
			if allowExit {
				return handler
			}
			return nil
		}(), allowRDP, cfg.RDPAddress, maxConnections, p2pManager, proxyP2PManager, &workers)
	}()
	if proxyP2PManager != nil && allowExit {
		workers.Add(1)
		go func() {
			defer workers.Done()
			a.serveProxyP2PExit(ctx, proxyP2PManager, handler, maxConnections)
		}()
	}
	select {
	case <-ctx.Done():
	case <-sess.Done():
	}
	cancel()
	stopPublicDirect()
	_ = sess.Close()
	if proxyP2PManager != nil {
		_ = proxyP2PManager.Close()
	}
	workers.Wait()
	a.clearRDPState(sess, epoch)
	a.clearProxyP2PState(sess, epoch, proxyP2PManager)
	a.clearPublicDirectState(sess, epoch)
	return nil
}

func (a *Agent) heartbeatLoop(ctx context.Context, ctrl tunnel.TunnelStream, sess tunnel.TunnelSession, heartbeatSec int, epoch uint64) {
	if heartbeatSec <= 0 {
		heartbeatSec = 15
	}
	interval := time.Duration(heartbeatSec) * time.Second
	var lastRTT time.Duration
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sess.Done():
			return
		case <-ticker.C:
			diagnostics, marshalErr := json.Marshal(a.Diagnostics())
			if marshalErr != nil {
				log.Printf("[Agent] Encode diagnostics failed: %v", marshalErr)
				diagnostics = nil
			} else if len(diagnostics) > 256*1024 {
				log.Printf("[Agent] Diagnostics snapshot omitted: %d bytes exceeds 256 KiB", len(diagnostics))
				diagnostics = nil
			}
			pong, rtt, err := tunnel.Heartbeat(ctx, ctrl, sess, interval, lastRTT, protocol.PingMessage{Timestamp: time.Now().UnixMilli(), Diagnostics: diagnostics})
			if err != nil {
				log.Printf("[Agent] Heartbeat failed: %v", err)
				_ = sess.Close()
				return
			}
			lastRTT = rtt
			if pong.RDPTargets != nil {
				a.refreshRDPTargets(sess, epoch, *pong.RDPTargets)
			}
			if pong.ProxyExits != nil {
				a.refreshProxyExits(sess, epoch, *pong.ProxyExits, pong.ProxyExitRevision)
			}
			a.mu.RLock()
			if a.epoch == epoch && a.readySession == sess {
				a.latencyMs.Store(rtt.Milliseconds())
			}
			a.mu.RUnlock()
		}
	}
}

func proxyExitSummaries(exits []protocol.ProxyExit) []ProxyExitSummary {
	result := make([]ProxyExitSummary, 0, len(exits))
	for _, exit := range exits {
		result = append(result, ProxyExitSummary{
			DeviceID:            exit.DeviceID,
			Name:                exit.Name,
			IdentityName:        exit.IdentityName,
			AuthorizationSource: exit.AuthorizationSource,
			Online:              exit.Online,
		})
	}
	return result
}

func proxyExitsFromProtocol(exits []protocol.ProxyExit) []protocol.ProxyExit {
	result := make([]protocol.ProxyExit, 0, len(exits))
	seen := make(map[string]bool, len(exits))
	for _, exit := range exits {
		exit.DeviceID = strings.TrimSpace(exit.DeviceID)
		if exit.DeviceID == "" || seen[exit.DeviceID] {
			continue
		}
		seen[exit.DeviceID] = true
		if strings.TrimSpace(exit.Name) == "" {
			exit.Name = exit.DeviceID
		}
		result = append(result, exit)
	}
	return result
}

func (a *Agent) refreshProxyExits(sess tunnel.TunnelSession, epoch uint64, exits []protocol.ProxyExit, revision uint64) {
	refreshed := proxyExitsFromProtocol(exits)
	a.mu.Lock()
	if a.epoch != epoch || a.readySession != sess {
		a.mu.Unlock()
		return
	}
	// Revision zero is the compatibility path for older servers. For versioned
	// pushes, reject only strictly older snapshots; the same revision may be
	// replayed by heartbeat as a recovery copy after a lost/corrupt push.
	if revision != 0 && a.proxyExitRevision != 0 && revision < a.proxyExitRevision {
		a.mu.Unlock()
		return
	}
	a.proxyExits = refreshed
	if revision != 0 {
		a.proxyExitRevision = revision
	}
	manager := a.proxyP2P
	a.mu.Unlock()
	if manager != nil {
		manager.ObserveExits(exits)
	}
	a.updatePublicDirectInventory(refreshed)
}

func rdpTargetsFromProtocol(targets []protocol.RDPTarget) []rdp.Target {
	result := make([]rdp.Target, 0, len(targets))
	for _, target := range targets {
		if strings.TrimSpace(target.DeviceID) == "" {
			continue
		}
		result = append(result, rdp.Target{DeviceID: target.DeviceID, Name: target.Name, Online: target.Online})
	}
	return result
}

func (a *Agent) refreshRDPTargets(sess tunnel.TunnelSession, epoch uint64, targets []protocol.RDPTarget) {
	refreshed := rdpTargetsFromProtocol(targets)
	a.mu.Lock()
	if a.epoch != epoch || a.readySession != sess {
		a.mu.Unlock()
		return
	}
	a.rdpTargets = refreshed
	var revoked []*rdp.Connection
	for id, conn := range a.rdpConnections {
		if !slices.ContainsFunc(refreshed, func(target rdp.Target) bool { return target.DeviceID == id }) {
			revoked = append(revoked, conn)
			delete(a.rdpConnections, id)
			if a.rdpActiveTarget == id {
				a.rdpActiveTarget = ""
			}
		}
	}
	a.mu.Unlock()
	for _, conn := range revoked {
		_ = conn.Close()
	}
}

// sendRDPControlRequest uses one short-lived stream per rendezvous operation.
// The heartbeat control stream remains a dedicated ping/pong channel, avoiding
// read races and preserving its framing after a timeout.
func (a *Agent) sendRDPControlRequest(ctx context.Context, sess tunnel.TunnelSession, message protocol.RDPControlMessage) (protocol.RDPControlMessage, error) {
	if sess == nil {
		return protocol.RDPControlMessage{}, errors.New("relay session is unavailable")
	}
	stream, err := sess.OpenStream(ctx)
	if err != nil {
		return protocol.RDPControlMessage{}, err
	}
	defer stream.Close()
	stopCancel := tunnel.InterruptOnCancel(ctx, stream)
	defer stopCancel()
	if deadline, ok := ctx.Deadline(); ok {
		_ = stream.SetDeadline(deadline)
	} else {
		_ = stream.SetDeadline(time.Now().Add(5 * time.Second))
	}
	if err := protocol.WriteStreamHeader(stream, &protocol.StreamHeader{Magic: protocol.MagicHeader, Version: protocol.CurrentVersion, Type: protocol.FrameTypeRDPControl, RequestID: fmt.Sprintf("rdp_ctl_%d", time.Now().UnixNano()), ExitDeviceID: message.TargetID}); err != nil {
		return protocol.RDPControlMessage{}, err
	}
	if err := protocol.WriteJSON(stream, message); err != nil {
		return protocol.RDPControlMessage{}, err
	}
	var response protocol.RDPControlMessage
	if err := protocol.ReadJSON(stream, &response); err != nil {
		return protocol.RDPControlMessage{}, err
	}
	return response, nil
}

// sendP2PControlRequest keeps proxy P2P signaling on the authenticated Relay
// session. Direct QUIC never carries authorization or rendezvous control.
func (a *Agent) sendP2PControlRequest(ctx context.Context, sess tunnel.TunnelSession, message protocol.P2PControlMessage) (protocol.P2PControlMessage, error) {
	if sess == nil {
		return protocol.P2PControlMessage{}, errors.New("relay session is unavailable")
	}
	stream, err := sess.OpenStream(ctx)
	if err != nil {
		return protocol.P2PControlMessage{}, err
	}
	defer stream.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = stream.SetDeadline(deadline)
	} else {
		_ = stream.SetDeadline(time.Now().Add(5 * time.Second))
	}
	if err := protocol.WriteStreamHeader(stream, &protocol.StreamHeader{
		Magic: protocol.MagicHeader, Version: protocol.CurrentVersion, Type: protocol.FrameTypeP2PControl,
		RequestID: fmt.Sprintf("p2p_ctl_%d", time.Now().UnixNano()), ExitDeviceID: message.ExitDeviceID,
	}); err != nil {
		return protocol.P2PControlMessage{}, err
	}
	if err := protocol.WriteJSON(stream, message); err != nil {
		return protocol.P2PControlMessage{}, err
	}
	var response protocol.P2PControlMessage
	if err := protocol.ReadJSON(stream, &response); err != nil {
		return protocol.P2PControlMessage{}, err
	}
	return response, nil
}

func (a *Agent) acceptIncomingStreams(ctx context.Context, sess tunnel.TunnelSession, epoch uint64, handler *exit.Handler, allowRDP bool, rdpAddress string, maxStreams int, p2pManager *rdpp2p.Manager, proxyP2PManager *proxyp2p.Manager, workers *sync.WaitGroup) {
	ctx = exit.WithRelayOrigin(ctx)
	if maxStreams <= 0 {
		maxStreams = 1024
	}
	var admitted atomic.Int64
	for {
		stream, err := sess.AcceptStream(ctx)
		if err != nil {
			_ = sess.Close()
			return
		}
		if admitted.Add(1) > int64(maxStreams) {
			admitted.Add(-1)
			_ = stream.Close()
			continue
		}
		_ = stream.SetDeadline(time.Now().Add(15 * time.Second))
		stopHeader := tunnel.InterruptOnCancel(ctx, stream)
		header, err := protocol.ReadStreamHeader(stream)
		stopHeader()
		if err != nil {
			admitted.Add(-1)
			_ = stream.Close()
			continue
		}
		if header.Type == protocol.FrameTypeFileDirectGrant {
			workers.Add(1)
			go func() {
				defer workers.Done()
				defer admitted.Add(-1)
				a.serveFileDirectGrant(ctx, stream, header.ClientDeviceID)
			}()
			continue
		}
		if header.Type == protocol.FrameTypeFileShareVisibility {
			workers.Add(1)
			go func() {
				defer workers.Done()
				defer admitted.Add(-1)
				defer stream.Close()
				a.mu.RLock()
				store := a.fileShareStore
				granted := slices.Contains(a.approvedCapabilities, protocol.CapabilityFilesHost)
				a.mu.RUnlock()
				visible := false
				if granted && store != nil && header.ClientDeviceID != "" {
					if shares, err := store.Visible(header.ClientDeviceID); err == nil {
						visible = len(shares) > 0
					}
				}
				_ = protocol.WriteJSON(stream, protocol.FileShareVisibilityResponse{Allowed: visible})
			}()
			continue
		}
		if header.Type == protocol.FrameTypeFileShare {
			a.mu.RLock()
			store := a.fileShareStore
			granted := slices.Contains(a.approvedCapabilities, protocol.CapabilityFilesHost)
			a.mu.RUnlock()
			if store == nil || !granted || header.ClientDeviceID == "" {
				admitted.Add(-1)
				_ = stream.Close()
				continue
			}
			workers.Add(1)
			go func() {
				defer workers.Done()
				defer admitted.Add(-1)
				store.Serve(ctx, stream, header.ClientDeviceID)
			}()
			continue
		}
		if header.Type == protocol.FrameTypePushMessage {
			workers.Add(1)
			go func() {
				defer workers.Done()
				defer admitted.Add(-1)
				defer stream.Close()
				var message protocol.PushMessage
				if err := protocol.ReadJSON(stream, &message); err != nil {
					_ = protocol.WriteJSON(stream, protocol.PushMessageReceipt{MessageID: message.ID, Received: false, Error: err.Error()})
					return
				}
				if message.ID == "" || strings.TrimSpace(message.Content) == "" {
					_ = protocol.WriteJSON(stream, protocol.PushMessageReceipt{MessageID: message.ID, Received: false, Error: "invalid message"})
					return
				}
				a.messages.Add(message)
				log.Printf("[Message] received id=%s source=%s type=%s popup=%v verification=%v",
					message.ID, message.Source, message.MessageType, message.Popup, message.VerificationCode != "")
				_ = protocol.WriteJSON(stream, protocol.PushMessageReceipt{MessageID: message.ID, Received: true})
			}()
			continue
		}
		if (header.Type == protocol.FrameTypeOpenRDP || header.Type == protocol.FrameTypeOpenRDPUDP) && allowRDP {
			workers.Add(1)
			go func() {
				defer workers.Done()
				defer admitted.Add(-1)
				if err := rdp.HandleTargetStreamWithHeader(ctx, stream, sess, rdpAddress, header); err != nil &&
					!errors.Is(err, context.Canceled) && !errors.Is(err, net.ErrClosed) && !errors.Is(err, io.EOF) {
					log.Printf("[RDP] target stream type=%d failed: %v", header.Type, err)
				}
			}()
			continue
		}
		if header.Type == protocol.FrameTypeRDPControl && p2pManager != nil {
			workers.Add(1)
			go func() {
				defer workers.Done()
				defer admitted.Add(-1)
				defer stream.Close()
				var message protocol.RDPControlMessage
				if err := protocol.ReadJSON(stream, &message); err == nil {
					p2pManager.HandleControl(message)
				}
			}()
			continue
		}
		if header.Type == protocol.FrameTypeP2PControl && proxyP2PManager != nil {
			workers.Add(1)
			go func() {
				defer workers.Done()
				defer admitted.Add(-1)
				defer stream.Close()
				var message protocol.P2PControlMessage
				if err := protocol.ReadJSON(stream, &message); err == nil {
					proxyP2PManager.HandleControl(message)
				}
			}()
			continue
		}
		if header.Type == protocol.FrameTypeResourceInventory {
			workers.Add(1)
			go func() {
				defer workers.Done()
				defer admitted.Add(-1)
				defer stream.Close()
				var inventory protocol.ResourceInventory
				if err := protocol.ReadJSON(stream, &inventory); err != nil {
					return
				}
				if inventory.ProxyExits != nil {
					a.refreshProxyExits(sess, epoch, *inventory.ProxyExits, inventory.ProxyExitRevision)
				}
			}()
			continue
		}
		if handler == nil {
			admitted.Add(-1)
			_ = stream.Close()
			continue
		}
		workers.Add(1)
		go func() {
			defer workers.Done()
			defer admitted.Add(-1)
			handler.HandleStreamWithHeader(ctx, stream, header)
		}()
	}
}

func (a *Agent) serveProxyP2PExit(ctx context.Context, manager *proxyp2p.Manager, handler *exit.Handler, maxStreams int) {
	if manager == nil || handler == nil {
		return
	}
	var sessions sync.WaitGroup
	defer sessions.Wait()
	for {
		select {
		case <-ctx.Done():
			return
		case p2pSession := <-manager.ReadySessions():
			if p2pSession == nil {
				continue
			}
			policy := p2pSession.RelayPolicy()
			if policy == nil {
				// Client-side READY sessions also arrive on this channel when the
				// Agent has BOTH grants. Only Exit-side offers carry server ACL.
				continue
			}
			direct, ok := p2pSession.Tunnel()
			if !ok || direct == nil {
				continue
			}
			clientDeviceID, exitDeviceID := p2pSession.ClientDeviceID, p2pSession.ExitDeviceID
			sessions.Add(1)
			go func() {
				defer sessions.Done()
				a.acceptProxyP2PExitSession(ctx, direct, handler, policy, clientDeviceID, exitDeviceID, maxStreams)
			}()
		}
	}
}

func (a *Agent) acceptProxyP2PExitSession(ctx context.Context, sess tunnel.TunnelSession, handler *exit.Handler, relayPolicy *acl.Policy, clientDeviceID, exitDeviceID string, maxStreams int) {
	if sess == nil || handler == nil || relayPolicy == nil || clientDeviceID == "" || exitDeviceID == "" {
		return
	}
	if maxStreams <= 0 {
		maxStreams = 1024
	}
	sem := make(chan struct{}, maxStreams)
	var workers sync.WaitGroup
	defer workers.Wait()
	boundCtx := exit.WithDirectP2POrigin(exit.BindRelayPolicy(ctx, relayPolicy), clientDeviceID, exitDeviceID)
	for {
		stream, err := sess.AcceptStream(ctx)
		if err != nil {
			return
		}
		select {
		case sem <- struct{}{}:
		default:
			_ = stream.Close()
			continue
		}
		_ = stream.SetDeadline(time.Now().Add(15 * time.Second))
		header, err := protocol.ReadStreamHeader(stream)
		if err != nil || (header.Type != protocol.FrameTypeOpenTCP &&
			header.Type != protocol.FrameTypeBrowserNetworkTCP &&
			header.Type != protocol.FrameTypeOpenUDP && header.Type != protocol.FrameTypeSpeedTest &&
			header.Type != protocol.FrameTypeExitSystemDNS && header.Type != protocol.FrameTypeSecureRelay) {
			<-sem
			_ = stream.Close()
			continue
		}
		workers.Add(1)
		go func() {
			defer workers.Done()
			defer func() { <-sem }()
			handler.HandleStreamWithHeader(boundCtx, stream, header)
		}()
	}
}

// Messages returns the newest local push-message history in receive order.
func (a *Agent) Messages(limit int) []Message {
	return a.messages.Get(limit)
}

func (a *Agent) ClearMessages() {
	a.messages.Clear()
}

func (a *Agent) RestoreMessages(messages []Message) {
	a.messages.Restore(messages)
}

func (a *Agent) SetMessageTap(tap func(Message)) {
	a.messages.SetTap(tap)
}

// Start prepares local services independently of the availability of an exit.
// Any failed startup rolls back the resources already acquired by this agent.
func (a *Agent) Start() (err error) {
	a.lifecycleMu.Lock()
	defer a.lifecycleMu.Unlock()
	if a.closed.Load() {
		return errors.New("agent closed")
	}
	a.mu.RLock()
	started, cfg := a.started, cloneAgentConfig(a.cfg)
	a.mu.RUnlock()
	if started {
		return errors.New("agent already started")
	}
	defer func() {
		if err != nil {
			_ = a.closeRuntime()
		}
	}()
	// Do not take ownership of system traffic before the Relay session is
	// authenticated. SOCKS/HTTP listeners may start immediately, while the
	// transparent interceptor is armed lazily after handshake readiness.
	getExit := func() string {
		if ptr := a.selectedExit.Load(); ptr != nil {
			return *ptr
		}
		return ""
	}
	if cfg.Mode == "CLIENT" || cfg.Mode == "BOTH" {
		if cfg.IsSOCKS5Enabled() {
			srv := socks5.NewServer(socks5.ServerConfig{ListenAddr: cfg.SOCKS5Listen, GetExitNodeID: getExit, Dialer: a.dialer,
				MaxConnections: cfg.ProxyMaxConnections, IdleTimeout: cfg.ProxyIdleTimeout, UDPIdleTimeout: cfg.ProxyUDPIdleTimeout})
			if err := srv.Start(); err != nil {
				return fmt.Errorf("failed to start SOCKS5: %w", err)
			}
			a.mu.Lock()
			a.socksServer = srv
			a.mu.Unlock()
		}
		if cfg.IsHTTPEnabled() {
			srv := httpproxy.NewServer(httpproxy.ServerConfig{ListenAddr: cfg.HTTPListen, GetExitNodeID: getExit, Dialer: a.dialer,
				MaxConnections: cfg.ProxyMaxConnections, IdleTimeout: cfg.ProxyIdleTimeout})
			if err := srv.Start(); err != nil {
				return fmt.Errorf("failed to start HTTP proxy: %w", err)
			}
			a.mu.Lock()
			a.httpServer = srv
			a.mu.Unlock()
		}
		if cfg.BrowserLocalEnabled {
			srv := newBrowserLocalProxy(cfg.BrowserLocalListen, a.dialer)
			if err := srv.Start(); err != nil {
				return fmt.Errorf("Browser Sync local bridge: %w", err)
			}
			a.mu.Lock()
			a.browserLocalServer = srv
			a.mu.Unlock()
		}
	}
	if err := a.startGateway(cfg.Gateway); err != nil {
		return err
	}
	a.mu.Lock()
	a.started = true
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		watchNetworkRecovery(a.ctx, 5*time.Second, netutil.CurrentNetworkSignature, a.tunnelMgr.WakeReconnect)
	}()
	if a.divertSrv != nil {
		// A broker/driver failure does not necessarily disconnect the Relay.
		// Reconcile capture independently of tunnel state callbacks as well.
		a.wg.Add(1)
		go func() {
			defer a.wg.Done()
			maintainDivert(a.ctx, a.syncDivert)
		}()
	}
	a.mu.Unlock()
	a.ConnectTunnel()
	return nil
}

func (a *Agent) SelectExit(exitID string) {
	a.mu.Lock()
	a.cfg.DefaultExitID = exitID
	a.selectedExit.Store(&exitID)
	a.dialer.SetDefaultExitID(exitID)
	a.mu.Unlock()
	a.ensureProxyDirectPath(exitID)
}

func (a *Agent) Status() AgentStatus {
	a.mu.RLock()
	st := AgentStatus{
		DeviceID: a.cfg.DeviceID, DeviceName: a.cfg.DeviceName,
		IdentityName: a.identityName, PolicyRevision: a.policyRevision, Mode: a.approvedMode,
		ApprovedCapabilities: append([]string(nil), a.approvedCapabilities...),
		ProxyExits:           proxyExitSummaries(a.proxyExits), ProxyExitRevision: a.proxyExitRevision,
		SOCKS5Running: a.started && a.socksServer != nil,
		HTTPRunning:   a.started && a.httpServer != nil,
		ExitRunning:   a.started && a.exitHandler != nil,
		NetworkMode:   a.cfg.NetworkMode, LatencyMs: a.latencyMs.Load(),
		NativeUDP: tunnel.NativeUDPUsage(),
	}
	sess, handler, divertSrv, proxyP2P, proxyDirect := a.readySession, a.exitHandler, a.divertSrv, a.proxyP2P, a.proxyDirect
	st.RDPSessions = make([]RDPSessionStatus, 0, len(a.rdpConnections))
	ids := make([]string, 0, len(a.rdpConnections))
	for id := range a.rdpConnections {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		conn := a.rdpConnections[id]
		udpEnabled, udpActive, udpReason := conn.UDPStatus()
		tcpPath, udpPath := conn.PathStatus()
		tcpInfo, udpInfo := conn.PathDetails()
		if udpEnabled {
			if udpActive {
				udpReason = "UDP 已建立，路径：" + udpPath
			} else if udpReason == "" {
				udpReason = "UDP 已监听，等待 RDP 客户端发起数据"
			}
		} else {
			udpPath = "disabled"
			if udpReason == "" {
				udpReason = "当前传输不提供 RDP UDP"
			}
		}
		item := RDPSessionStatus{DeviceID: id, Name: conn.Target.Name, ListenAddr: conn.ClientAddress(), HostAlias: conn.HostAlias, HostsError: conn.HostsError, UDPEnabled: udpEnabled, UDPActive: udpActive, UDPReason: udpReason, PathTCP: tcpPath, PathUDP: udpPath, PathInfoTCP: tcpInfo, PathInfoUDP: udpInfo}
		st.RDPSessions = append(st.RDPSessions, item)
		if id == a.rdpActiveTarget {
			st.RDPListenAddr, st.RDPTargetID = conn.ClientAddress(), id
			st.RDPUDPEnabled, st.RDPUDPActive, st.RDPUDPReason = udpEnabled, udpActive, udpReason
			st.RDPPathTCP, st.RDPPathUDP = tcpPath, udpPath
		}
	}
	st.Connected = a.handshakeOK.Load() && sess != nil
	a.mu.RUnlock()
	st.Gateway = a.GatewayStatus()
	if ptr := a.selectedExit.Load(); ptr != nil {
		st.SelectedExit = *ptr
	}
	if sess != nil {
		st.Transport = string(sess.Transport())
		st.TunnelDiagnostics = tunnel.DiagnoseSession(sess)
		select {
		case <-sess.Done():
			st.Connected = false
		default:
		}
	}
	if proxyDirect != nil {
		if path, ok := proxyDirect.PathStatus(st.SelectedExit); ok {
			st.DirectState = path.State
			st.DirectError = path.Error
			st.DirectEndpoint = path.Endpoint
			st.DirectFallbackCount = path.FallbackCount
			if directSession, ready := proxyDirect.ReadyForExit(st.SelectedExit); ready {
				st.DirectPath = string(protocol.ProxyPathPublicDirectQUIC)
				info := netpath.Describe(st.DirectPath, directSession.LocalAddr(), directSession.RemoteAddr())
				st.DirectPathInfo = &info
				if diagnostics := tunnel.DiagnoseSession(directSession); diagnostics != nil && diagnostics.QUIC != nil {
					st.DirectRTTMs = int64(diagnostics.QUIC.SmoothedRTTMS)
					st.DirectBytesUp = diagnostics.QUIC.BytesSent
					st.DirectBytesDown = diagnostics.QUIC.BytesReceived
					st.DirectQUIC = diagnostics.QUIC
				}
			}
		}
	}
	if proxyP2P != nil {
		st.UPnPEnabled, st.UPnPState, st.UPnPError, st.UPnPAddress = proxyP2P.UPnPStatus()
		if path, ok := proxyP2P.PathStatus(st.SelectedExit); ok {
			st.P2PState = string(path.State)
			st.P2PPath = path.Path
			if path.PathInfo.Path != "" {
				info := path.PathInfo
				st.P2PPathInfo = &info
			}
			st.P2PError = path.Error
			st.P2PFailureKind = path.FailureKind
			st.P2PRetryAfterMS = path.RetryAfterMS
			st.P2PSessionID = path.SessionID
			st.P2PExitID = path.ExitDeviceID
			st.P2PRTTMs = path.RTTMs
			st.P2PCandidateSummary = path.CandidateSummary
			st.P2PFallbackCount = path.FallbackCount
			st.P2PBytesUp = path.BytesUp
			st.P2PBytesDown = path.BytesDown
			if p2pSession, ready := proxyP2P.PeekReadyForExit(st.SelectedExit); ready {
				if diagnostics := tunnel.DiagnoseSession(p2pSession); diagnostics != nil && diagnostics.QUIC != nil {
					st.P2PQUIC = diagnostics.QUIC
				}
			}
			if st.DirectPath == "" && path.Path != "" {
				st.DirectState = string(path.State)
				st.DirectPath = path.Path
				st.DirectPathInfo = st.P2PPathInfo
				st.DirectError = path.Error
				st.DirectRTTMs = path.RTTMs
				st.DirectFallbackCount = path.FallbackCount
				st.DirectBytesUp = path.BytesUp
				st.DirectBytesDown = path.BytesDown
				if st.P2PQUIC != nil {
					st.DirectQUIC = st.P2PQUIC
				}
			}
		} else {
			st.P2PState = "IDLE"
		}
	}
	if st.P2PState != "" && st.P2PPath == "" && st.Connected {
		switch st.Transport {
		case string(tunnel.TransportQUIC):
			st.P2PPath = protocol.P2PPathRelayQUIC
		case string(tunnel.TransportTLS):
			st.P2PPath = protocol.P2PPathRelayTLS
		}
	}
	if st.DirectPath == "" && st.Connected {
		if st.DirectState == "" {
			st.DirectState = "IDLE"
		}
		switch st.Transport {
		case string(tunnel.TransportQUIC):
			st.DirectPath = string(protocol.ProxyPathRelayQUIC)
		case string(tunnel.TransportTLS):
			st.DirectPath = string(protocol.ProxyPathRelayTLS)
		}
		if st.TunnelDiagnostics != nil && st.TunnelDiagnostics.QUIC != nil {
			st.DirectRTTMs = int64(st.TunnelDiagnostics.QUIC.SmoothedRTTMS)
			st.DirectBytesUp = st.TunnelDiagnostics.QUIC.BytesSent
			st.DirectBytesDown = st.TunnelDiagnostics.QUIC.BytesReceived
		}
	}
	st.ActiveProxyPaths = a.traffic.ActivePaths(st.SelectedExit)
	if st.RDPListenAddr != "" && !st.RDPUDPEnabled {
		switch st.Transport {
		case string(tunnel.TransportTLS):
			st.RDPUDPReason = "当前隧道为 TLS/TCP；请开启 QUIC 并放通服务端 UDP 端口"
		case string(tunnel.TransportQUIC):
			if st.RDPUDPReason == "" || st.RDPUDPReason == "当前传输不提供 RDP UDP" {
				st.RDPUDPReason = "QUIC Datagram 未完成协商，已降级为仅 TCP"
			}
		}
	}
	st.DivertRunning = divertSrv != nil && divertSrv.Running()
	if stage := a.divertStage.Load(); stage != nil {
		st.DivertStage = *stage
	}
	if divertErr := a.divertError.Load(); divertErr != nil {
		st.DivertError = *divertErr
	}
	if divertSrv != nil {
		st.DivertDiagnostics = divertSrv.Diagnostics()
		st.DNSProtection = divertSrv.DNSProtectionStatus()
		if !st.DivertRunning && st.DivertStage == "running" {
			st.DivertStage = "error"
			st.DivertError = st.DivertDiagnostics.LastError
			if st.DivertError == "" {
				st.DivertError = "透明代理已停止接管，请检查诊断日志"
			}
		}
	}
	if state := a.approvalState.Load(); state != nil {
		st.ApprovalState = *state
	}
	if handler != nil {
		st.ActiveStreams += handler.ActiveStreams()
	}
	return st
}

func modeForApprovedCapabilities(capabilities []string) string {
	client := slices.Contains(capabilities, protocol.CapabilityProxyClient)
	exit := slices.Contains(capabilities, protocol.CapabilityProxyExit)
	switch {
	case client && exit:
		return "BOTH"
	case exit:
		return "EXIT"
	case client:
		return "CLIENT"
	default:
		return ""
	}
}

// ProxyExits returns the server-approved exit inventory received during the
// last authenticated session. The configured selected exit is intentionally
// kept separate so a revoked/deleted exit remains visible to the UI as a stale
// selection instead of silently changing routing behavior.
func (a *Agent) ProxyExits() []protocol.ProxyExit {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return append([]protocol.ProxyExit{}, a.proxyExits...)
}

// RDPTargets returns the server-approved target list received during the last
// authenticated session.
func (a *Agent) RDPTargets() []rdp.Target {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return append([]rdp.Target{}, a.rdpTargets...)
}

// ConnectRDP starts an independent loopback TCP/UDP listener for an approved target.
// The server remains the authority: this method only accepts IDs from the
// current server-provided target list.
func (a *Agent) ConnectRDP(targetID string, autoLaunch bool) (rdp.Target, error) {
	a.rdpConnectMu.Lock()
	defer a.rdpConnectMu.Unlock()

	a.mu.Lock()
	if a.closed.Load() || !a.handshakeOK.Load() || a.readySession == nil {
		a.mu.Unlock()
		return rdp.Target{}, errors.New("relay session is not approved")
	}
	var target rdp.Target
	for _, candidate := range a.rdpTargets {
		if candidate.DeviceID == targetID {
			target = candidate
			break
		}
	}
	if target.DeviceID == "" {
		a.mu.Unlock()
		return rdp.Target{}, errors.New("RDP target is not approved")
	}
	if !target.Online {
		a.mu.Unlock()
		return rdp.Target{}, errors.New("RDP target is offline")
	}
	if existing := a.rdpConnections[targetID]; existing != nil {
		target.ListenAddr = existing.ClientAddress()
		target.HostAlias, target.HostsError = existing.HostAlias, existing.HostsError
		a.rdpActiveTarget = targetID
		a.mu.Unlock()
		if autoLaunch {
			existing.Launch()
		}
		return target, nil
	}
	p2pManager := a.rdpP2P
	sess := a.readySession
	a.mu.Unlock()
	var directSession *rdpp2p.Session
	var err error
	if p2pManager != nil {
		directSession, err = p2pManager.StartController(a.ctx, targetID)
		if err != nil {
			log.Printf("[RDP] direct session unavailable, using relay fallback: %v", err)
			directSession = nil
		}
	}
	dialTCP := a.rawDialer.DialRDPTCP
	dialUDP := a.rawDialer.DialRDPUDP
	if directSession != nil {
		dialTCP = func(ctx context.Context, id string) (net.Conn, error) {
			if id == targetID {
				return dialRDPTCPHappy(ctx, func(directCtx context.Context) (net.Conn, error) {
					return directSession.DialTCP(directCtx)
				}, func(relayCtx context.Context) (net.Conn, error) {
					return a.rawDialer.DialRDPTCP(relayCtx, id)
				})
			}
			return a.rawDialer.DialRDPTCP(ctx, id)
		}
		dialUDP = func(ctx context.Context, id string) (net.PacketConn, error) {
			if id == targetID {
				return dialRDPUDPHappy(ctx, func(directCtx context.Context) (net.PacketConn, error) {
					return directSession.DialUDP(directCtx)
				}, func(relayCtx context.Context) (net.PacketConn, error) {
					return a.rawDialer.DialRDPUDP(relayCtx, id)
				})
			}
			return a.rawDialer.DialRDPUDP(ctx, id)
		}
	}
	conn, err := rdp.StartController(a.ctx, target, rdp.ControllerOptions{
		DialTCP: dialTCP,
		DialUDP: dialUDP,
		SupportsUDP: func() bool {
			return directSession != nil || (sess != nil && tunnel.PeerSupportsDatagrams(sess))
		},
		OnClose: func() {
			if directSession != nil {
				_ = directSession.Close()
			}
		},
	}, false)
	if err != nil {
		if directSession != nil {
			_ = directSession.Close()
		}
		return rdp.Target{}, err
	}
	// Hosts writes may require a one-time admin prompt. If permission is
	// refused, the existing loopback RDP tunnel remains fully usable.
	if alias, hostsErr := hostalias.Ensure(target.Name, targetID); hostsErr == nil {
		conn.HostAlias = alias
	} else {
		conn.HostsError = hostsErr.Error()
		log.Printf("[RDP] 无法注册设备 %s 的 hosts 别名，继续使用 127.0.0.1: %v", targetID, hostsErr)
	}
	a.mu.Lock()
	stillApproved := slices.ContainsFunc(a.rdpTargets, func(candidate rdp.Target) bool {
		return candidate.DeviceID == targetID
	})
	if a.closed.Load() || a.readySession != sess || !a.handshakeOK.Load() || !stillApproved {
		a.mu.Unlock()
		_ = conn.Close()
		if directSession != nil {
			_ = directSession.Close()
		}
		if !stillApproved {
			return rdp.Target{}, errors.New("RDP target authorization changed while connecting")
		}
		return rdp.Target{}, errors.New("relay session ended while starting RDP")
	}
	if a.rdpConnections == nil {
		a.rdpConnections = make(map[string]*rdp.Connection)
	}
	a.rdpConnections[targetID] = conn
	a.rdpActiveTarget = targetID
	a.mu.Unlock()
	if directSession != nil {
		directSession.SetOnClose(func() {
			a.mu.Lock()
			active := a.rdpConnections[targetID]
			if active != conn {
				a.mu.Unlock()
				return
			}
			delete(a.rdpConnections, targetID)
			if a.rdpActiveTarget == targetID {
				a.rdpActiveTarget = ""
			}
			a.mu.Unlock()
			// Connection.Close may trigger this callback; avoid re-entering closeOnce.
			go conn.Close()
		})
	}
	target.ListenAddr = conn.ClientAddress()
	target.HostAlias, target.HostsError = conn.HostAlias, conn.HostsError
	if autoLaunch {
		conn.Launch()
	}
	return target, nil
}

// dialRDPTCPHappy starts a direct attempt immediately and warms the existing
// relay after 300ms. The first successful authenticated path wins; the loser
// is cancelled and any late connection is closed.
func dialRDPTCPHappy(ctx context.Context, direct, relay func(context.Context) (net.Conn, error)) (net.Conn, error) {
	raceCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	defer close(done)
	defer cancel()
	type result struct {
		conn net.Conn
		err  error
	}
	directCh := make(chan result)
	relayCh := make(chan result)
	run := func(fn func(context.Context) (net.Conn, error), ch chan<- result) {
		conn, err := fn(raceCtx)
		select {
		case ch <- result{conn: conn, err: err}:
		case <-done:
			if conn != nil {
				_ = conn.Close()
			}
		}
	}
	go run(direct, directCh)
	relayStarted := false
	startRelay := func() {
		if relayStarted {
			return
		}
		relayStarted = true
		go run(relay, relayCh)
	}
	timer := time.NewTimer(300 * time.Millisecond)
	defer timer.Stop()
	var firstErr error
	directDone, relayDone := false, false
	for {
		select {
		case item := <-directCh:
			directDone = true
			if item.err == nil {
				return item.conn, nil
			}
			firstErr = item.err
			startRelay()
		case item := <-relayCh:
			relayDone = true
			if item.err == nil {
				return item.conn, nil
			}
			if firstErr == nil {
				firstErr = item.err
			}
		case <-timer.C:
			startRelay()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if directDone && relayDone {
			return nil, firstErr
		}
	}
}

func dialRDPUDPHappy(ctx context.Context, direct, relay func(context.Context) (net.PacketConn, error)) (net.PacketConn, error) {
	raceCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	defer close(done)
	defer cancel()
	type result struct {
		conn net.PacketConn
		err  error
	}
	directCh := make(chan result)
	relayCh := make(chan result)
	run := func(fn func(context.Context) (net.PacketConn, error), ch chan<- result) {
		conn, err := fn(raceCtx)
		select {
		case ch <- result{conn: conn, err: err}:
		case <-done:
			if conn != nil {
				_ = conn.Close()
			}
		}
	}
	go run(direct, directCh)
	relayStarted := false
	startRelay := func() {
		if relayStarted {
			return
		}
		relayStarted = true
		go run(relay, relayCh)
	}
	timer := time.NewTimer(300 * time.Millisecond)
	defer timer.Stop()
	var firstErr error
	directDone, relayDone := false, false
	for {
		select {
		case item := <-directCh:
			directDone = true
			if item.err == nil {
				return item.conn, nil
			}
			firstErr = item.err
			startRelay()
		case item := <-relayCh:
			relayDone = true
			if item.err == nil {
				return item.conn, nil
			}
			if firstErr == nil {
				firstErr = item.err
			}
		case <-timer.C:
			startRelay()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if directDone && relayDone {
			return nil, firstErr
		}
	}
}

// DisconnectRDPTarget stops only this device's RDP listener.
func (a *Agent) DisconnectRDPTarget(targetID string) {
	a.rdpConnectMu.Lock()
	defer a.rdpConnectMu.Unlock()
	a.mu.Lock()
	conn := a.rdpConnections[targetID]
	delete(a.rdpConnections, targetID)
	if a.rdpActiveTarget == targetID {
		a.rdpActiveTarget = ""
	}
	a.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}

// DisconnectRDP is the legacy all-sessions shutdown operation.
func (a *Agent) DisconnectRDP() {
	a.rdpConnectMu.Lock()
	defer a.rdpConnectMu.Unlock()
	a.mu.Lock()
	connections := a.rdpConnections
	a.rdpConnections = nil
	a.rdpActiveTarget = ""
	a.mu.Unlock()
	for _, conn := range connections {
		_ = conn.Close()
	}
}

func (a *Agent) clearRDPState(sess tunnel.TunnelSession, epoch uint64) {
	a.mu.Lock()
	if a.epoch != epoch || a.readySession != sess {
		a.mu.Unlock()
		return
	}
	connections := a.rdpConnections
	p2pManager := a.rdpP2P
	a.rdpConnections = nil
	a.rdpActiveTarget = ""
	a.rdpP2P = nil
	a.rdpTargets = nil
	a.mu.Unlock()
	for _, conn := range connections {
		_ = conn.Close()
	}
	if p2pManager != nil {
		_ = p2pManager.Close()
	}
}

// SetP2PPowerConstrained switches the active direct-path manager to its mobile
// battery-aware profile. Android lifecycle code can call this without
// rebuilding the Relay tunnel.
func (a *Agent) SetP2PPowerConstrained(constrained bool) {
	if a == nil {
		return
	}
	a.mu.RLock()
	manager := a.proxyP2P
	a.mu.RUnlock()
	if manager != nil {
		manager.SetPowerConstrained(constrained)
	}
}

func (a *Agent) clearProxyP2PState(sess tunnel.TunnelSession, epoch uint64, manager *proxyp2p.Manager) {
	if manager == nil {
		return
	}
	a.mu.Lock()
	if a.epoch == epoch && a.readySession == sess && a.proxyP2P == manager {
		a.proxyP2P = nil
	}
	a.mu.Unlock()
	_ = manager.Close()
}

func (a *Agent) clearPublicDirectState(sess tunnel.TunnelSession, epoch uint64) {
	if a == nil {
		return
	}
	a.mu.RLock()
	if a.epoch != epoch || a.readySession != sess {
		a.mu.RUnlock()
		return
	}
	manager := a.proxyDirect
	a.mu.RUnlock()
	if manager != nil {
		// Public Direct authorization is derived from the active Relay control
		// session. When that session ends, every direct session and cached ticket
		// must be discarded before a reconnect can authorize fresh paths.
		manager.UpdateInventory(nil)
	}
}

func (a *Agent) setApprovalState(state string) {
	copy := state
	a.approvalState.Store(&copy)
}

// Config returns an independent snapshot of fields that actually took effect.
func (a *Agent) Config() AgentConfig {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return cloneAgentConfig(a.cfg)
}

func (a *Agent) ConnectTunnel() {
	a.mu.Lock()
	if a.closed.Load() || !a.started {
		a.mu.Unlock()
		return
	}
	timeout := a.cfg.ConnectTimeout
	a.wg.Add(1)
	a.mu.Unlock()
	go func() {
		defer a.wg.Done()
		ctx, cancel := context.WithTimeout(a.ctx, timeout)
		defer cancel()
		if _, err := a.tunnelMgr.Connect(ctx); err != nil && !a.closed.Load() {
			log.Printf("[Agent] Connection to relay failed: %v", err)
		}
		a.tunnelMgr.StartAutoReconnect()
	}()
}

func (a *Agent) Close() error {
	a.lifecycleMu.Lock()
	defer a.lifecycleMu.Unlock()
	return a.closeRuntime()
}

func (a *Agent) closeRuntime() error {
	a.closeOnce.Do(func() {
		a.mu.Lock()
		a.closed.Store(true)
		a.started = false
		a.epoch++
		a.handshakeOK.Store(false)
		a.readySession = nil
		socks, httpSrv, divertSrv, ctrl, rdpConnections := a.socksServer, a.httpServer, a.divertSrv, a.ctrlStream, a.rdpConnections
		browserLocalSrv := a.browserLocalServer
		fileDirect := a.fileDirect
		a.fileDirect = nil
		rdpP2P, proxyP2P := a.rdpP2P, a.proxyP2P
		exitHandler := a.exitHandler
		a.socksServer, a.httpServer, a.ctrlStream, a.rdpConnections = nil, nil, nil, nil
		a.rdpActiveTarget = ""
		a.browserLocalServer = nil
		a.rdpP2P, a.proxyP2P, a.exitHandler = nil, nil, nil
		a.rdpTargets = nil
		a.cancel()
		a.mu.Unlock()
		if a.gatewaySrv != nil {
			_ = a.gatewaySrv.Stop()
		}
		if a.routingEngine != nil {
			a.routingEngine.Close()
		}
		var errs []error
		if socks != nil {
			errs = append(errs, socks.Close())
		}
		if httpSrv != nil {
			errs = append(errs, httpSrv.Close())
		}
		if divertSrv != nil {
			errs = append(errs, divertSrv.Close())
		}
		if a.dnsSrv != nil && a.dnsSrv != divertSrv {
			errs = append(errs, a.dnsSrv.Close())
		}
		if browserLocalSrv != nil {
			errs = append(errs, browserLocalSrv.Close())
		}
		if ctrl != nil {
			errs = append(errs, ctrl.Close())
		}
		for _, conn := range rdpConnections {
			errs = append(errs, conn.Close())
		}
		if rdpP2P != nil {
			errs = append(errs, rdpP2P.Close())
		}
		if proxyP2P != nil {
			errs = append(errs, proxyP2P.Close())
		}
		if fileDirect != nil {
			fileDirect.close()
		}
		errs = append(errs, a.closePublicDirectClient())
		if exitHandler != nil {
			errs = append(errs, exitHandler.Close())
		}
		if a.tunnelMgr != nil {
			errs = append(errs, a.tunnelMgr.Close())
		}
		a.wg.Wait()
		a.closeErr = errors.Join(errs...)
	})
	return a.closeErr
}

// RoutingSubscriptionStatuses exposes active local list counts and update errors.
func (a *Agent) RoutingSubscriptionStatuses() []routing.SubscriptionStatus {
	if a.routingEngine == nil {
		return nil
	}
	return a.routingEngine.SubscriptionStatuses()
}

// ApplyPolicies updates routing without changing the configured local exits
// or selected default. Its validation and publication share the bundle path.
func (a *Agent) ApplyPolicies(routeCfg routing.Config, divertCfg divert.Config) error {
	return a.applyPolicyBundle(routeCfg, divertCfg, nil, nil)
}

// ApplyClientConfig publishes the rules, local exits, and default selection
// as one policy generation. This is required when a single GUI save creates
// an exit and immediately references it from a rule or DNS exit selection.
// The shared Exit handler's upstream remains a startup-only setting.
func (a *Agent) ApplyClientConfig(routeCfg routing.Config, divertCfg divert.Config, items []routing.CustomExit, defaultID string, gatewayCfg ...gateway.Config) error {
	return a.applyPolicyBundle(routeCfg, divertCfg, &items, &defaultID, gatewayCfg...)
}

func (a *Agent) applyPolicyBundle(routeCfg routing.Config, divertCfg divert.Config, newExits *[]routing.CustomExit, newDefault *string, gatewayCfg ...gateway.Config) error {
	routeCfg = routing.CloneConfig(routeCfg)
	divertCfg = cloneAgentConfig(AgentConfig{DivertConfig: divertCfg}).DivertConfig
	if err := routing.ValidateConfig(routeCfg); err != nil {
		return err
	}
	if err := divert.ValidateConfig(divertCfg); err != nil {
		return err
	}
	var customSnapshot []routing.CustomExit
	if newExits != nil {
		customSnapshot = routing.CloneCustomExits(*newExits)
		if err := routing.ValidateCustomExits(customSnapshot); err != nil {
			return err
		}
	}

	a.policyMu.Lock()
	defer a.policyMu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed.Load() {
		return errors.New("agent closed")
	}
	items, defaultID := a.cfg.CustomExits, a.cfg.DefaultExitID
	if newExits != nil {
		items = customSnapshot
	}
	if newDefault != nil {
		defaultID = *newDefault
	}
	gatewayID := a.cfg.Gateway.ExitID
	if len(gatewayCfg) > 0 {
		gatewayID = gatewayCfg[0].ExitID
	}
	if err := exitgroup.Validate(routeCfg.DeviceGroups, defaultID, gatewayID, a.cfg.ExitUpstreamID); err != nil {
		return err
	}
	if err := routing.ValidateCustomReferences(items, defaultID, a.cfg.ExitUpstreamID, routeCfg.Rules, append([]string{routeCfg.DNSExitID, gatewayID}, routing.DNSRuleExitIDs(routeCfg.DNSRules)...)...); err != nil {
		return err
	}
	if err := routing.ValidateSubscriptionExitReferences(items, routeCfg.Subscriptions); err != nil {
		return err
	}
	if divertCfg.Mode != a.cfg.NetworkMode {
		return ErrRestartRequired
	}
	previousDivert := a.cfg.DivertConfig
	dnsPolicyChanged := !reflect.DeepEqual(a.cfg.Routing, routeCfg)
	updatedDivert := false
	rollbackDivert := func() {
		if updatedDivert && a.divertSrv != nil {
			if rollback := a.divertSrv.ReloadRules(previousDivert); rollback != nil {
				log.Printf("[divert] 回滚分流策略失败: %v", rollback)
			}
		}
	}
	if a.divertSrv != nil {
		if err := a.divertSrv.ReloadRules(divertCfg); err != nil {
			return err
		}
		updatedDivert = true
	}
	// Real-IP proxy DNS and FakeIP both need the fail-closed DNS/53 queue.
	// Arm it before publishing either policy; the same lock protects reload.
	oldCapture := a.cfg.Routing.FakeIPEnabled || a.cfg.Routing.ProxyDNSEnabled
	newCapture := routeCfg.FakeIPEnabled || routeCfg.ProxyDNSEnabled
	if a.divertSrv != nil && newCapture {
		if err := a.divertSrv.SyncPlatformDNSCapture(true); err != nil {
			rollbackDivert()
			return fmt.Errorf("无法启用内核 DNS 防泄漏队列，路由策略未生效: %w", err)
		}
	}
	if err := a.routingEngine.Reload(routeCfg); err != nil {
		if a.divertSrv != nil && newCapture && !oldCapture {
			if rollback := a.divertSrv.SyncPlatformDNSCapture(false); rollback != nil {
				log.Printf("[dns] 恢复原 DNS 队列模式失败: %v", rollback)
			}
		}
		rollbackDivert()
		return err
	}
	// All fallible operations have finished. New connections now see the
	// same selected exit inventory as the routing generation.
	if newExits != nil {
		a.dialer.SetCustomExits(items)
		a.cfg.CustomExits = routing.CloneCustomExits(items)
	}
	if newDefault != nil {
		a.cfg.DefaultExitID = defaultID
		a.selectedExit.Store(&defaultID)
		a.dialer.SetDefaultExitID(defaultID)
	}
	a.cfg.Routing = a.routingEngine.Config()
	if dnsPolicyChanged && a.divertSrv != nil {
		if err := a.divertSrv.RefreshDNSCache(); err != nil {
			log.Printf("[dns] DNS 策略已更新，但刷新系统 DNS 缓存失败: %v", err)
		}
	}
	a.rawDialer.ConfigureExitGroups(routeCfg.DeviceGroups, a.groupExitUsable)
	a.cfg.DivertConfig = divertCfg
	if a.divertSrv != nil && !newCapture && oldCapture {
		// Relax after publishing disabled policy. Failure leaves a stricter
		// kernel queue, and the reconciler will retry the change.
		if err := a.divertSrv.SyncPlatformDNSCapture(false); err != nil {
			log.Printf("[dns] 已关闭 DNS 接管，但恢复普通 DNS 队列失败，将自动重试: %v", err)
		}
	}
	return nil
}

// ApplyCustomExits is used by independent local-exit updates. A combined
// rules/exits save must use ApplyClientConfig instead.
func (a *Agent) ApplyCustomExits(items []routing.CustomExit) error {
	if err := routing.ValidateCustomExits(items); err != nil {
		return err
	}
	a.policyMu.Lock()
	defer a.policyMu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed.Load() {
		return errors.New("agent closed")
	}
	if err := routing.ValidateCustomReferences(items, a.cfg.DefaultExitID, a.cfg.ExitUpstreamID, a.cfg.Routing.Rules, append([]string{a.cfg.Routing.DNSExitID, a.cfg.Gateway.ExitID}, routing.DNSRuleExitIDs(a.cfg.Routing.DNSRules)...)...); err != nil {
		return err
	}
	a.dialer.SetCustomExits(items)
	a.cfg.CustomExits = routing.CloneCustomExits(items)
	return nil
}

func (a *Agent) ReloadRouting(cfg routing.Config) error {
	return a.ApplyPolicies(cfg, a.Config().DivertConfig)
}

func (a *Agent) ReloadDivert(cfg divert.Config) error {
	return a.ApplyPolicies(a.Config().Routing, cfg)
}

func cloneAgentConfig(cfg AgentConfig) AgentConfig {
	cfg.Gateway = gateway.Clone(cfg.Gateway)
	cloneBool := func(p *bool) *bool {
		if p == nil {
			return nil
		}
		value := *p
		return &value
	}
	cfg.SOCKS5Enabled, cfg.HTTPEnabled, cfg.ExitEnabled, cfg.RDPEnabled = cloneBool(cfg.SOCKS5Enabled), cloneBool(cfg.HTTPEnabled), cloneBool(cfg.ExitEnabled), cloneBool(cfg.RDPEnabled)
	cfg.P2PEnabled, cfg.P2PFallback = cloneBool(cfg.P2PEnabled), cloneBool(cfg.P2PFallback)
	cfg.AccessDomains, cfg.AccessCIDRs = slices.Clone(cfg.AccessDomains), slices.Clone(cfg.AccessCIDRs)
	cfg.Routing = routing.CloneConfig(cfg.Routing)
	cfg.CustomExits = routing.CloneCustomExits(cfg.CustomExits)
	cfg.DivertConfig.ExcludeProcesses = slices.Clone(cfg.DivertConfig.ExcludeProcesses)
	cfg.DivertConfig.Rules = slices.Clone(cfg.DivertConfig.Rules)
	for i := range cfg.DivertConfig.Rules {
		r := &cfg.DivertConfig.Rules[i]
		r.Hosts, r.CIDRs, r.Ports, r.Protocols = slices.Clone(r.Hosts), slices.Clone(r.CIDRs), slices.Clone(r.Ports), slices.Clone(r.Protocols)
	}
	return cfg
}

package config

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"relayproxy/agent/routing"
	"relayproxy/internal/proxy"
)

func TestProxyE2EEModeValidationAndPersistence(t *testing.T) {
	defaults := &AgentConfigFile{}
	if err := NormalizeAgentConfig(defaults); err != nil {
		t.Fatal(err)
	}
	if defaults.Proxy.E2EEMode != "" {
		t.Fatalf("legacy default changed: %q", defaults.Proxy.E2EEMode)
	}
	for _, mode := range []string{"off", "opportunistic", "required"} {
		cfg := CloneAgentConfig(defaults)
		cfg.Proxy.E2EEMode = mode
		if err := NormalizeAgentConfig(cfg); err != nil {
			t.Fatalf("mode %q rejected: %v", mode, err)
		}
		path := filepath.Join(t.TempDir(), "agent.yaml")
		if err := SaveAgentConfig(path, cfg); err != nil {
			t.Fatal(err)
		}
		reloaded, err := LoadAgentConfig(path)
		if err != nil || reloaded.Proxy.E2EEMode != mode {
			t.Fatalf("mode %q did not survive YAML: actual=%+v err=%v", mode, reloaded, err)
		}
	}
	for _, invalid := range []string{"invalid", "yes", "true"} {
		cfg := CloneAgentConfig(defaults)
		cfg.Proxy.E2EEMode = invalid
		if err := NormalizeAgentConfig(cfg); err == nil {
			t.Fatalf("invalid E2EE mode %q accepted", invalid)
		}
	}
	for _, scenario := range []string{"insecure_tls", "plain_tcp"} {
		cfg := CloneAgentConfig(defaults)
		cfg.Proxy.E2EEMode = "required"
		switch scenario {
		case "insecure_tls":
			cfg.Server.InsecureTLS = true
			cfg.Server.Security.AllowInsecureTLS = true
		case "plain_tcp":
			cfg.Server.TLSEnabled = BoolPtr(false)
			cfg.Server.Security.AllowPlainTCP = true
		}
		if err := NormalizeAgentConfig(cfg); err == nil {
			t.Fatalf("required E2EE accepted insecure/incompatible %s", scenario)
		}
	}
	p2pOnly := CloneAgentConfig(defaults)
	p2pOnly.Proxy.E2EEMode = "required"
	p2pOnly.P2P.Mode = "p2p_only"
	if err := NormalizeAgentConfig(p2pOnly); err != nil {
		t.Fatalf("required E2EE rejected authenticated P2P-only routing: %v", err)
	}
}

func TestProxyLimitsYAMLRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.yaml")
	if err := os.WriteFile(path, []byte("server:\n  address: relay.example.test\nproxy:\n  max_connections: 1024\n  idle_timeout_sec: 600\n  udp_idle_timeout_sec: 90\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadAgentConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveAgentConfig(path, CloneAgentConfig(cfg)); err != nil {
		t.Fatal(err)
	}
	reloaded, err := LoadAgentConfig(path)
	if err != nil || reloaded.Proxy.MaxConnections != 1024 || reloaded.Proxy.IdleTimeoutSec != 600 || reloaded.Proxy.UDPIdleTimeoutSec != 90 {
		t.Fatalf("proxy limits lost after save: %+v, %v", reloaded, err)
	}
	defaults := &AgentConfigFile{}
	if err := NormalizeAgentConfig(defaults); err != nil {
		t.Fatal(err)
	}
	if defaults.Proxy.MaxConnections != proxy.DefaultMaxConnections || defaults.Proxy.IdleTimeoutSec != 300 || defaults.Proxy.UDPIdleTimeoutSec != 300 {
		t.Fatalf("unexpected proxy defaults: %+v", defaults.Proxy)
	}
	for _, field := range []string{"connections", "tcp_idle", "udp_idle"} {
		bad := CloneAgentConfig(defaults)
		switch field {
		case "connections":
			bad.Proxy.MaxConnections = -1
		case "tcp_idle":
			bad.Proxy.IdleTimeoutSec = -1
		case "udp_idle":
			bad.Proxy.UDPIdleTimeoutSec = 86401
		}
		if err := NormalizeAgentConfig(bad); err == nil {
			t.Fatalf("accepted invalid %s", field)
		}
	}
}

func TestApplyAgentDefaultsPreservesExplicitRoutingMode(t *testing.T) {
	cfg := &AgentConfigFile{}
	cfg.Routing.Mode = routing.ModeRule
	cfg.Routing.DefaultAction = routing.ActionDirect
	cfg.Routing.Rules = nil

	applyAgentDefaults(cfg)

	if cfg.Routing.Mode != routing.ModeRule {
		t.Errorf("Mode = %q, want %q (must not be overwritten by DefaultConfig)", cfg.Routing.Mode, routing.ModeRule)
	}
	if cfg.Routing.DefaultAction != routing.ActionDirect {
		t.Errorf("DefaultAction = %q, want %q", cfg.Routing.DefaultAction, routing.ActionDirect)
	}
	if len(cfg.Routing.Rules) != 0 {
		t.Errorf("explicit fallback must not receive a default MATCH/PROXY rule")
	}
}

func TestLocalProxyListenersDefaultOffAndExplicitOptInPersists(t *testing.T) {
	cfg := &AgentConfigFile{}
	if err := NormalizeAgentConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Proxy.SOCKS5.Enabled == nil || *cfg.Proxy.SOCKS5.Enabled {
		t.Fatalf("SOCKS5 default = %v, want disabled", cfg.Proxy.SOCKS5.Enabled)
	}
	if cfg.Proxy.HTTP.Enabled == nil || *cfg.Proxy.HTTP.Enabled {
		t.Fatalf("HTTP default = %v, want disabled", cfg.Proxy.HTTP.Enabled)
	}

	cfg.Proxy.SOCKS5.Enabled = BoolPtr(true)
	cfg.Proxy.HTTP.Enabled = BoolPtr(true)
	path := filepath.Join(t.TempDir(), "agent.yaml")
	if err := SaveAgentConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	reloaded, err := LoadAgentConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Proxy.SOCKS5.Enabled == nil || !*reloaded.Proxy.SOCKS5.Enabled {
		t.Fatalf("explicit SOCKS5 enable was not persisted: %v", reloaded.Proxy.SOCKS5.Enabled)
	}
	if reloaded.Proxy.HTTP.Enabled == nil || !*reloaded.Proxy.HTTP.Enabled {
		t.Fatalf("explicit HTTP enable was not persisted: %v", reloaded.Proxy.HTTP.Enabled)
	}
}

func TestIdentityIDRequiresGeneratedLetterDigitFormat(t *testing.T) {
	if !validIdentityID("a1b2c3d4e5f6g7h8") {
		t.Fatal("valid generated identity id was rejected")
	}
	for _, value := range []string{
		"team-a", "abcdefghijklmnop", "1234567890123456", "A1b2c3d4e5f6g7h8", "a1b2c3d4e5f6g7-8",
	} {
		if validIdentityID(value) {
			t.Fatalf("invalid identity id %q was accepted", value)
		}
	}
}

func TestNormalizedDefaultsAreConcreteAndNeverPersistAsNull(t *testing.T) {
	agent := &AgentConfigFile{}
	if err := NormalizeAgentConfig(agent); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]*bool{
		"server TLS": agent.Server.TLSEnabled, "RDP": agent.RDP.Enabled,
		"P2P": agent.P2P.Enabled, "P2P fallback": agent.P2P.Fallback,
		"exit": agent.Exit.Enabled, "GUI": agent.GUI.Enabled,
		"minimize to tray": agent.GUI.MinimizeToTray, "web": agent.Web.Enabled,
	} {
		if value == nil || !*value {
			t.Errorf("%s default = %v, want concrete true", name, value)
		}
	}
	for name, value := range map[string]*bool{
		"SOCKS5": agent.Proxy.SOCKS5.Enabled,
		"HTTP":   agent.Proxy.HTTP.Enabled,
	} {
		if value == nil || *value {
			t.Errorf("%s default = %v, want concrete false", name, value)
		}
	}
	if agent.Exit.Access.Domains == nil || agent.Exit.Access.CIDRs == nil {
		t.Fatal("agent access-list defaults must be concrete empty lists")
	}
	if agent.P2P.Mode != "auto" || agent.P2P.PunchTimeoutMs != 5000 || agent.P2P.KeepaliveSec != 10 ||
		agent.P2P.IdleTimeoutSec != 120 || agent.P2P.MaxExitSessions != 4 {
		t.Fatalf("unexpected P2P defaults: %+v", agent.P2P)
	}

	agentPath := filepath.Join(t.TempDir(), "agent.yaml")
	if err := SaveAgentConfig(agentPath, agent); err != nil {
		t.Fatal(err)
	}
	agentYAML, err := os.ReadFile(agentPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(agentYAML, []byte("null")) {
		t.Fatalf("agent defaults persisted as null:\n%s", agentYAML)
	}

	server := &ServerConfig{}
	if err := NormalizeServerConfig(server); err != nil {
		t.Fatal(err)
	}
	if server.Server.TLSEnabled == nil || !*server.Server.TLSEnabled || server.RDP.Ingress.Enabled == nil || *server.RDP.Ingress.Enabled ||
		server.P2P.Enabled == nil || !*server.P2P.Enabled || server.P2P.LeaseSec != 60 || server.P2P.MaxSessionsPerDevice != 8 ||
		server.Direct.Enabled == nil || !*server.Direct.Enabled {
		t.Fatalf("unexpected concrete server defaults: tls=%v ingress=%v p2p=%+v direct=%+v", server.Server.TLSEnabled, server.RDP.Ingress.Enabled, server.P2P, server.Direct)
	}
	if server.Exit.Enabled == nil || *server.Exit.Enabled || server.Exit.AllowInternet == nil || !*server.Exit.AllowInternet ||
		server.Exit.Upstream.Mode != "direct" || server.Exit.Access.Domains == nil || server.Exit.Access.CIDRs == nil {
		t.Fatalf("unexpected server exit defaults: %+v", server.Exit)
	}
	serverPath := filepath.Join(t.TempDir(), "server.yaml")
	if err := SaveServerConfig(serverPath, server); err != nil {
		t.Fatal(err)
	}
	serverYAML, err := os.ReadFile(serverPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(serverYAML, []byte("null")) {
		t.Fatalf("server defaults persisted as null:\n%s", serverYAML)
	}
}

func TestLoadAgentConfigAcceptsUnknownLegacyFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.yaml")
	data := []byte(`server:
  address: relay.example.test
legacy_desktop:
  old_window_mode: native
proxy:
  socks5:
    enabled: true
    listen: 127.0.0.1
    port: 1080
  legacy_proxy_toggle: true
`)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadAgentConfig(path)
	if err != nil {
		t.Fatalf("legacy Agent config should remain readable: %v", err)
	}
	if cfg.Server.Address != "relay.example.test" || cfg.Proxy.SOCKS5.Port != 1080 {
		t.Fatalf("known values were not preserved: server=%q socks=%d", cfg.Server.Address, cfg.Proxy.SOCKS5.Port)
	}
}

func TestLoadAgentConfigRejectsLegacyCredentialsDespiteCompatibilityMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.yaml")
	data := []byte(`server:
  address: relay.example.test
legacy_desktop:
  old_window_mode: native
device:
  name: old-laptop
  id: old
  token: secret
`)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := LoadAgentConfig(path)
	if err == nil {
		t.Fatal("legacy device credentials must not be silently ignored")
	}
	if !strings.Contains(err.Error(), "device.id") || !strings.Contains(err.Error(), "device.token") {
		t.Fatalf("error should name the offending fields: %v", err)
	}
}

func TestLoadAgentConfigMigratesLegacyTunMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.yaml")
	if err := os.WriteFile(path, []byte("network:\n  mode: tun\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadAgentConfig(path)
	if err != nil {
		t.Fatalf("legacy tun mode should migrate instead of failing: %v", err)
	}
	if cfg.Network.Mode != "divert" {
		t.Fatalf("network.mode=%q, want divert", cfg.Network.Mode)
	}
}

func TestLoadAgentConfigStillRejectsLegacyTypeErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.yaml")
	data := []byte(`server:
  address: relay.example.test
legacy_desktop:
  old_window_mode: native
proxy:
  socks5:
    port: not-a-number
`)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadAgentConfig(path); err == nil {
		t.Fatal("compatibility mode must not hide invalid known-field types")
	}
}

func TestAgentRejectsInsecureTransportWithoutDevelopmentOptIn(t *testing.T) {
	plain := &AgentConfigFile{}
	plain.Server.TLSEnabled = BoolPtr(false)
	if err := NormalizeAgentConfig(plain); err == nil {
		t.Fatal("plaintext TCP was accepted without security.allow_plain_tcp")
	}
	insecure := &AgentConfigFile{}
	insecure.Server.InsecureTLS = true
	if err := NormalizeAgentConfig(insecure); err == nil {
		t.Fatal("insecure TLS was accepted without security.allow_insecure_tls")
	}
}

func TestAgentPlaintextForcesTCPOnlyAndClearsInsecureTLS(t *testing.T) {
	cfg := &AgentConfigFile{}
	cfg.Server.TLSEnabled = BoolPtr(false)
	cfg.Server.Security.AllowPlainTCP = true
	cfg.Server.Security.AllowInsecureTLS = true
	cfg.Server.InsecureTLS = true
	cfg.Transport.Mode = "quic_only"
	if err := NormalizeAgentConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Transport.Mode != "tcp_only" {
		t.Fatalf("plaintext transport normalized to %q, want tcp_only", cfg.Transport.Mode)
	}
	if cfg.Server.InsecureTLS {
		t.Fatal("plaintext transport retained meaningless insecure TLS setting")
	}

	path := filepath.Join(t.TempDir(), "agent.yaml")
	if err := SaveAgentConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadAgentConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Transport.Mode != "tcp_only" || loaded.Server.InsecureTLS {
		t.Fatalf("plaintext normalized config did not round-trip: transport=%q insecure=%v", loaded.Transport.Mode, loaded.Server.InsecureTLS)
	}
}

func TestAgentInsecureTLSPersistsOnlyWhenEnabled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.yaml")
	cfg := &AgentConfigFile{}
	if err := SaveAgentConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("insecure_tls")) {
		t.Fatalf("default secure TLS setting should stay omitted:\n%s", data)
	}

	cfg.Server.Security.AllowInsecureTLS = true
	cfg.Server.InsecureTLS = true
	if err := SaveAgentConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadAgentConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.Server.InsecureTLS {
		t.Fatal("enabled insecure TLS setting did not round-trip")
	}
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte("insecure_tls: true")) {
		t.Fatalf("enabled insecure TLS setting was not persisted:\n%s", data)
	}
}

func TestVerificationPopupTimeoutDefaultsAndExplicitZero(t *testing.T) {
	cfg := &AgentConfigFile{}
	if err := NormalizeAgentConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if got := cfg.VerificationPopupTimeout(); got != 15 {
		t.Fatalf("default verification popup timeout=%d, want 15", got)
	}

	zero := 0
	cfg.GUI.VerificationPopupTimeoutSec = &zero
	if err := NormalizeAgentConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if got := cfg.VerificationPopupTimeout(); got != 0 {
		t.Fatalf("explicit zero timeout=%d, want 0", got)
	}

	path := filepath.Join(t.TempDir(), "agent.yaml")
	if err := SaveAgentConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadAgentConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded.VerificationPopupTimeout(); got != 0 {
		t.Fatalf("persisted zero timeout=%d, want 0", got)
	}

	tooLarge := 3601
	loaded.GUI.VerificationPopupTimeoutSec = &tooLarge
	if err := NormalizeAgentConfig(loaded); err == nil {
		t.Fatal("verification popup timeout above 3600 accepted")
	}
}

func TestExitUpstreamDefaultsAndValidation(t *testing.T) {
	cfg := &AgentConfigFile{}
	if err := NormalizeAgentConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Exit.Upstream.Mode != "direct" {
		t.Fatalf("default exit upstream mode=%q", cfg.Exit.Upstream.Mode)
	}

	cfg.Exit.Upstream.Mode = "socks5"
	cfg.Exit.Upstream.Address = "127.0.0.1:7890"
	cfg.Exit.Upstream.Username = "user"
	cfg.Exit.Upstream.Password = "secret"
	if err := NormalizeAgentConfig(cfg); err != nil {
		t.Fatalf("valid SOCKS5 upstream rejected: %v", err)
	}

	badMode := *cfg
	badMode.Exit.Upstream.Mode = "wireguard"
	if err := NormalizeAgentConfig(&badMode); err == nil {
		t.Fatal("invalid upstream mode accepted")
	}

	badAddress := *cfg
	badAddress.Exit.Upstream.Mode = "http"
	badAddress.Exit.Upstream.Address = "proxy.example"
	if err := NormalizeAgentConfig(&badAddress); err == nil {
		t.Fatal("upstream without port accepted")
	}

	selfLoop := *cfg
	selfLoop.Proxy.SOCKS5.Enabled = BoolPtr(true)
	selfLoop.Exit.Upstream.Mode = "socks5"
	selfLoop.Exit.Upstream.Address = "127.0.0.1:1080"
	if err := NormalizeAgentConfig(&selfLoop); err == nil {
		t.Fatal("exit upstream accepted RelayProxy's own SOCKS5 listener")
	}
}

func TestRoutingEmptyListSurvivesPersistence(t *testing.T) {
	for _, action := range []routing.Action{routing.ActionReject, routing.ActionDirect} {
		t.Run(string(action), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "agent.yaml")
			cfg := &AgentConfigFile{Routing: routing.Config{Mode: routing.ModeRule, DefaultAction: action, Rules: []routing.Rule{}}}
			if err := SaveAgentConfig(path, cfg); err != nil {
				t.Fatal(err)
			}
			loaded, err := LoadAgentConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			if loaded.Routing.Mode != routing.ModeRule || loaded.Routing.DefaultAction != action || len(loaded.Routing.Rules) != 0 {
				t.Fatalf("persisted fallback changed: %+v", loaded.Routing)
			}
		})
	}
}

func TestExplicitEmptyRoutingYAMLDoesNotReceiveSampleRules(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.yaml")
	if err := os.WriteFile(path, []byte("routing:\n  rules: []\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadAgentConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Routing.Mode != routing.ModeRule || len(cfg.Routing.Rules) != 0 {
		t.Fatalf("explicit empty rules were replaced: %+v", cfg.Routing)
	}
}

func TestInvalidPoliciesCannotOverwriteConfig(t *testing.T) {
	changes := map[string]func(*AgentConfigFile){
		"access mode": func(c *AgentConfigFile) { c.Exit.Access.Mode = "typo" },
		"access CIDR": func(c *AgentConfigFile) { c.Exit.Access.CIDRs = []string{"127.0.0.1/999"} },
		"routing action": func(c *AgentConfigFile) {
			c.Routing.Rules = []routing.Rule{{Enabled: true, Action: "ACCEPT"}}
		},
		"routing port": func(c *AgentConfigFile) {
			c.Routing.Rules = []routing.Rule{{Enabled: true, Ports: []string{"443oops"}, Action: routing.ActionDirect}}
		},
		"compound CIDR": func(c *AgentConfigFile) {
			c.Routing.Rules = []routing.Rule{{Enabled: true, Processes: []string{"*"}, Targets: []string{"10.0.0.0/999"}, Action: routing.ActionDirect}}
		},
		"compound port": func(c *AgentConfigFile) {
			c.Routing.Rules = []routing.Rule{{Enabled: true, Processes: []string{"*"}, Ports: []string{"65536"}, Action: routing.ActionDirect}}
		},
		"routing default action": func(c *AgentConfigFile) { c.Routing.DefaultAction = "ACCEPT" },
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "agent.yaml")
			cfg := &AgentConfigFile{}
			if err := SaveAgentConfig(path, cfg); err != nil {
				t.Fatal(err)
			}
			before, _ := os.ReadFile(path)
			change(cfg)
			if err := SaveAgentConfig(path, cfg); err == nil {
				t.Fatal("invalid policy was saved")
			}
			after, _ := os.ReadFile(path)
			if !bytes.Equal(before, after) {
				t.Fatal("failed save changed the original file")
			}
		})
	}
}

func TestAgentLoadValidatesInactivePolicies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.yaml")
	data := "mode: CLIENT\nnetwork:\n  mode: ''\nexit:\n  enabled: false\n  access:\n    mode: allow\n    cidrs: ['127.0.0.1/999']\n"
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadAgentConfig(path); err == nil {
		t.Fatal("invalid dormant ACL was accepted")
	}
}

func TestAtomicReplacementFailureLeavesDestinationAndNoTemp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.yaml")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(path, "keep")
	if err := os.WriteFile(marker, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := SaveAgentConfig(path, &AgentConfigFile{}); err == nil {
		t.Fatal("replacing a directory unexpectedly succeeded")
	}
	data, err := os.ReadFile(marker)
	if err != nil || string(data) != "original" {
		t.Fatalf("destination damaged: %q, %v", data, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("temporary file leaked: %v, %v", entries, err)
	}
}

func TestConfigRevisionMatchesSavedBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.yaml")
	cfg := &AgentConfigFile{}
	if err := SaveAgentConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	loaded, revision, err := LoadAgentConfigWithRevision(path)
	if err != nil {
		t.Fatal(err)
	}
	if revision != AgentConfigRevision(loaded) {
		t.Fatal("saved and read revisions disagree")
	}
	data, _ := os.ReadFile(path)
	if err := os.WriteFile(path, append(data, []byte("\n# external edit\n")...), 0600); err != nil {
		t.Fatal(err)
	}
	_, edited, err := LoadAgentConfigWithRevision(path)
	if err != nil {
		t.Fatal(err)
	}
	if revision == edited {
		t.Fatal("external edit did not change revision")
	}
}

func TestRelayACLDefaultsAndExplicitPrivateAccess(t *testing.T) {
	for _, tc := range []struct {
		name, yaml        string
		internet, private bool
	}{
		{"default", "", true, false},
		{"private", "relay_acl:\n  allow_private_network: true\n", true, true},
		{"no internet", "relay_acl:\n  allow_internet: false\n", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "server.yaml")
			if err := os.WriteFile(path, []byte(tc.yaml), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadServerConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			p := cfg.RelayPolicy()
			if p.AllowInternet != tc.internet || p.AllowPrivateNetwork != tc.private || p.AllowLoopback {
				t.Fatalf("unexpected relay policy: %+v", p)
			}
		})
	}
}

func TestInvalidRelayACLRejected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.yaml")
	if err := os.WriteFile(path, []byte("relay_acl:\n  access:\n    mode: allow\n    cidrs: [bad]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadServerConfig(path); err == nil {
		t.Fatal("invalid relay ACL was accepted")
	}
}

func TestServerConfigLoadsRDPSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.yaml")
	data := `rdp:
  lease_sec: 45
  rendezvous_listen: ":3478"
  rendezvous_advertise: "relay.example.com:3478"
  ingress:
    enabled: true
    listen: "0.0.0.0:20100"
    port_start: 20100
    port_end: 20200
    source_cidrs: ["203.0.113.0/24"]
    rate_limit_per_minute: 60
`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadServerConfig(path)
	if err != nil {
		t.Fatalf("RDP server config was rejected: %v", err)
	}
	if cfg.RDP.LeaseSec != 45 || cfg.RDP.RendezvousListen != ":3478" || cfg.RDP.RendezvousAdvertise != "relay.example.com:3478" {
		t.Fatalf("RDP rendezvous settings were not loaded: %+v", cfg.RDP)
	}
	if cfg.RDP.Ingress.Enabled == nil || !*cfg.RDP.Ingress.Enabled || cfg.RDP.Ingress.Listen != "0.0.0.0:20100" {
		t.Fatalf("RDP ingress settings were not loaded: %+v", cfg.RDP.Ingress)
	}
	if len(cfg.RDP.Ingress.SourceCIDRs) != 1 || cfg.RDP.Ingress.SourceCIDRs[0] != "203.0.113.0/24" {
		t.Fatalf("RDP ingress CIDRs were not loaded: %+v", cfg.RDP.Ingress.SourceCIDRs)
	}
}

func TestApplyAgentDefaultsFillsEmptyRouting(t *testing.T) {
	cfg := &AgentConfigFile{}
	applyAgentDefaults(cfg)

	if cfg.Routing.Mode != routing.ModeGlobalProxy {
		t.Errorf("Mode = %q, want %q", cfg.Routing.Mode, routing.ModeGlobalProxy)
	}
	if cfg.Routing.DefaultAction != routing.ActionProxy {
		t.Errorf("DefaultAction = %q, want %q", cfg.Routing.DefaultAction, routing.ActionProxy)
	}
	if len(cfg.Routing.Rules) == 0 {
		t.Errorf("expected default rules")
	}
}

func TestWebManagementDefaultsAndRemoteListenAllowsEmptyToken(t *testing.T) {
	cfg := &AgentConfigFile{}
	if err := NormalizeAgentConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if !cfg.IsWebEnabled() || cfg.Web.Listen != "127.0.0.1" || cfg.Web.Port != 9090 {
		t.Fatalf("unexpected web defaults: %+v", cfg.Web)
	}
	if cfg.GUI.Theme != "system" {
		t.Fatalf("default GUI theme = %q, want system", cfg.GUI.Theme)
	}
	for _, listen := range []string{"0.0.0.0", "::", "192.168.1.10"} {
		cfg.Web.Listen = listen
		cfg.Web.Token = ""
		if err := NormalizeAgentConfig(cfg); err != nil {
			t.Fatalf("web.listen %q without token was rejected: %v", listen, err)
		}
	}
	cfg.Web.Token = strings.Repeat("t", 31)
	if err := NormalizeAgentConfig(cfg); err == nil {
		t.Fatal("short non-empty web.token was accepted")
	}
	cfg.Web.Token += "t"
	if err := NormalizeAgentConfig(cfg); err != nil {
		t.Fatalf("32-byte web.token rejected: %v", err)
	}
}

func TestAgentThemeAllowsSystem(t *testing.T) {
	cfg := &AgentConfigFile{}
	cfg.GUI.Theme = "system"
	if err := NormalizeAgentConfig(cfg); err != nil {
		t.Fatalf("system theme rejected: %v", err)
	}
}

func TestServerConfigLoadsP2PSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.yaml")
	data := `p2p:
  enabled: true
  rendezvous_listen: ":3479"
  rendezvous_advertise: "relay.example.com:3479"
  lease_sec: 45
  max_sessions_per_device: 12
`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadServerConfig(path)
	if err != nil {
		t.Fatalf("P2P server config was rejected: %v", err)
	}
	if cfg.P2P.Enabled == nil || !*cfg.P2P.Enabled || cfg.P2P.RendezvousListen != ":3479" ||
		cfg.P2P.RendezvousAdvertise != "relay.example.com:3479" || cfg.P2P.LeaseSec != 45 ||
		cfg.P2P.MaxSessionsPerDevice != 12 {
		t.Fatalf("P2P settings were not loaded: %+v", cfg.P2P)
	}
}

func TestServerConfigRejectsSharedRendezvousSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.yaml")
	data := `rdp:
  rendezvous_listen: ":3478"
p2p:
  enabled: true
  rendezvous_listen: ":3478"
`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadServerConfig(path); err == nil {
		t.Fatal("shared RDP/P2P rendezvous socket was accepted")
	}
}

func TestAgentPublicDirectAdvertiseValidateAndPersist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.yaml")
	cfg := &AgentConfigFile{}
	cfg.Direct.Public.Advertise = " exit.example.com:35820 "
	if err := SaveAgentConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadAgentConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Direct.Public.Advertise != "exit.example.com:35820" {
		t.Fatalf("public direct advertise=%q", loaded.Direct.Public.Advertise)
	}

	loaded.Direct.Public.Advertise = "exit.example.com"
	if err := ValidateAgentConfig(loaded); err == nil {
		t.Fatal("public direct advertise without port was accepted")
	}
}

func TestAgentP2PSettingsValidateAndPersist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.yaml")
	cfg := &AgentConfigFile{}
	cfg.P2P.Mode = "p2p_only"
	cfg.P2P.PunchTimeoutMs = 800
	cfg.P2P.KeepaliveSec = 15
	cfg.P2P.IdleTimeoutSec = 180
	cfg.P2P.MaxExitSessions = 6
	cfg.P2P.Enabled = BoolPtr(true)
	cfg.P2P.Fallback = BoolPtr(false)
	if err := SaveAgentConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadAgentConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.P2P.Mode != "p2p_only" || loaded.P2P.PunchTimeoutMs != 800 ||
		loaded.P2P.KeepaliveSec != 15 || loaded.P2P.IdleTimeoutSec != 180 ||
		loaded.P2P.MaxExitSessions != 6 || loaded.P2P.Fallback == nil || *loaded.P2P.Fallback {
		t.Fatalf("P2P settings changed after persistence: %+v", loaded.P2P)
	}
	directOnly := *loaded
	directOnly.P2P.Mode = "direct_only"
	if err := ValidateAgentConfig(&directOnly); err != nil {
		t.Fatalf("direct_only mode was rejected: %v", err)
	}

	for name, mutate := range map[string]func(*AgentConfigFile){
		"mode":          func(c *AgentConfigFile) { c.P2P.Mode = "magic" },
		"punch timeout": func(c *AgentConfigFile) { c.P2P.PunchTimeoutMs = 10 },
		"keepalive":     func(c *AgentConfigFile) { c.P2P.KeepaliveSec = 1 },
		"idle timeout":  func(c *AgentConfigFile) { c.P2P.IdleTimeoutSec = 5 },
		"max sessions":  func(c *AgentConfigFile) { c.P2P.MaxExitSessions = 0; c.P2P.Mode = "auto" },
	} {
		t.Run(name, func(t *testing.T) {
			bad := *loaded
			mutate(&bad)
			if name == "max sessions" {
				bad.P2P.MaxExitSessions = 33
			}
			if err := ValidateAgentConfig(&bad); err == nil {
				t.Fatalf("invalid P2P %s accepted", name)
			}
		})
	}
}

func TestServerPublicDirectPortRangeValidation(t *testing.T) {
	cfg := &ServerConfig{}
	if err := NormalizeServerConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Direct.Enabled == nil || !*cfg.Direct.Enabled {
		t.Fatalf("default Public Direct enabled=%v, want true", cfg.Direct.Enabled)
	}
	if cfg.Direct.PortStart != 0 || cfg.Direct.PortEnd != 0 {
		t.Fatalf("default Public Direct port range=%d-%d, want OS-assigned 0-0", cfg.Direct.PortStart, cfg.Direct.PortEnd)
	}

	cfg.Direct.PortStart, cfg.Direct.PortEnd = 31000, 31100
	if err := NormalizeServerConfig(cfg); err != nil {
		t.Fatalf("valid Public Direct port range rejected: %v", err)
	}

	cfg.Direct.PortStart, cfg.Direct.PortEnd = 31000, 0
	if err := NormalizeServerConfig(cfg); err == nil {
		t.Fatal("partial Public Direct port range was accepted")
	}

	cfg.Direct.PortStart, cfg.Direct.PortEnd = 31100, 31000
	if err := NormalizeServerConfig(cfg); err == nil {
		t.Fatal("reversed Public Direct port range was accepted")
	}
}

func TestServerP2PPortRangeValidation(t *testing.T) {
	cfg := &ServerConfig{}
	if err := NormalizeServerConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.P2P.PortStart != 0 || cfg.P2P.PortEnd != 0 {
		t.Fatalf("default P2P port range=%d-%d, want OS-assigned 0-0", cfg.P2P.PortStart, cfg.P2P.PortEnd)
	}
	if cfg.P2P.UPnPEnabled == nil || *cfg.P2P.UPnPEnabled {
		t.Fatalf("default P2P UPnP=%v, want disabled", cfg.P2P.UPnPEnabled)
	}

	cfg.P2P.PortStart, cfg.P2P.PortEnd = 30000, 30100
	if err := NormalizeServerConfig(cfg); err != nil {
		t.Fatalf("valid P2P port range rejected: %v", err)
	}

	cfg.P2P.PortStart, cfg.P2P.PortEnd = 30000, 0
	if err := NormalizeServerConfig(cfg); err == nil {
		t.Fatal("partial P2P port range was accepted")
	}

	cfg.P2P.PortStart, cfg.P2P.PortEnd = 30100, 30000
	if err := NormalizeServerConfig(cfg); err == nil {
		t.Fatal("reversed P2P port range was accepted")
	}
}

func TestAgentBrutalBandwidthValidateAndPersist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.yaml")
	cfg := &AgentConfigFile{}
	cfg.Transport.Bandwidth.UpMbps = 120
	cfg.Transport.Bandwidth.DownMbps = 450
	cfg.Transport.Bandwidth.DisableLossCompensation = true
	if err := SaveAgentConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadAgentConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Transport.Bandwidth.UpMbps != 120 ||
		loaded.Transport.Bandwidth.DownMbps != 450 ||
		!loaded.Transport.Bandwidth.DisableLossCompensation {
		t.Fatalf("agent Brutal bandwidth changed after persistence: %+v", loaded.Transport.Bandwidth)
	}

	loaded.Transport.Bandwidth.UpMbps = -1
	if err := ValidateAgentConfig(loaded); err == nil {
		t.Fatal("negative agent Brutal upload bandwidth was accepted")
	}
	loaded.Transport.Bandwidth.UpMbps = 1_000_001
	if err := ValidateAgentConfig(loaded); err == nil {
		t.Fatal("oversized agent Brutal upload bandwidth was accepted")
	}
}

func TestServerBrutalBandwidthValidateAndPersist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.yaml")
	cfg := &ServerConfig{}
	cfg.Tunnel.Bandwidth.UpMbps = 900
	cfg.Tunnel.Bandwidth.DownMbps = 300
	cfg.Tunnel.Bandwidth.TotalUpMbps = 480
	cfg.Tunnel.Bandwidth.TotalDownMbps = 200
	cfg.Tunnel.Bandwidth.IgnoreClientBandwidth = true
	cfg.Tunnel.Bandwidth.DisableLossCompensation = true
	if err := SaveServerConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadServerConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Tunnel.Bandwidth.UpMbps != 900 ||
		loaded.Tunnel.Bandwidth.DownMbps != 300 ||
		loaded.Tunnel.Bandwidth.TotalUpMbps != 480 ||
		loaded.Tunnel.Bandwidth.TotalDownMbps != 200 ||
		!loaded.Tunnel.Bandwidth.IgnoreClientBandwidth ||
		!loaded.Tunnel.Bandwidth.DisableLossCompensation {
		t.Fatalf("server Brutal bandwidth changed after persistence: %+v", loaded.Tunnel.Bandwidth)
	}

	loaded.Tunnel.Bandwidth.DownMbps = -1
	if err := NormalizeServerConfig(loaded); err == nil {
		t.Fatal("negative server Brutal download bandwidth was accepted")
	}
	loaded.Tunnel.Bandwidth.DownMbps = 1_000_001
	if err := NormalizeServerConfig(loaded); err == nil {
		t.Fatal("oversized server Brutal download bandwidth was accepted")
	}
	loaded.Tunnel.Bandwidth.DownMbps = 300
	for _, scenario := range []struct {
		name  string
		apply func(*ServerConfig)
	}{
		{name: "negative total up", apply: func(cfg *ServerConfig) { cfg.Tunnel.Bandwidth.TotalUpMbps = -1 }},
		{name: "oversized total down", apply: func(cfg *ServerConfig) { cfg.Tunnel.Bandwidth.TotalDownMbps = 1_000_001 }},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			copy := *loaded
			scenario.apply(&copy)
			if err := NormalizeServerConfig(&copy); err == nil {
				t.Fatal("invalid aggregate bandwidth budget was accepted")
			}
		})
	}
}

func TestAgentUPnPRequiresExplicitLocalApproval(t *testing.T) {
	var config AgentConfigFile
	applyAgentDefaults(&config)
	if config.P2P.UPnPAllowed == nil || *config.P2P.UPnPAllowed {
		t.Fatal("UPnP unexpectedly allowed by default")
	}
	config.P2P.UPnPAllowed = BoolPtr(true)
	applyAgentDefaults(&config)
	if !*config.P2P.UPnPAllowed {
		t.Fatal("explicit Agent UPnP approval was overwritten by defaults")
	}
}

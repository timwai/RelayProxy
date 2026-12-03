package app

import "testing"

func TestLocalProxyListenersAreOptIn(t *testing.T) {
	cfg := AgentConfig{}
	if cfg.IsSOCKS5Enabled() {
		t.Fatal("SOCKS5 listener must be disabled when no setting is provided")
	}
	if cfg.IsHTTPEnabled() {
		t.Fatal("HTTP listener must be disabled when no setting is provided")
	}

	enabled := true
	cfg.SOCKS5Enabled = &enabled
	cfg.HTTPEnabled = &enabled
	if !cfg.IsSOCKS5Enabled() || !cfg.IsHTTPEnabled() {
		t.Fatal("explicitly enabled local proxy listeners must remain enabled")
	}

	disabled := false
	cfg.SOCKS5Enabled = &disabled
	cfg.HTTPEnabled = &disabled
	if cfg.IsSOCKS5Enabled() || cfg.IsHTTPEnabled() {
		t.Fatal("explicitly disabled local proxy listeners must remain disabled")
	}
}

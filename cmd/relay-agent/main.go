package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"relayproxy/agent/app"
	"relayproxy/agent/bridge"
	"relayproxy/agent/divert"
	"relayproxy/agent/exit"
	"relayproxy/agent/fileshare"
	"relayproxy/agent/gateway"
	"relayproxy/agent/gui"
	"relayproxy/agent/rdp/hostalias"
	"relayproxy/agent/singleton"
	"relayproxy/agent/startup"
	"relayproxy/agent/systemproxy"
	"relayproxy/internal/config"
	"relayproxy/internal/congestion"
	"relayproxy/internal/deviceidentity"
)

// Version is stamped at build time with -ldflags "-X main.Version=x.y.z".
var Version = "1.0.0"

func startupFatal(wantGUI bool, format string, args ...any) {
	err := fmt.Errorf(format, args...)
	log.Printf("%v", err)
	if wantGUI {
		gui.ShowStartupError(err, "")
	}
	os.Exit(1)
}

func runDesktopUI(b *bridge.UIBridge, opts gui.Options) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("Wails 桌面界面初始化失败: %v", recovered)
		}
	}()
	return gui.Run(b, opts)
}

func main() {
	// The Windows GUI invokes this narrow helper through hidden ShellExecuteExW
	// with UAC consent. Handle it before parsing desktop/console flags so the
	// elevated process never starts a UI or a second Agent instance.
	if len(os.Args) == 2 && strings.HasPrefix(os.Args[1], "--_rdp-hosts-add=") {
		if err := hostalias.RunHelper(strings.TrimPrefix(os.Args[1], "--_rdp-hosts-add=")); err != nil {
			fmt.Fprintf(os.Stderr, "[RDP] hosts helper: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "install" {
		if err := runInstall(os.Args[2:], os.Stdin, os.Stdout); err != nil && !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintf(os.Stderr, "[Install] %v\n", err)
			os.Exit(1)
		}
		return
	}

	configPath := flag.String("config", "", "Path to configuration file (Windows/macOS default: ~/.relayproxy/relay-agent.yaml)")
	configDir := flag.String("config-dir", "", "Directory containing relay-agent.yaml (cannot be combined with --config)")
	serverFlag := flag.String("server", "", "Override server address")
	exitFlag := flag.String("exit", "", "Default exit node ID (omit to auto-select when exactly one exit is online)")
	socksFlag := flag.String("socks5", "", "Enable SOCKS5 and override its listen address")
	httpFlag := flag.String("http", "", "Enable HTTP proxy and override its listen address")
	insecureFlag := flag.Bool("insecure-tls", false, "DEV ONLY: skip Relay Server certificate verification")
	flag.BoolVar(insecureFlag, "insecure", false, "Deprecated alias for --insecure-tls (DEV ONLY)")

	guiFlag := flag.Bool("gui", false, "Launch the native desktop window (default when started without arguments)")
	noGuiFlag := flag.Bool("no-gui", false, "Run headless without the desktop window")
	minimizedFlag := flag.Bool("minimized", false, "Start the desktop window minimized to the system tray")
	hiddenFlag := flag.Bool("hidden", false, "Alias for --minimized (kept for existing autostart entries)")
	gatewayCleanupFlag := flag.Bool("gateway-cleanup", false, "Remove this Agent gateway kernel rules and exit (Linux; root required)")
	versionFlag := flag.Bool("version", false, "Print the version and exit")
	backgroundFlag := flag.Bool("background", false, "Run the Agent in a detached background process (headless)")
	daemonFlag := flag.Bool("daemon", false, "Alias for --background")
	shortBackgroundFlag := flag.Bool("d", false, "Alias for --background")
	backgroundLogFlag := flag.String("log-file", "", "Background log file (default: ~/.relayproxy/logs/relay-agent.log)")
	backgroundChildFlag := flag.Bool("_background-child", false, "Internal detached child process")
	startupHelperFlag := flag.String(startup.HelperFlagName(), "", "Internal Windows startup helper action")
	replacementHelperFlag := flag.String(singleton.ReplacementHelperFlagName(), "", "Internal Windows instance replacement helper")
	networkServiceFlag := flag.Bool(divert.NetworkServiceModeFlagName(), false, "Internal Windows network service mode")
	networkServiceSIDFlag := flag.String(divert.NetworkServiceSIDFlagName(), "", "Internal Windows network service allowed SID")
	networkServiceHelperFlag := flag.String(divert.NetworkServiceHelperFlagName(), "", "Internal Windows network service helper action")

	var noWebFlag bool
	flag.BoolVar(&noWebFlag, "no-web", false, "Disable the embedded web management page")
	var webPortFlag int
	flag.IntVar(&webPortFlag, "web-port", 0, "Override the web management port")
	webListenFlag := flag.String("web-listen", "", "Override the web management listen address")

	flag.Usage = func() {
		name := filepath.Base(os.Args[0])
		fmt.Fprintf(flag.CommandLine.Output(), "Usage: %s [flags]\n       %s install [flags] (interactive setup and background startup)\n\n", name, name)
		flag.PrintDefaults()
	}
	flag.Parse()
	if *gatewayCleanupFlag {
		if err := gateway.Disable(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	if *replacementHelperFlag != "" {
		if err := singleton.RunReplacementHelper(*replacementHelperFlag); err != nil {
			fmt.Fprintf(os.Stderr, "[Agent] 替换旧客户端失败: %v\n", err)
			os.Exit(1)
		}
		return
	}

	if *networkServiceFlag {
		if err := divert.RunWindowsNetworkService(*networkServiceSIDFlag); err != nil {
			log.Printf("[NetworkService] %v", err)
			os.Exit(1)
		}
		return
	}
	if *networkServiceHelperFlag != "" {
		if err := divert.RunWindowsNetworkServiceHelper(*networkServiceHelperFlag, *networkServiceSIDFlag); err != nil {
			log.Printf("[NetworkService] helper failed: %v", err)
			os.Exit(1)
		}
		return
	}

	if *startupHelperFlag != "" {
		if err := startup.RunElevatedHelper(*startupHelperFlag, "RelayProxy Agent", *configPath); err != nil {
			log.Printf("[Startup] Elevated autostart helper failed: %v", err)
			os.Exit(1)
		}
		return
	}

	if *versionFlag {
		fmt.Printf("relay-agent %s (%s/%s)\n", Version, runtime.GOOS, runtime.GOARCH)
		return
	}

	// app.init normally tees logs to stdout for interactive command-line runs.
	// Detached startup reserves stdout exclusively for the readiness handshake;
	// route the live log stream to the inherited log-file stderr instead while
	// preserving the UI in-memory log buffer.
	if *backgroundChildFlag {
		log.SetOutput(io.MultiWriter(app.GlobalLogBuffer, app.BestEffort(os.Stderr)))
	}

	// A detached launch is a separate CLI process, not a hidden desktop GUI.
	// Launch it before acquiring the instance lock; the child acquires the lock
	// itself and reports readiness only after the listeners have started.
	if *backgroundFlag || *daemonFlag || *shortBackgroundFlag {
		if *guiFlag || *minimizedFlag || *hiddenFlag {
			fmt.Fprintln(os.Stderr, "[Agent] --background cannot be combined with --gui, --minimized or --hidden")
			os.Exit(2)
		}
		if !*backgroundChildFlag {
			if err := launchBackground(os.Args[1:], *backgroundLogFlag); err != nil {
				fmt.Fprintf(os.Stderr, "[Agent] Background startup failed: %v\n", err)
				os.Exit(1)
			}
			return
		}
	}

	// A GUI restart starts the replacement process before the current process
	// exits. Wait here, before singleton acquisition, so the two instances never
	// race for the named mutex or local proxy listeners.
	gui.WaitForRestartParent()

	startMinimized := resolveStartMinimized(*minimizedFlag, *hiddenFlag)
	wantGUI := resolveGUIMode(*guiFlag, *noGuiFlag, startMinimized)
	stopStartupLog := func() {}
	if wantGUI {
		stopStartupLog = enableGUIStartupLog()
	}
	defer stopStartupLog()

	// A bare double-click or a minimized login launch can land on the
	// console-subsystem binary when the user picks relay-agent.exe instead of
	// relay-agent-gui.exe. Hide its private console before anything is printed so
	// no black window sits behind the desktop UI. detachConsole leaves an
	// inherited terminal alone.
	if wantGUI {
		detachConsole()
	}

	if !wantGUI {
		log.Println("==================================================")
		log.Printf("      RelayProxy Agent v%s Starting...", Version)
		log.Println("==================================================")
	}

	var cfgFile *config.AgentConfigFile
	var networkMode string
	// Validate configuration and finish service installation/UAC before replacing
	// an existing client. Cancelling preparation must leave that client running.
	instanceLock, err := singleton.AcquireForStartup(singleton.AgentInstanceName, func(replacing bool) error {
		var err error
		configExplicit := false
		configDirExplicit := false
		flag.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "config":
				configExplicit = true
			case "config-dir":
				configDirExplicit = true
			}
		})
		*configPath, err = resolveStartupConfigPath(*configPath, *configDir, configExplicit, configDirExplicit, os.Getenv)
		if err != nil {
			return fmt.Errorf("[Config] Failed to resolve configuration path: %w", err)
		}
		cfgFile, err = loadStartupAgentConfig(*configPath, os.Getenv)
		if err != nil {
			return fmt.Errorf("[Config] Failed to load configuration %s: %w", *configPath, err)
		}
		log.Printf("[Config] Loaded %s", *configPath)
		// Apply CLI flag overrides
		if *serverFlag != "" {
			cfgFile.Server.Address = *serverFlag
		}
		if *exitFlag != "" {
			cfgFile.Proxy.DefaultExitID = *exitFlag
		}
		flag.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "web-listen":
				cfgFile.Web.Listen = *webListenFlag
			case "web-port":
				if webPortFlag < 1 || webPortFlag > 65535 {
					err = errors.New("[Config] --web-port must be between 1 and 65535")
					return
				}
				cfgFile.Web.Port = webPortFlag
			}
		})
		if err != nil {
			return err
		}
		if noWebFlag {
			cfgFile.Web.Enabled = config.BoolPtr(false)
		}
		if err := config.NormalizeAgentConfig(cfgFile); err != nil {
			return fmt.Errorf("[Config] Invalid startup configuration: %w", err)
		}
		networkMode = cfgFile.Network.Mode
		if runtime.GOOS == "windows" && runtime.GOARCH != "amd64" && networkMode == "divert" {
			// WinDivert currently ships only x64 binaries. Keep the ARM64 Agent
			// usable with SOCKS5/HTTP instead of exiting before the UI can explain
			// why transparent interception is unavailable.
			log.Printf("[Agent] network.mode=divert is unavailable on Windows %s; starting with SOCKS5/HTTP only", runtime.GOARCH)
			networkMode = ""
		}
		if runtime.GOOS == "windows" && runtime.GOARCH == "amd64" && networkMode == "divert" {
			switch {
			case divert.PlatformServiceReady():
				log.Println("[Agent] RelayProxy Network Service is ready; transparent proxy will run without GUI elevation")
			case wantGUI && !startMinimized:
				if err := divert.EnsurePlatformService(); err != nil {
					if replacing {
						return fmt.Errorf("Network Service 准备失败，保留旧客户端并取消本次启动: %w", err)
					}
					// Keep the desktop usable after a cancelled/failed UAC prompt.
					// The saved configuration remains "divert", so the UI still
					// shows that a restart/repair is required.
					log.Printf("[Agent] RelayProxy Network Service unavailable: %v; starting without transparent interception", err)
					networkMode = ""
				}
			case startMinimized:
				// Login startup must never produce a surprise UAC prompt. The
				// service is installed once from an interactive settings change.
				log.Println("[Agent] RelayProxy Network Service is not ready; skipping transparent interception during login startup")
				networkMode = ""
			}
		}
		return nil
	})
	if err != nil {
		startupFatal(wantGUI, "[Agent] 启动客户端失败: %v", err)
	}
	defer instanceLock.Release()

	identityPath := filepath.Join(filepath.Dir(*configPath), "device-identity.json")
	deviceIdentity, err := deviceidentity.LoadOrCreate(identityPath)
	if err != nil {
		startupFatal(wantGUI, "[Identity] Failed to load or create installation identity: %v", err)
	}
	log.Printf("[Identity] Installation %s fingerprint %s", deviceIdentity.InstallationID, deviceIdentity.Fingerprint())

	socksListen := net.JoinHostPort(cfgFile.Proxy.SOCKS5.Listen, strconv.Itoa(cfgFile.Proxy.SOCKS5.Port))
	if *socksFlag != "" {
		socksListen = *socksFlag
		cfgFile.Proxy.SOCKS5.Enabled = config.BoolPtr(true)
	}

	httpListen := net.JoinHostPort(cfgFile.Proxy.HTTP.Listen, strconv.Itoa(cfgFile.Proxy.HTTP.Port))
	if *httpFlag != "" {
		httpListen = *httpFlag
		cfgFile.Proxy.HTTP.Enabled = config.BoolPtr(true)
	}

	agentCfg := app.AgentConfig{
		Identity:        deviceIdentity,
		E2EEPeerPinPath: filepath.Join(filepath.Dir(*configPath), "peer-key-pins.json"),
		IdentityID:      cfgFile.Device.IdentityID,
		DeviceName:      cfgFile.Device.Name,
		ServerAddress:   cfgFile.Server.Address,
		QUICPort:        cfgFile.Server.QUICPort,
		TCPPort:         cfgFile.Server.TCPPort,
		// The binary advertises supported capabilities; the server decides which
		// subset is granted. This is not a client-side authorization choice.
		Mode:                    "BOTH",
		TransportMode:           cfgFile.Transport.Mode,
		E2EEMode:                cfgFile.Proxy.E2EEMode,
		BrutalUploadBPS:         congestion.MbpsToBytesPerSecond(cfgFile.Transport.Bandwidth.UpMbps),
		BrutalDownloadBPS:       congestion.MbpsToBytesPerSecond(cfgFile.Transport.Bandwidth.DownMbps),
		DisableLossCompensation: cfgFile.Transport.Bandwidth.DisableLossCompensation,
		SOCKS5Enabled:           cfgFile.Proxy.SOCKS5.Enabled,
		SOCKS5Listen:            socksListen,
		HTTPEnabled:             cfgFile.Proxy.HTTP.Enabled,
		HTTPListen:              httpListen,
		ProxyMaxConnections:     cfgFile.Proxy.MaxConnections,
		ProxyIdleTimeout:        time.Duration(cfgFile.Proxy.IdleTimeoutSec) * time.Second,
		ProxyUDPIdleTimeout:     time.Duration(cfgFile.Proxy.UDPIdleTimeoutSec) * time.Second,
		DefaultExitID:           cfgFile.Proxy.DefaultExitID,
		CustomExits:             cfgFile.Proxy.CustomExits,
		ExitUpstreamID:          cfgFile.Exit.UpstreamExitID,
		BrowserNetworkShare:     cfgFile.Exit.BrowserNetworkShare,
		BrowserLocalEnabled:     cfgFile.BrowserSync.LocalProxy.Enabled,
		BrowserLocalListen:      cfgFile.BrowserSync.LocalProxy.Listen,
		ExitEnabled:             cfgFile.Exit.Enabled,
		ExitUpstream: exit.UpstreamConfig{
			Mode: cfgFile.Exit.Upstream.Mode, Address: cfgFile.Exit.Upstream.Address,
			Username: cfgFile.Exit.Upstream.Username, Password: cfgFile.Exit.Upstream.Password,
		},
		RDPEnabled:            cfgFile.RDP.Enabled,
		RDPAddress:            cfgFile.RDP.Address,
		P2PEnabled:            cfgFile.P2P.Enabled,
		P2PMode:               cfgFile.P2P.Mode,
		P2PPunchTimeout:       time.Duration(cfgFile.P2P.PunchTimeoutMs) * time.Millisecond,
		P2PKeepalive:          time.Duration(cfgFile.P2P.KeepaliveSec) * time.Second,
		P2PIdleTimeout:        time.Duration(cfgFile.P2P.IdleTimeoutSec) * time.Second,
		P2PMaxSessions:        cfgFile.P2P.MaxExitSessions,
		P2PFallback:           cfgFile.P2P.Fallback,
		P2PUPnPAllowed:        cfgFile.P2P.UPnPAllowed,
		PublicDirectAdvertise: cfgFile.Direct.Public.Advertise,
		AllowInternet:         cfgFile.Exit.AllowInternet,
		AllowPrivateNet:       cfgFile.Exit.AllowPrivateNetwork,
		AllowLoopback:         cfgFile.Exit.AllowLoopback,
		AccessMode:            cfgFile.Exit.Access.Mode,
		AccessDomains:         cfgFile.Exit.Access.Domains,
		AccessCIDRs:           cfgFile.Exit.Access.CIDRs,
		NetworkMode:           networkMode,
		DivertConfig:          cfgFile.DivertConfig(),
		Routing:               cfgFile.Routing,
		Gateway:               cfgFile.Gateway,
		InsecureTLS:           *insecureFlag || cfgFile.Server.InsecureTLS,
		PlainTCP:              !cfgFile.IsServerTLSEnabled(),
		AllowPlainTCP:         cfgFile.Server.Security.AllowPlainTCP,
		AllowInsecureTLS:      cfgFile.Server.Security.AllowInsecureTLS || *insecureFlag,
		ConnectTimeout:        10 * time.Second,
	}

	if agentCfg.PlainTCP {
		log.Println("[SECURITY] WARNING: plaintext TCP tunnel transport is enabled; development only.")
	}
	if agentCfg.InsecureTLS {
		log.Println("[SECURITY] WARNING: Relay Server certificate verification is disabled; development only.")
	}
	if agentCfg.PlainTCP && agentCfg.TransportMode != "tcp_only" {
		agentCfg.TransportMode = "tcp_only"
		log.Println("[Agent] TLS disabled: forcing transport mode to tcp_only (QUIC requires TLS)")
	}

	agent, err := app.NewAgent(agentCfg)
	if err != nil {
		startupFatal(wantGUI, "[Agent] Invalid startup settings: %v", err)
	}
	// Register the local share root before connecting so headless agents can
	// host files without requiring the desktop/Web console to be opened.
	fileStore, err := fileshare.New(*configPath)
	if err != nil {
		startupFatal(wantGUI, "[Files] Failed to prepare share storage: %v", err)
	}
	agent.SetFileShareStore(fileStore)
	if err := agent.Start(); err != nil {
		startupFatal(wantGUI, "[Agent] Failed to start agent: %v", err)
	}
	defer agent.Close()

	// Install/restore the macOS system proxy only after both local listeners
	// have started. A write-ahead journal recovers an unclean previous exit.
	var systemProxyManager *systemproxy.Manager
	if runtime.GOOS == "darwin" {
		systemProxyManager, err = systemproxy.New(*configPath)
		if err != nil {
			log.Printf("[SystemProxy] recovery journal unavailable; system proxy not enabled: %v", err)
		} else {
			defer func() {
				if e := systemProxyManager.Close(); e != nil {
					log.Printf("[SystemProxy] restore on exit: %v", e)
				}
			}()
			if e := systemProxyManager.Apply(cfgFile.SystemProxy, cfgFile.Proxy.HTTP.Port, cfgFile.Proxy.SOCKS5.Port); e != nil {
				log.Printf("[SystemProxy] system proxy not fully enabled: %v", e)
			}
		}
	}

	socksLog, httpLog := "disabled", "disabled"
	if cfgFile.Proxy.SOCKS5.Enabled != nil && *cfgFile.Proxy.SOCKS5.Enabled {
		socksLog = socksListen
	}
	if cfgFile.Proxy.HTTP.Enabled != nil && *cfgFile.Proxy.HTTP.Enabled {
		httpLog = httpListen
	}
	log.Printf("[Agent] Running with automatic server approval. SOCKS5: %s, HTTP: %s", socksLog, httpLog)

	// Initialize UIBridge (the only surface the desktop UI talks to)
	uiBridge := bridge.NewUIBridge(agent, *configPath)
	uiBridge.AttachSystemProxyManager(systemProxyManager)
	gui.Version = Version

	// The browser UI uses the same embedded page and UIBridge as the native
	// Windows window. It is enabled by default on loopback so Linux/macOS and
	// service-style launches remain fully manageable without a desktop session.
	var webServer *gui.WebServer
	if !noWebFlag && cfgFile.IsWebEnabled() {
		webServer, err = gui.StartWeb(uiBridge, gui.WebOptions{
			Listen: cfgFile.Web.Listen,
			Port:   cfgFile.Web.Port,
			Token:  cfgFile.Web.Token,
		})
		if err != nil {
			startupFatal(wantGUI, "[Web] Failed to start management page: %v", err)
		}
		log.Printf("[Web] Management page: http://%s/", webServer.Addr())
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := webServer.Close(ctx); err != nil {
				log.Printf("[Web] Failed to stop management page cleanly: %v", err)
			}
		}()
	}

	// The short-lived launcher must never report success before the Agent and
	// the optional Web server are both running. The child owns cleanup/signals.
	if *backgroundChildFlag {
		notifyBackgroundReady()
	}

	// --- Desktop window -----------------------------------------------------
	// A bare Windows/macOS desktop launch is explicit user intent. Do not let a
	// stale gui.enabled=false from an older config silently turn a GUI-subsystem
	// executable into an invisible headless process. --no-gui remains the
	// explicit way to suppress the desktop window.
	// The window owns the process lifetime: closing it (or choosing 退出 from the
	// tray) shuts the agent down. gui.Run blocks until then.
	if wantGUI {
		webURL := ""
		if webServer != nil {
			webURL = webServer.BrowserURL()
			go func() {
				<-webServer.Done()
				gui.RequestQuit()
			}()
		}
		err := runDesktopUI(uiBridge, gui.Options{
			ConfigPath:     *configPath,
			StartMinimized: startMinimized,
			MinimizeToTray: cfgFile.IsMinimizeToTray(),
			Theme:          cfgFile.GUI.Theme,
			WebURL:         webURL,
			// Keep the native window title stable for platform window lookup.
			Title: gui.DefaultWindowTitle,
		})
		switch {
		case err == nil:
			log.Println("[Agent] Desktop session ended, RelayProxy Agent cleanly stopped.")
			return
		case errors.Is(err, gui.ErrExternalUI):
			log.Println("[Agent] macOS management UI opened; continuing in background.")
		case errors.Is(err, gui.ErrUnsupported):
			log.Println("[Agent] Falling back to headless mode.")
		default:
			fallbackURL := ""
			if webServer != nil {
				fallbackURL = webServer.BrowserURL()
			}
			gui.ShowStartupError(err, fallbackURL)
			log.Printf("[Agent] Desktop UI failed: %v; continuing in headless mode", err)
		}
	}

	// --- Headless -----------------------------------------------------------
	if *backgroundChildFlag {
		log.Println("[Agent] Running in detached background mode.")
	} else {
		log.Println("[Agent] Press Ctrl+C to terminate.")
	}

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigChan)
	var webDone <-chan struct{}
	if webServer != nil {
		webDone = webServer.Done()
	}
	select {
	case sig := <-sigChan:
		log.Printf("[Agent] Received signal %v, shutting down...", sig)
	case <-webDone:
		log.Println("[Agent] Shutdown requested from the web management page.")
	}
	_ = agent.Close()
	log.Println("[Agent] RelayProxy Agent cleanly stopped.")
}

// resolveGUIMode decides between the desktop window and headless operation.
//
// Explicit flags always win. Otherwise the desktop window is chosen for the
// GUI-named binary (relay-agent-gui.exe), an explicit GUI/minimized launch, and
// a bare double-click (no arguments at all) select the desktop window; ordinary
// CLI arguments keep the process headless.
func resolveStartMinimized(minimizedFlag, hiddenFlag bool) bool {
	// Persisted GUI preferences must never hide a manual launch. Starting in the
	// tray is reserved for an explicit command-line request (used by autostart).
	return minimizedFlag || hiddenFlag
}

func resolveGUIMode(guiFlag, noGuiFlag, minimizedFlag bool) bool {
	if noGuiFlag {
		return false
	}
	if guiFlag || minimizedFlag {
		return true
	}
	if runtime.GOOS != "windows" && runtime.GOOS != "darwin" {
		return false
	}
	if len(os.Args) == 1 {
		return true
	}
	return strings.Contains(strings.ToLower(filepath.Base(os.Args[0])), "gui")
}

func defaultConfigFile() *config.AgentConfigFile {
	cfg := &config.AgentConfigFile{}
	cfg.Server.Address = "127.0.0.1"
	return cfg
}

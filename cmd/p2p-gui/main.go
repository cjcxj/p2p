package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
)

func main() {
	var (
		noBrowser       = flag.Bool("no-browser", false, "do not auto-open GUI window on startup")
		listen          = flag.String("listen", "127.0.0.1:0", "local UI listen address")
		autoConn        = flag.Bool("connect", false, "automatically connect on startup when config is valid")
		configPath      = flag.String("config", "", "config file path (default: per-user config)")
		serviceMode     = flag.Bool("service", false, "run as a Windows service (invoked by the service manager)")
		installSvcFlag  = flag.Bool("install-service", false, "install and start the Windows service (requires admin)")
		uninstallSvc    = flag.Bool("uninstall-service", false, "stop and remove the Windows service (requires admin)")
	)
	flag.Parse()

	cfgPath := *configPath
	if cfgPath == "" {
		cfgPath, _ = DefaultConfigPath()
	}

	if *installSvcFlag {
		// The service runs with its own copy of the config: keep it next to the
		// executable so it does not depend on any user profile.
		if *configPath == "" {
			exe, err := os.Executable()
			if err != nil {
				fmt.Fprintf(os.Stderr, "p2p-gui: %v\n", err)
				os.Exit(1)
			}
			cfgPath = filepath.Join(filepath.Dir(exe), "service-config.json")
			if _, err := os.Stat(cfgPath); os.IsNotExist(err) {
				if userCfg, err := DefaultConfigPath(); err == nil {
					if data, err := os.ReadFile(userCfg); err == nil {
						_ = os.WriteFile(cfgPath, data, 0o644)
					}
				}
			}
		}
		if err := installService(cfgPath); err != nil {
			fmt.Fprintf(os.Stderr, "p2p-gui: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("p2p-gui service installed and started")
		return
	}
	if *uninstallSvc {
		if err := uninstallService(); err != nil {
			fmt.Fprintf(os.Stderr, "p2p-gui: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("p2p-gui service removed")
		return
	}
	if *serviceMode || isWindowsService() {
		if err := runAsService(cfgPath); err != nil {
			fmt.Fprintf(os.Stderr, "p2p-gui service: %v\n", err)
			os.Exit(1)
		}
		return
	}

	ctrl := NewController(cfgPath)
	// Warm the TUN creation path in the background; a non-elevated GUI just
	// fails silently here.
	go ctrl.PreheatTUN()
	srv, err := NewLocalServer(ctrl, *listen, "")
	if err != nil {
		fmt.Fprintf(os.Stderr, "p2p-gui: listen %s: %v\n", *listen, err)
		os.Exit(1)
	}

	launchURL := srv.LaunchURL()
	openUI := func() {
		_, _ = OpenDesktopWindow(launchURL)
	}

	tray := StartTray(TrayCallbacks{
		OnOpen: openUI,
		OnConnect: func() {
			_ = ctrl.Connect()
		},
		OnDisconnect: func() {
			ctrl.Disconnect()
		},
		OnToggleTUN: func() {
			st := ctrl.Snapshot()
			_ = ctrl.SetTunnel(st.Tunnel == "off")
		},
		OnElevate: func() {
			if err := RelaunchAsAdmin(); err == nil {
				ctrl.Shutdown()
			}
		},
		OnQuit: func() {
			ctrl.Shutdown()
		},
	})
	ctrl.SetTray(tray)

	go func() {
		_ = srv.Serve()
	}()

	if !*noBrowser {
		openUI()
	} else {
		fmt.Printf("p2p-gui listening at %s\n", launchURL)
	}

	if *autoConn && ctrl.Snapshot().Config.IsValid() {
		_ = ctrl.Connect()
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	select {
	case <-sigCh:
		ctrl.Shutdown()
	case <-ctrl.Done():
	}
	srv.Close()
}

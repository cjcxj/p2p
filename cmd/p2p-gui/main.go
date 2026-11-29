package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	var (
		noBrowser = flag.Bool("no-browser", false, "do not auto-open GUI window on startup")
		listen    = flag.String("listen", "127.0.0.1:0", "local UI listen address")
		autoConn  = flag.Bool("connect", false, "automatically connect on startup when config is valid")
	)
	flag.Parse()

	cfgPath, _ := DefaultConfigPath()
	ctrl := NewController(cfgPath)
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

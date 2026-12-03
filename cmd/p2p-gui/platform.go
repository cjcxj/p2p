package main

import (
	"net"
	"os/exec"
)

type PlatformStatus struct {
	OS           string `json:"os"`
	Arch         string `json:"arch"`
	IsAdmin      bool   `json:"isAdmin"`
	CanElevate   bool   `json:"canElevate"`
	WintunReady  bool   `json:"wintunReady"`
	WintunPath   string `json:"wintunPath"`
	SupportsTray bool   `json:"supportsTray"`
	AppMode      string `json:"appMode"`
	// AutoStart reports whether this client is registered to start at login.
	AutoStart bool `json:"autoStart"`
}

type TrayCallbacks struct {
	OnOpen       func()
	OnConnect    func()
	OnDisconnect func()
	OnToggleTUN  func()
	OnElevate    func()
	OnQuit       func()
}

type TrayHandle interface {
	UpdateTooltip(text string)
	Close()
}

// FindInterfaceIP scans local network interfaces for an IPv4 address belonging to cidr.
func FindInterfaceIP(cidr string) string {
	_, ipnet, err := net.ParseCIDR(cidr)
	if err != nil || ipnet == nil {
		return ""
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip != nil && ipnet.Contains(ip) {
				return ip.String()
			}
		}
	}
	return ""
}

// EnsureCmdSafe exists cleanly for compile checks; platform files implement platform hooks.
var _ = (*exec.Cmd)(nil)

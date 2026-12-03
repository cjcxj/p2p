//go:build !windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
)

func ProbePlatformStatus() PlatformStatus {
	return PlatformStatus{
		OS:          runtime.GOOS,
		Arch:        runtime.GOARCH,
		IsAdmin:     os.Geteuid() == 0,
		CanElevate:  false,
		WintunReady: true,
		WintunPath:  "/dev/net/tun",
		AppMode:     "browser",
	}
}

func HideCommandWindow(cmd *exec.Cmd) {}

func autoStartEnabled() bool { return false }

func setAutoStart(enable bool) error {
	return errors.New("当前平台不支持开机自启动")
}

func RelaunchAsAdmin() error {
	return errors.New("当前平台不支持 Windows UAC 自动提权，请使用 sudo 运行")
}

func relaunchElevatedWith(args string) error {
	return errors.New("当前平台不支持 Windows UAC 自动提权")
}

func EnsureWintunDLL() (string, error) {
	return "", errors.New("仅 Windows 需要 wintun.dll")
}

func OpenDesktopWindow(targetURL string) (string, error) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", targetURL)
	default:
		cmd = exec.Command("xdg-open", targetURL)
	}
	if err := cmd.Start(); err != nil {
		return "headless", err
	}
	return "browser", nil
}

type noopTray struct{}

func (noopTray) UpdateTooltip(string) {}
func (noopTray) Close()               {}

func StartTray(TrayCallbacks) TrayHandle {
	return noopTray{}
}

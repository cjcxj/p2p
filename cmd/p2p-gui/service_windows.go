//go:build windows

package main

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

const serviceName = "p2p-gui"

// meshService adapts the controller to the Windows service protocol: no UI, no
// tray, no HTTP server -- just the mesh session (and the TUN it may open, which
// LocalSystem is allowed to do without anyone logged in).
type meshService struct {
	ctrl *Controller
}

func (m *meshService) Execute(args []string, r <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	changes <- svc.Status{State: svc.StartPending}
	// Warm the TUN path in the background while the session connects: the
	// first CreateTUN after boot loads the wintun driver (several seconds).
	go m.ctrl.PreheatTUN()
	if m.ctrl.Snapshot().Config.IsValid() {
		go func() { _ = m.ctrl.Connect() }()
	}
	changes <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	for c := range r {
		switch c.Cmd {
		case svc.Stop, svc.Shutdown:
			changes <- svc.Status{State: svc.StopPending}
			m.ctrl.Shutdown()
			return false, 0
		case svc.Interrogate:
			changes <- c.CurrentStatus
		}
	}
	return false, 0
}

func isWindowsService() bool {
	ok, err := svc.IsWindowsService()
	return err == nil && ok
}

// runAsService is the SCM entry point. Logs go next to the service config so an
// operator can see what happened without a console.
func runAsService(cfgPath string) error {
	logPath := filepath.Join(filepath.Dir(cfgPath), "p2p-gui-service.log")
	ctrl := NewController(cfgPath)
	_ = ctrl.SetLogFile(logPath)
	return svc.Run(serviceName, &meshService{ctrl: ctrl})
}

func serviceInstalled() bool {
	m, err := mgr.Connect()
	if err != nil {
		return false
	}
	defer m.Disconnect()
	s, err := m.OpenService(serviceName)
	if err != nil {
		return false
	}
	s.Close()
	return true
}

// installService registers the client as an auto-start service. The registered
// command line carries -service and the config path; the manager starts it
// immediately so the mesh is up without waiting for a reboot.
func installService(cfgPath string) error {
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("连接服务管理器失败（需要管理员权限）：%w", err)
	}
	defer m.Disconnect()
	if s, err := m.OpenService(serviceName); err == nil {
		s.Close()
		return fmt.Errorf("服务 %s 已存在，请先卸载", serviceName)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	s, err := m.CreateService(serviceName, exe, mgr.Config{
		DisplayName: "P2P Mesh 组网服务",
		Description: "开机即运行 P2P 组网，无需登录桌面；配置在程序目录的 service-config.json。",
		StartType:   mgr.StartAutomatic,
	}, "-service", "-config", cfgPath)
	if err != nil {
		return fmt.Errorf("创建服务失败：%w", err)
	}
	defer s.Close()
	if err := s.Start(); err != nil {
		return fmt.Errorf("服务已创建但启动失败：%w", err)
	}
	// The service now owns auto-start; leave no Run entry behind or the next
	// login starts a second client fighting the service for the same device id.
	_ = setAutoStart(false)
	return nil
}

func uninstallService() error {
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("连接服务管理器失败（需要管理员权限）：%w", err)
	}
	defer m.Disconnect()
	s, err := m.OpenService(serviceName)
	if err != nil {
		return nil // not installed
	}
	defer s.Close()
	_, _ = s.Control(svc.Stop)
	if err := s.Delete(); err != nil {
		return fmt.Errorf("删除服务失败（可能仍在停止中，稍后重试）：%w", err)
	}
	return nil
}

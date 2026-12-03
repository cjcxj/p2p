//go:build !windows

package main

import "errors"

func isWindowsService() bool { return false }

func runAsService(cfgPath string) error {
	return errors.New("当前平台不支持 Windows 服务")
}

func serviceInstalled() bool { return false }

func installService(cfgPath string) error {
	return errors.New("当前平台不支持 Windows 服务")
}

func uninstallService() error {
	return errors.New("当前平台不支持 Windows 服务")
}

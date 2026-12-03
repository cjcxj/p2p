//go:build windows

package tundev

import (
	"fmt"
	"net"
	"os/exec"
	"syscall"

	"golang.zx2c4.com/wireguard/tun"
)

// hiddenCmd runs a console helper without flashing a console window. The GUI
// has no console of its own, so an un-hidden netsh briefly pops up a black box
// on every tunnel start.
func hiddenCmd(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x08000000, // CREATE_NO_WINDOW
	}
	return cmd
}

// configure assigns the address and brings the interface up on Windows using
// netsh (requires Administrator).
func configure(dev tun.Device, ip net.IP, mask net.IPMask) error {
	name, err := dev.Name()
	if err != nil {
		return err
	}
	cmd := hiddenCmd("netsh", "interface", "ipv4", "set", "address",
		"name="+name, "source=static", "addr="+ip.String(), "mask="+maskString(mask))
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("netsh: %v: %s", err, out)
	}
	return nil
}

func maskString(m net.IPMask) string {
	if len(m) == 4 {
		return fmt.Sprintf("%d.%d.%d.%d", m[0], m[1], m[2], m[3])
	}
	// derive the dotted mask from the prefix length
	ones, _ := m.Size()
	im := net.CIDRMask(ones, 32)
	return fmt.Sprintf("%d.%d.%d.%d", im[0], im[1], im[2], im[3])
}

//go:build windows

package stun

import (
	"encoding/binary"
	"net"
	"syscall"
	"unsafe"
)

var (
	iphlpapi         = syscall.NewLazyDLL("iphlpapi.dll")
	procGetBestRoute = iphlpapi.NewProc("GetBestRoute")
)

// defaultGatewayIP returns the OS default IPv4 gateway for localIP when known.
func defaultGatewayIP(localIP net.IP) net.IP {
	ip4 := localIP.To4()
	if ip4 == nil {
		return nil
	}
	var src uint32
	if !ip4.IsUnspecified() {
		src = binary.LittleEndian.Uint32(ip4)
	}
	// MIB_IPFORWARDROW is 14 DWORDs (56 bytes); index 3 is dwForwardNextHop.
	var row [14]uint32
	r1, _, _ := procGetBestRoute.Call(0, uintptr(src), uintptr(unsafe.Pointer(&row[0])))
	if r1 != 0 {
		return nil
	}
	if row[3] == 0 {
		return nil
	}
	gw := make(net.IP, 4)
	binary.LittleEndian.PutUint32(gw, row[3])
	if gw.IsUnspecified() || gw.IsLoopback() {
		return nil
	}
	return gw
}

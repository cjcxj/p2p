//go:build linux

package stun

import (
	"bufio"
	"encoding/binary"
	"net"
	"os"
	"strconv"
	"strings"
)

// defaultGatewayIP reads the IPv4 default gateway from /proc/net/route.
// Returns nil quietly if unavailable (e.g. restricted Android SELinux contexts).
func defaultGatewayIP(_ net.IP) net.IP {
	f, err := os.Open("/proc/net/route")
	if err != nil {
		return nil
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	if !sc.Scan() {
		return nil // header
	}
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 3 || fields[1] != "00000000" {
			continue
		}
		v, err := strconv.ParseUint(fields[2], 16, 32)
		if err != nil || v == 0 {
			continue
		}
		gw := make(net.IP, 4)
		binary.LittleEndian.PutUint32(gw, uint32(v))
		if !gw.IsUnspecified() && !gw.IsLoopback() {
			return gw
		}
	}
	return nil
}

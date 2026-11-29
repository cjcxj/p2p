//go:build !windows && !linux

package stun

import "net"

func defaultGatewayIP(_ net.IP) net.IP {
	return nil
}

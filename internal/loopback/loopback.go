// Package loopback says whether an address names this machine, the one boundary ABOM keeps for
// whoever reaches it without signing in.
package loopback

import (
	"net"
	"strings"
)

// Is reports whether host, with or without a port, names this machine: localhost, or a loopback
// address.
func Is(host string) bool {
	name := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		name = h
	}
	name = strings.Trim(name, "[]")
	if strings.EqualFold(name, "localhost") {
		return true
	}
	ip := net.ParseIP(name)
	return ip != nil && ip.IsLoopback()
}

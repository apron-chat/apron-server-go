package core

import "strings"

// LowerHost lowercases a host, and keeps its port as written, as package
// apron reads the host of an address (apron.IDHost) and package
// apron/remote normalizes one (remote.NormalizeAddress).
func LowerHost(hostport string) string {
	i := strings.LastIndexByte(hostport, ':')
	if i < 0 || strings.HasSuffix(hostport, "]") {
		return strings.ToLower(hostport)
	}
	return strings.ToLower(hostport[:i]) + hostport[i:]
}

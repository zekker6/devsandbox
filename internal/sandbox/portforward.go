package sandbox

import (
	"fmt"

	"devsandbox/internal/config"
)

// BuildPastaPortArgs converts port forwarding rules to pasta command-line arguments.
//
// For inbound (host->sandbox):
//   - TCP: --tcp-ports 127.0.0.1/host:sandbox
//   - UDP: --udp-ports 127.0.0.1/host:sandbox
//
// The address is spelled out because pasta binds a spec without one on every
// host interface, which publishes the sandbox port to the network.
//
// For outbound (sandbox->host):
//   - TCP: -T port (sandbox connects to gateway IP to reach host)
//   - UDP: -U port
func BuildPastaPortArgs(rules []config.PortForwardingRule) []string {
	if len(rules) == 0 {
		return nil
	}

	var args []string
	for _, rule := range rules {
		switch rule.Direction {
		case "inbound":
			portSpec := fmt.Sprintf("127.0.0.1/%d:%d", rule.HostPort, rule.SandboxPort)
			if rule.Protocol == "udp" {
				args = append(args, "--udp-ports", portSpec)
			} else {
				args = append(args, "--tcp-ports", portSpec)
			}
		case "outbound":
			port := fmt.Sprintf("%d", rule.HostPort)
			if rule.Protocol == "udp" {
				args = append(args, "-U", port)
			} else {
				args = append(args, "-T", port)
			}
		}
	}
	return args
}

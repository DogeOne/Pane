package netguard

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/windows/registry"
)

type FirewallInfo struct {
	Allowed          bool   `json:"allowed"`
	Checked          bool   `json:"checked"`
	Port             uint16 `json:"port"`
	SuggestedCommand string `json:"suggestedCommand"`
}

// CheckFirewallPort reports a matching local allow rule. Firewall profiles,
// blocking rules and upstream routers can still prevent a connection.
func CheckFirewallPort(port uint16) FirewallInfo {
	result := FirewallInfo{Port: port, SuggestedCommand: fmt.Sprintf("New-NetFirewallRule -DisplayName 'Pane Direct TCP %d' -Direction Inbound -Protocol TCP -LocalPort %d -Action Allow", port, port)}
	const rules = `SYSTEM\CurrentControlSet\Services\SharedAccess\Parameters\FirewallPolicy\FirewallRules`
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, rules, registry.QUERY_VALUE)
	if err != nil {
		return result
	}
	defer key.Close()
	names, err := key.ReadValueNames(-1)
	if err != nil {
		return result
	}
	exe, _ := os.Executable()
	result.Checked = true
	for _, name := range names {
		rule, _, err := key.GetStringValue(name)
		if err != nil {
			result.Checked = false
			continue
		}
		if allowsTCP(rule, port, exe) {
			result.Checked, result.Allowed = true, true
			break
		}
	}
	return result
}

func allowsTCP(rule string, port uint16, exe string) bool {
	var active, inbound, allow, tcp, app, ports, matched bool
	for part := range strings.SplitSeq(rule, "|") {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		switch strings.ToLower(k) {
		case "active":
			active = strings.EqualFold(v, "TRUE")
		case "dir":
			inbound = strings.EqualFold(v, "In")
		case "action":
			allow = strings.EqualFold(v, "Allow")
		case "protocol":
			tcp = v == "6"
		case "svc", "ra4", "ra6":
			if v != "" && v != "*" {
				return false
			}
		case "app":
			if v != "" && v != "*" {
				if !strings.EqualFold(v, exe) {
					return false
				}
				app = true
			}
		case "lport":
			if v != "*" {
				ports = true
				for p := range strings.SplitSeq(v, ",") {
					if p == strconv.Itoa(int(port)) {
						matched = true
					}
				}
			}
		}
	}
	return active && inbound && allow && tcp && (matched || app && !ports)
}

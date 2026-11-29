package harness

import (
	"strings"
)

// inherited lists the variables a CLI keeps from the bridge environment.
// Everything else, provider keys included, stays out.
var inherited = map[string]bool{
	"PATH": true, "LANG": true, "LC_ALL": true, "LC_CTYPE": true, "TZ": true, "TMPDIR": true,
	"SSL_CERT_FILE": true, "SSL_CERT_DIR": true,
	"HTTP_PROXY": true, "HTTPS_PROXY": true, "ALL_PROXY": true,
	"http_proxy": true, "https_proxy": true, "all_proxy": true,
}

// loopback must never go through the proxy: the relay listens there.
const loopback = "127.0.0.1,localhost"

// ChildEnvironment builds the environment of a CLI from an allow list of
// the base variables, the proxy exemption for loopback and the extra
// NAME=value entries.
func ChildEnvironment(base []string, extra ...string) []string {
	var environment []string
	noProxy := loopback
	for _, entry := range base {
		name, value, _ := strings.Cut(entry, "=")
		if name == "NO_PROXY" || name == "no_proxy" {
			if value != "" && !strings.Contains(noProxy, value) {
				noProxy = value + "," + noProxy
			}
			continue
		}
		if inherited[name] {
			environment = append(environment, entry)
		}
	}
	environment = append(environment, "NO_PROXY="+noProxy, "no_proxy="+noProxy)
	return append(environment, extra...)
}

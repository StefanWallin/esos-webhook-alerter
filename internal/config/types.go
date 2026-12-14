package config

// ProbeType mirrors the recorder's probe types (ssh-server, k8s-api, http,
// tcp). The alerter does not execute probes; the type only drives defaults.
type ProbeType string

const (
	TypeSSH    ProbeType = "ssh-server"
	TypeK8SAPI ProbeType = "k8s-api"
	TypeHTTP   ProbeType = "http"
	TypeTCP    ProbeType = "tcp"
)

// DefaultSuffix is the id component used for derived check ids, matching
// the recorder (node1-ssh, node1-api, node1-http, node1-tcp).
func DefaultSuffix(t string) string {
	switch ProbeType(t) {
	case TypeSSH:
		return "ssh"
	case TypeK8SAPI:
		return "api"
	case TypeHTTP:
		return "http"
	case TypeTCP:
		return "tcp"
	}
	return t
}

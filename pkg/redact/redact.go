// Package redact hides node credentials and hostnames from the web console
// and logs, which remain reachable from the LAN.
package redact

import (
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// ServerID is a stable opaque handle for selecting a node without exposing it.
func ServerID(server string) string {
	sum := sha256.Sum256([]byte(server))
	return hex.EncodeToString(sum[:6])
}

// Host keeps the first label so nodes stay recognizable, e.g.
// gia.edcshanghai.com -> gia.e***.com.
func Host(host string) string {
	if host == "" {
		return ""
	}
	if ip := net.ParseIP(host); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			parts := strings.Split(v4.String(), ".")
			return parts[0] + "." + parts[1] + ".*.*"
		}
		return "ipv6:***"
	}
	labels := strings.Split(host, ".")
	if len(labels) == 1 {
		return maskLabel(host)
	}
	for i := 1; i < len(labels)-1; i++ {
		labels[i] = maskLabel(labels[i])
	}
	return strings.Join(labels, ".")
}

func maskLabel(label string) string {
	if label == "" {
		return label
	}
	return label[:1] + "***"
}

// Server returns a display name without userinfo or the full hostname.
func Server(server string) string {
	if server == "" {
		return ""
	}
	u, err := url.Parse(server)
	if err != nil || u.Hostname() == "" {
		return "***"
	}
	name := Host(u.Hostname())
	if port := u.Port(); port != "" && port != "443" {
		name += ":" + port
	}
	return name
}

var (
	userinfoPattern = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)[^/@\s"]+@`)

	mu           sync.RWMutex
	replacements = map[string]string{}
	replacer     = strings.NewReplacer()
)

// Register lets Text mask these servers' hostnames wherever they appear.
func Register(servers ...string) {
	pairs := make(map[string]string, len(servers))
	for _, server := range servers {
		u, err := url.Parse(server)
		if err != nil || u.Hostname() == "" || net.ParseIP(u.Hostname()) != nil {
			continue
		}
		pairs[u.Hostname()] = Host(u.Hostname())
	}
	add(pairs)
}

// RegisterSecret replaces an exact value, such as the subscription URL whose
// path carries the account key, with a fixed label in Text.
func RegisterSecret(value, label string) {
	if value != "" {
		add(map[string]string{value: label})
	}
}

func add(pairs map[string]string) {
	mu.Lock()
	defer mu.Unlock()
	changed := false
	for from, to := range pairs {
		if replacements[from] != to {
			replacements[from] = to
			changed = true
		}
	}
	if !changed {
		return
	}
	keys := make([]string, 0, len(replacements))
	for key := range replacements {
		keys = append(keys, key)
	}
	// Longest first: secrets that contain a hostname and a.b.example before
	// b.example must be matched whole.
	slices.SortFunc(keys, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	args := make([]string, 0, 2*len(keys))
	for _, key := range keys {
		args = append(args, key, replacements[key])
	}
	replacer = strings.NewReplacer(args...)
}

// Text masks registered secrets and hostnames and strips URL credentials.
func Text(s string) string {
	mu.RLock()
	r := replacer
	mu.RUnlock()
	return userinfoPattern.ReplaceAllString(r.Replace(s), "${1}***@")
}

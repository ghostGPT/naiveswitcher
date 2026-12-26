package naive

import (
	"errors"
	"net"
	"net/netip"
	"net/url"
	"strings"
)

var errPeer = errors.New("invalid proxy certificate hostname")

// Only a literal connection address can override DNS. The peer is a single
// DNS name, never a Chromium rule pattern or a second address.
func peerName(node *url.URL, peer string) (string, error) {
	peer = strings.TrimSuffix(strings.ToLower(peer), ".")
	if peer == "" || strings.EqualFold(node.Hostname(), peer) {
		return "", nil
	}
	if addr, err := netip.ParseAddr(node.Hostname()); err != nil || addr.Zone() != "" {
		return "", nil
	}
	if ip, err := netip.ParseAddr(peer); err == nil {
		if ip.String() == node.Hostname() {
			return "", nil
		}
		return "", errPeer
	}
	if len(peer) > 253 {
		return "", errPeer
	}
	for _, label := range strings.Split(peer, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", errPeer
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return "", errPeer
			}
		}
	}
	return peer, nil
}

// Keep the pinned address in the node identity so two IPs sharing an SNI
// remain independent candidates for probing and switching.
func WithPeer(node *url.URL, peer string) (string, error) {
	name, err := peerName(node, peer)
	if err != nil {
		return "", err
	}
	if name != "" {
		node.RawQuery = url.Values{"peer": {name}}.Encode()
	}
	return node.String(), nil
}

func proxyTarget(raw string) (string, string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return "", "", errors.New("invalid proxy URL")
	}
	name, err := peerName(u, u.Query().Get("peer"))
	if err != nil {
		return "", "", err
	}
	if name == "" {
		return raw, "", nil
	}
	ip := u.Hostname()
	if strings.Contains(ip, ":") {
		ip = "[" + ip + "]"
	}
	if port := u.Port(); port != "" {
		u.Host = net.JoinHostPort(name, port)
	} else {
		u.Host = name
	}
	u.RawQuery = ""
	return u.String(), "--host-resolver-rules=MAP " + name + " " + ip, nil
}

package util

import (
	"context"
	"net"
	"net/url"
	"sync"
	"time"
)

type HostIps struct {
	URL string
	IPs []string
}

func BatchLookupURLsIP(parent context.Context, hostUrls []string) map[string]HostIps {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	unique := make(map[string]string)
	for _, raw := range hostUrls {
		if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
			unique[u.Hostname()] = raw
		}
	}
	hostIps := make(map[string]HostIps)
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, 16)
lookup:
	for host, raw := range unique {
		select {
		case <-ctx.Done():
			break lookup
		case slots <- struct{}{}:
		}
		wg.Go(func() {
			defer func() { <-slots }()
			addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil || len(addrs) == 0 {
				return
			}
			ips := make([]string, len(addrs))
			for i, addr := range addrs {
				ips[i] = addr.IP.String()
			}
			mu.Lock()
			hostIps[host] = HostIps{URL: raw, IPs: ips}
			mu.Unlock()
		})
	}
	wg.Wait()
	return hostIps
}

func UniqueIPs(hostIps map[string]HostIps) map[string][]string {
	hosts := make(map[string][]string)
	for host, hostIp := range hostIps {
		for _, ip := range hostIp.IPs {
			hosts[ip] = append(hosts[ip], host)
		}
	}
	return hosts
}

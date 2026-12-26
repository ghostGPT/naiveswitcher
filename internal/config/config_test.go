package config

import "testing"

func TestValidateNaiveConcurrency(t *testing.T) {
	for n, ok := range map[int]bool{0: false, 1: true, 4: true, MaxNaiveConcurrency: true, MaxNaiveConcurrency + 1: false} {
		c := &Config{SubscribeURL: "https://example.com", AutoSwitchDuration: 30, NaiveConcurrency: n}
		if err := c.Validate(); (err == nil) != ok {
			t.Fatalf("concurrency %d: err=%v", n, err)
		}
	}
}

func TestDNSOverrides(t *testing.T) {
	for input, want := range map[string]string{"": "", "::1": "[::1]:53", "[::1]": "[::1]:53", "[::1]:8853": "[::1]:8853", "127.0.0.1": "127.0.0.1:53", "[::1]:0": "invalid", "[::1": "invalid"} {
		c := &Config{SubscribeURL: "https://example.com", AutoSwitchDuration: 30, NaiveConcurrency: 1, DNSResolverIP: input}
		if err := c.Validate(); (err != nil) != (want == "invalid") || err == nil && c.DNSResolverIP != want {
			t.Errorf("%q got %q %v", input, c.DNSResolverIP, err)
		}
	}
}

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

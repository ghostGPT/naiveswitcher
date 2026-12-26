package config

import (
	"flag"
	"fmt"
	"net"
	"net/netip"
	"strings"
)

// MaxNaiveConcurrency 限制并发隧道连接数，过多只会放大流量特征和服务端负载。
const MaxNaiveConcurrency = 8

// Config 应用配置
type Config struct {
	SubscribeURL       string
	ListenPort         string
	WebPort            string
	AutoSwitchDuration int
	DNSResolverIP      string
	BootstrapNode      string
	Version            string
	UpdateRepo         string // GitHub 仓库用于自更新，格式: "owner/repo"
	NaiveConcurrency   int    // naive --insecure-concurrency，1 表示不启用
}

// NewConfig 创建新的配置实例
func NewConfig(version string) *Config {
	return &Config{
		Version:    version,
		UpdateRepo: "ghostGPT/naiveswitcher", // 默认仓库
	}
}

// ParseFlags 解析命令行参数
func (c *Config) ParseFlags() bool {
	var showVersion bool

	flag.StringVar(&c.SubscribeURL, "s", "https://example.com/sublink", "Subscribe to a URL")
	flag.StringVar(&c.ListenPort, "l", ":1080", "Listen port")
	flag.StringVar(&c.WebPort, "w", ":1081", "Web port")
	flag.StringVar(&c.DNSResolverIP, "r", "", "DNS resolver IP or [IPv6]:port (default: system)")
	flag.IntVar(&c.AutoSwitchDuration, "a", 30, "Auto switch fastest duration (minutes)")
	flag.StringVar(&c.BootstrapNode, "b", "", "Bootup node (default naive node https://a:b@domain:port)")
	flag.StringVar(&c.UpdateRepo, "u", "ghostGPT/naiveswitcher", "GitHub repository for self-update (owner/repo)")
	flag.IntVar(&c.NaiveConcurrency, "c", 1, "Naive tunnel connections (--insecure-concurrency, 1 = disabled, max 8)")
	flag.BoolVar(&showVersion, "v", false, "Show version")
	flag.Parse()

	if showVersion {
		println(c.Version)
		return true
	}

	return false
}

func (c *Config) Validate() error {
	if value := c.DNSResolverIP; value != "" {
		host := value
		if strings.HasPrefix(value, "[") && strings.HasSuffix(value, "]") {
			host = value[1 : len(value)-1]
		}
		if ip, err := netip.ParseAddr(host); err == nil {
			c.DNSResolverIP = net.JoinHostPort(ip.String(), "53")
		} else if addr, err := netip.ParseAddrPort(value); err != nil || addr.Port() == 0 {
			return fmt.Errorf("DNS resolver must be an IP, IPv4:port or [IPv6]:port")
		}
	}

	if c.SubscribeURL == "" {
		return fmt.Errorf("please provide a subscribe URL")
	}

	if c.AutoSwitchDuration < 30 {
		return fmt.Errorf("auto switch duration must be at least 30 minutes")
	}

	if c.NaiveConcurrency < 1 || c.NaiveConcurrency > MaxNaiveConcurrency {
		return fmt.Errorf("naive concurrency must be between 1 and %d", MaxNaiveConcurrency)
	}

	return nil
}

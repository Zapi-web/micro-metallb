package config

import (
	"fmt"
	"net/netip"
	"strings"
	"time"
)

type AppConfig struct {
	ControllerConfig
	ServerConfig
}

type SpeakerConfig struct {
	ServerConfig
	LogLevel                 string        `env:"LOG_LEVEL"                  env-default:"info"`
	LbIface                  string        `env:"LB_IFACE"                                        env-required:"true"`
	SnatIP                   string        `env:"SNAT_IP"                                         env-required:"true"`
	PortMin                  uint16        `env:"PORT_MIN"                   env-default:"1024"`
	PortMax                  uint16        `env:"PORT_MAX"                   env-default:"65535"`
	WorkerCount              int           `env:"SPEAKER_WORKER_COUNT"       env-default:"1"`
	PingInterval             time.Duration `env:"PING_INTERVAL"              env-default:"15s"`
	ReadinessCheckInterval   time.Duration `env:"READINESS_CHECK_INTERVAL"   env-default:"1s"`
	AnnouncerMode            string        `env:"ANNOUNCER_MODE"             env-default:"bgp"`
	BGPLocalASN              uint32        `env:"BGP_LOCAL_ASN"`
	BGPRouterID              string        `env:"BGP_ROUTER_ID"`
	BGPListenPort            int           `env:"BGP_LISTEN_PORT"            env-default:"179"`
	BGPPeers                 []string      `env:"BGP_PEERS"`
	BGPPeerASN               uint32        `env:"BGP_PEER_ASN"`
	BGPNextHop               string        `env:"BGP_NEXT_HOP"`
	AnnouncerShutdownTimeout time.Duration `env:"ANNOUNCER_SHUTDOWN_TIMEOUT" env-default:"3s"`
	CheckerWorkerCount       int           `env:"CHECKER_WORKER_COUNT"       env-default:"3"`
	CheckerCheckInterval     time.Duration `env:"CHECKER_CHECK_INTERVAL"     env-default:"3s"`
	BPFMode                  string        `env:"BPF_MODE"                   env-default:"native"`
}

func (c *SpeakerConfig) check() error {
	c.AnnouncerMode = strings.ToLower(strings.TrimSpace(c.AnnouncerMode))
	c.BPFMode = strings.ToLower(strings.TrimSpace(c.BPFMode))

	switch c.AnnouncerMode {
	case "bgp":
		checkRes := c.BGPLocalASN != 0 && len(c.BGPPeers) > 0 && c.BGPPeerASN != 0
		if !checkRes {
			return fmt.Errorf("bgp announcer mode is not right configured")
		}
	case "l2":
	default:
		return fmt.Errorf("unknown announcer mode %q", c.AnnouncerMode)
	}

	if c.BPFMode != "generic" && c.BPFMode != "native" {
		return fmt.Errorf("unknown bpf mode %q", c.BPFMode)
	}

	return nil
}

func (c *SpeakerConfig) SnatAddr() (netip.Addr, error) {
	return parseIPv4("SNAT_IP", c.SnatIP)
}

func (c *SpeakerConfig) NextHop() (netip.Addr, error) {
	raw := c.BGPNextHop
	if raw == "" {
		raw = c.SnatIP
	}
	return parseIPv4("BGP_NEXT_HOP", raw)
}

func (c *SpeakerConfig) RouterID() (netip.Addr, error) {
	raw := c.BGPRouterID
	if raw == "" {
		raw = c.SnatIP
	}
	return parseIPv4("BGP_ROUTER_ID", raw)
}

func parseIPv4(name, raw string) (netip.Addr, error) {
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("invalid %s %q: %w", name, raw, err)
	}
	if !addr.Is4() {
		return netip.Addr{}, fmt.Errorf("invalid %s %q: must be IPv4", name, raw)
	}
	return addr, nil
}

type ControllerConfig struct {
	LogLevel         string `env:"LOG_LEVEL"               env-default:"info"`
	IpamPrefixString string `env:"IPAM_PREFIX"             env-default:"192.168.200.0/24"`
	WorkerCount      int    `env:"CONTROLLER_WORKER_COUNT" env-default:"1"`
}

type ServerConfig struct {
	Port            string        `env:"PORT"                    env-default:"8080"`
	ReadTimeout     time.Duration `env:"HTTP_READ_TIMEOUT"       env-default:"5s"`
	WriteTimeout    time.Duration `env:"HTTP_WRITE_TIMEOUT"      env-default:"10s"`
	ShutdownTimeout time.Duration `env:"SERVER_SHUTDOWN_TIMEOUT" env-default:"2s"`
}

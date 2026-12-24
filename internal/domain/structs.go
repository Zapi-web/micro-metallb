package domain

import (
	"net/netip"
)

const (
	ProtoTCP uint8 = 6
	ProtoUDP uint8 = 17
)

type Backend struct {
	IP   netip.Addr
	Port uint16
}

type Service struct {
	VIP      netip.Addr
	Protocol uint8
	Port     uint16
	Backends []Backend
}

type DataPlaneStats struct {
	Rx        uint64
	CtHit     uint64
	NewFlow   uint64
	Tx        uint64
	NoSvc     uint64
	SnatFail  uint64
	Frag      uint64
	FibFail   uint64
	LocalPass uint64
}

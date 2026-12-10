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

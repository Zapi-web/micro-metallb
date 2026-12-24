package controller

import (
	"net/netip"
	"time"
)

//go:generate mockery --name IPAM
type IPAM interface {
	Allocate(key string) (netip.Addr, error)
	Reserve(key, ipStr string) error
	Release(key string)
	Len() int
}

//go:generate mockery --name Metrics
type Metrics interface {
	ObserveReconcile(d time.Duration, err error)
	SetAllocated(n int)
	IncAllocationSuccess()
	IncAllocationError()
}

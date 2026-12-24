package speaker

import (
	"net/netip"
	"time"

	"github.com/zapi-web/micro-metallb/internal/domain"
)

//go:generate mockery --name DataManager
type DataManager interface {
	UpsertService(s domain.Service) error
	DeleteService(s domain.Service) error
}

//go:generate mockery --name VIPAnnouncer
type VIPAnnouncer interface {
	Announce(vip netip.Addr) error
	Withdraw(vip netip.Addr) error
}

//go:generate mockery --name BackendChecker
type BackendChecker interface {
	AddBackend(domain.Backend)
	RemoveBackend(domain.Backend)
	GetStatus(domain.Backend) (bool, error)
}

//go:generate mockery --name Metrics
type Metrics interface {
	ObserveReconcile(d time.Duration, err error)
	SetServiceBackends(service, protocol string, port uint16, registered, healthy int)
	DeleteServiceBackends(service, protocol string, port uint16)
	IncAnnounceError()
	IncWithdrawError()
}

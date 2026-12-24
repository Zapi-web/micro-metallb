package speaker

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/util/workqueue"

	"github.com/zapi-web/micro-metallb/internal/domain"
	"github.com/zapi-web/micro-metallb/internal/health"
	healthmocks "github.com/zapi-web/micro-metallb/internal/health/mocks"
	"github.com/zapi-web/micro-metallb/internal/speaker/mocks"
)

const (
	testNamespace   = "default"
	testServiceName = "web"
	testKey         = testNamespace + "/" + testServiceName
	testVIP         = "192.0.2.10"
)

func TestNew(t *testing.T) {
	tests := []struct {
		name        string
		workers     int
		wantWorkers int
	}{
		{name: "zero defaults to one", workers: 0, wantWorkers: 1},
		{name: "negative defaults to one", workers: -1, wantWorkers: 1},
		{name: "positive is preserved", workers: 3, wantWorkers: 3},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := mocks.NewDataManager(t)
			announcer := mocks.NewVIPAnnouncer(t)
			checker := mocks.NewBackendChecker(t)
			metrics := mocks.NewMetrics(t)

			sp := New(nil, manager, announcer, checker, metrics, tt.workers)

			require.Equal(t, tt.wantWorkers, sp.workersCount)
			require.NotNil(t, sp.queue)
			require.NotNil(t, sp.programmed)
			require.Same(t, checker, sp.checker)
		})
	}
}

func TestStart(t *testing.T) {
	t.Run("returns cache sync error when context is already canceled", func(t *testing.T) {
		sp := New(
			fake.NewSimpleClientset(),
			mocks.NewDataManager(t),
			mocks.NewVIPAnnouncer(t),
			mocks.NewBackendChecker(t),
			mocks.NewMetrics(t),
			1,
		)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		err := sp.Start(ctx)

		require.ErrorContains(t, err, "failed to sync informer cache")
		sp.Stop()
	})
}

func TestStop(t *testing.T) {
	sp := New(nil, mocks.NewDataManager(t), mocks.NewVIPAnnouncer(t), mocks.NewBackendChecker(t), mocks.NewMetrics(t), 1)

	sp.Stop()

	require.True(t, sp.queue.ShuttingDown())
}

func TestReconcile(t *testing.T) {
	t.Run("ignores malformed key", func(t *testing.T) {
		f := newFixture(t)

		err := f.sp.reconcile(t.Context(), "a/b/c")

		require.NoError(t, err)
		assertNoCalls(t, f)
	})

	t.Run("cleans up when service is gone", func(t *testing.T) {
		f := newFixture(t)
		old := testDomainService(domain.ProtoTCP, 80)
		f.sp.programmed[testKey] = []domain.Service{old}
		f.manager.On("DeleteService", old).Return(nil).Once()
		f.announcer.On("Withdraw", netip.MustParseAddr(testVIP)).Return(nil).Once()

		err := f.sp.reconcile(t.Context(), testKey)

		require.NoError(t, err)
		require.NotContains(t, f.sp.programmed, testKey)
	})

	t.Run("cleans up when service is not ours", func(t *testing.T) {
		f := newFixture(t)
		f.addService(t, newTestService(func(s *corev1.Service) {
			s.Spec.Type = corev1.ServiceTypeClusterIP
		}))
		old := testDomainService(domain.ProtoTCP, 80)
		f.sp.programmed[testKey] = []domain.Service{old}
		f.manager.On("DeleteService", old).Return(nil).Once()
		f.announcer.On("Withdraw", netip.MustParseAddr(testVIP)).Return(nil).Once()

		err := f.sp.reconcile(t.Context(), testKey)

		require.NoError(t, err)
		require.NotContains(t, f.sp.programmed, testKey)
	})

	t.Run("cleans up when class does not match", func(t *testing.T) {
		f := newFixture(t)
		f.addService(t, newTestService(func(s *corev1.Service) {
			class := "other"
			s.Spec.LoadBalancerClass = &class
		}))
		old := testDomainService(domain.ProtoTCP, 80)
		f.sp.programmed[testKey] = []domain.Service{old}
		f.manager.On("DeleteService", old).Return(nil).Once()
		f.announcer.On("Withdraw", netip.MustParseAddr(testVIP)).Return(nil).Once()

		err := f.sp.reconcile(t.Context(), testKey)

		require.NoError(t, err)
		require.NotContains(t, f.sp.programmed, testKey)
	})

	t.Run("ignores service being deleted", func(t *testing.T) {
		f := newFixture(t)
		f.addService(t, newTestService(func(s *corev1.Service) {
			now := metav1.Now()
			s.DeletionTimestamp = &now
		}))

		err := f.sp.reconcile(t.Context(), testKey)

		require.NoError(t, err)
		assertNoCalls(t, f)
	})

	t.Run("ignores service without VIP", func(t *testing.T) {
		f := newFixture(t)
		f.addService(t, newTestService(func(s *corev1.Service) {
			s.Status.LoadBalancer.Ingress = nil
		}))

		err := f.sp.reconcile(t.Context(), testKey)

		require.NoError(t, err)
		assertNoCalls(t, f)
	})

	t.Run("returns error for invalid VIP", func(t *testing.T) {
		f := newFixture(t)
		f.addService(t, newTestService(func(s *corev1.Service) {
			s.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "not-an-ip"}}
		}))

		err := f.sp.reconcile(t.Context(), testKey)

		require.ErrorContains(t, err, "invalid VIP in status")
		assertNoCalls(t, f)
	})

	t.Run("deletes frontend and withdraws VIP when no backends are ready", func(t *testing.T) {
		f := newFixture(t)
		f.addService(t, newTestService())
		f.addEndpointSlice(t, newEndpointSlice(
			[]discoveryv1.EndpointPort{endpointPort("http", corev1.ProtocolTCP, 8080)},
		))
		empty := testDomainService(domain.ProtoTCP, 80)
		f.manager.On("DeleteService", empty).Return(nil).Once()
		f.announcer.On("Withdraw", netip.MustParseAddr(testVIP)).Return(nil).Once()
		f.checker.AssertNotCalled(t, "GetStatus", mock.Anything)

		err := f.sp.reconcile(t.Context(), testKey)

		require.NoError(t, err)
		f.manager.AssertNotCalled(t, "UpsertService", mock.Anything)
		require.Empty(t, f.sp.programmed[testKey])
	})

	t.Run("upserts TCP and UDP services and announces once", func(t *testing.T) {
		f := newFixture(t)
		f.addService(t, newTestService(func(s *corev1.Service) {
			s.Spec.Ports = []corev1.ServicePort{
				{Name: "http", Protocol: corev1.ProtocolTCP, Port: 80, TargetPort: intstr.FromInt32(8080)},
				{Name: "dns", Protocol: corev1.ProtocolUDP, Port: 53, TargetPort: intstr.FromInt32(5353)},
			}
		}))
		f.addEndpointSlice(t, newEndpointSlice(
			[]discoveryv1.EndpointPort{
				endpointPort("http", corev1.ProtocolTCP, 8080),
				endpointPort("dns", corev1.ProtocolUDP, 5353),
			},
			"10.0.0.1", "10.0.0.2",
		))

		backends80 := []domain.Backend{
			{IP: netip.MustParseAddr("10.0.0.1"), Port: 8080},
			{IP: netip.MustParseAddr("10.0.0.2"), Port: 8080},
		}
		backends53 := []domain.Backend{
			{IP: netip.MustParseAddr("10.0.0.1"), Port: 5353},
			{IP: netip.MustParseAddr("10.0.0.2"), Port: 5353},
		}
		for _, backend := range backends80 {
			f.checker.On("GetStatus", backend).Return(true, nil).Once()
		}
		for _, backend := range backends53 {
			f.checker.On("GetStatus", backend).Return(true, nil).Once()
		}
		wantTCP := testDomainService(domain.ProtoTCP, 80, backends80...)
		wantUDP := testDomainService(domain.ProtoUDP, 53, backends53...)
		f.manager.On("UpsertService", wantTCP).Return(nil).Once()
		f.manager.On("UpsertService", wantUDP).Return(nil).Once()
		f.announcer.On("Announce", netip.MustParseAddr(testVIP)).Return(nil).Once()

		err := f.sp.reconcile(t.Context(), testKey)

		require.NoError(t, err)
		require.Equal(t, []domain.Service{wantTCP, wantUDP}, f.sp.programmed[testKey])
		f.metrics.AssertCalled(t, "SetServiceBackends", testKey, "tcp", uint16(80), 2, 2)
		f.metrics.AssertCalled(t, "SetServiceBackends", testKey, "udp", uint16(53), 2, 2)
	})

	t.Run("deletes only ports with no ready backends", func(t *testing.T) {
		f := newFixture(t)
		f.addService(t, newTestService(func(s *corev1.Service) {
			s.Spec.Ports = []corev1.ServicePort{
				{Name: "http", Protocol: corev1.ProtocolTCP, Port: 80, TargetPort: intstr.FromInt32(8080)},
				{Name: "dns", Protocol: corev1.ProtocolUDP, Port: 53, TargetPort: intstr.FromString("dns")},
			}
		}))
		f.addEndpointSlice(t, newEndpointSlice(
			[]discoveryv1.EndpointPort{endpointPort("http", corev1.ProtocolTCP, 8080)},
			"10.0.0.1",
		))

		backend := domain.Backend{
			IP:   netip.MustParseAddr("10.0.0.1"),
			Port: 8080,
		}
		f.checker.On("GetStatus", backend).Return(true, nil).Once()
		wantTCP := testDomainService(domain.ProtoTCP, 80, backend)
		emptyUDP := testDomainService(domain.ProtoUDP, 53)
		f.manager.On("UpsertService", wantTCP).Return(nil).Once()
		f.manager.On("DeleteService", emptyUDP).Return(nil).Once()
		f.announcer.On("Announce", netip.MustParseAddr(testVIP)).Return(nil).Once()

		err := f.sp.reconcile(t.Context(), testKey)

		require.NoError(t, err)
	})

	t.Run("filters unhealthy backends", func(t *testing.T) {
		f := newFixture(t)
		f.addService(t, newTestService())
		f.addEndpointSlice(t, newEndpointSlice(
			[]discoveryv1.EndpointPort{endpointPort("http", corev1.ProtocolTCP, 8080)},
			"10.0.0.1", "10.0.0.2",
		))
		healthy := domain.Backend{IP: netip.MustParseAddr("10.0.0.1"), Port: 8080}
		unhealthy := domain.Backend{IP: netip.MustParseAddr("10.0.0.2"), Port: 8080}
		f.checker.On("GetStatus", healthy).Return(true, nil).Once()
		f.checker.On("GetStatus", unhealthy).Return(false, nil).Once()
		want := testDomainService(domain.ProtoTCP, 80, healthy)
		f.manager.On("UpsertService", want).Return(nil).Once()
		f.announcer.On("Announce", netip.MustParseAddr(testVIP)).Return(nil).Once()

		err := f.sp.reconcile(t.Context(), testKey)

		require.NoError(t, err)
		require.Equal(t, []domain.Service{want}, f.sp.programmed[testKey])
	})

	t.Run("skips backends not found by checker", func(t *testing.T) {
		f := newFixture(t)
		f.addService(t, newTestService())
		f.addEndpointSlice(t, newEndpointSlice(
			[]discoveryv1.EndpointPort{endpointPort("http", corev1.ProtocolTCP, 8080)},
			"10.0.0.1", "10.0.0.2",
		))
		healthy := domain.Backend{IP: netip.MustParseAddr("10.0.0.1"), Port: 8080}
		missing := domain.Backend{IP: netip.MustParseAddr("10.0.0.2"), Port: 8080}
		f.checker.On("GetStatus", healthy).Return(true, nil).Once()
		f.checker.On("GetStatus", missing).Return(false, domain.ErrNotFound).Once()
		want := testDomainService(domain.ProtoTCP, 80, healthy)
		f.manager.On("UpsertService", want).Return(nil).Once()
		f.announcer.On("Announce", netip.MustParseAddr(testVIP)).Return(nil).Once()

		err := f.sp.reconcile(t.Context(), testKey)

		require.NoError(t, err)
		require.Equal(t, []domain.Service{want}, f.sp.programmed[testKey])
	})

	t.Run("deletes frontend and withdraws VIP when all backends are unhealthy", func(t *testing.T) {
		f := newFixture(t)
		f.addService(t, newTestService())
		f.addEndpointSlice(t, newEndpointSlice(
			[]discoveryv1.EndpointPort{endpointPort("http", corev1.ProtocolTCP, 8080)},
			"10.0.0.1",
		))
		backend := domain.Backend{IP: netip.MustParseAddr("10.0.0.1"), Port: 8080}
		f.checker.On("GetStatus", backend).Return(false, nil).Once()
		empty := testDomainService(domain.ProtoTCP, 80)
		f.manager.On("DeleteService", empty).Return(nil).Once()
		f.announcer.On("Withdraw", netip.MustParseAddr(testVIP)).Return(nil).Once()

		err := f.sp.reconcile(t.Context(), testKey)

		require.NoError(t, err)
		f.manager.AssertNotCalled(t, "UpsertService", mock.Anything)
		require.Empty(t, f.sp.programmed[testKey])
	})

	t.Run("returns error when backend health check fails", func(t *testing.T) {
		f := newFixture(t)
		f.addService(t, newTestService())
		f.addEndpointSlice(t, newEndpointSlice(
			[]discoveryv1.EndpointPort{endpointPort("http", corev1.ProtocolTCP, 8080)},
			"10.0.0.1",
		))
		backend := domain.Backend{IP: netip.MustParseAddr("10.0.0.1"), Port: 8080}
		f.checker.On("GetStatus", backend).Return(false, errors.New("probe failed")).Once()

		err := f.sp.reconcile(t.Context(), testKey)

		require.ErrorContains(t, err, "failed to check backend health")
		require.ErrorContains(t, err, "probe failed")
		f.manager.AssertNotCalled(t, "UpsertService", mock.Anything)
		f.manager.AssertNotCalled(t, "DeleteService", mock.Anything)
		f.announcer.AssertNotCalled(t, "Announce", mock.Anything)
		f.announcer.AssertNotCalled(t, "Withdraw", mock.Anything)
	})

	t.Run("skips unsupported protocol and withdraws VIP", func(t *testing.T) {
		f := newFixture(t)
		f.addService(t, newTestService(func(s *corev1.Service) {
			s.Spec.Ports = []corev1.ServicePort{{
				Name:       "sctp",
				Protocol:   corev1.ProtocolSCTP,
				Port:       132,
				TargetPort: intstr.FromInt32(132),
			}}
		}))
		f.announcer.On("Withdraw", netip.MustParseAddr(testVIP)).Return(nil).Once()

		err := f.sp.reconcile(t.Context(), testKey)

		require.NoError(t, err)
		f.manager.AssertNotCalled(t, "UpsertService", mock.Anything)
		f.manager.AssertNotCalled(t, "DeleteService", mock.Anything)
		f.checker.AssertNotCalled(t, "GetStatus", mock.Anything)
	})

	t.Run("removes stale frontend while keeping current one", func(t *testing.T) {
		f := newFixture(t)
		f.addService(t, newTestService())
		f.addEndpointSlice(t, newEndpointSlice(
			[]discoveryv1.EndpointPort{endpointPort("http", corev1.ProtocolTCP, 8080)},
			"10.0.0.1",
		))
		backend := domain.Backend{
			IP:   netip.MustParseAddr("10.0.0.1"),
			Port: 8080,
		}
		f.checker.On("GetStatus", backend).Return(true, nil).Once()
		current := testDomainService(domain.ProtoTCP, 80, backend)
		stale := testDomainService(domain.ProtoTCP, 8080)
		f.sp.programmed[testKey] = []domain.Service{stale, current}
		f.manager.On("UpsertService", current).Return(nil).Once()
		f.manager.On("DeleteService", stale).Return(nil).Once()
		f.announcer.On("Announce", netip.MustParseAddr(testVIP)).Return(nil).Once()

		err := f.sp.reconcile(t.Context(), testKey)

		require.NoError(t, err)
		require.Equal(t, []domain.Service{current}, f.sp.programmed[testKey])
	})

	t.Run("returns error when upsert fails", func(t *testing.T) {
		f := newFixture(t)
		f.addService(t, newTestService())
		f.addEndpointSlice(t, newEndpointSlice(
			[]discoveryv1.EndpointPort{endpointPort("http", corev1.ProtocolTCP, 8080)},
			"10.0.0.1",
		))
		f.checker.On("GetStatus", domain.Backend{
			IP:   netip.MustParseAddr("10.0.0.1"),
			Port: 8080,
		}).Return(true, nil).Once()
		f.manager.On("UpsertService", mock.Anything).Return(errors.New("upsert failed")).Once()

		err := f.sp.reconcile(t.Context(), testKey)

		require.ErrorContains(t, err, "upsert failed")
		f.announcer.AssertNotCalled(t, "Announce", mock.Anything)
		f.announcer.AssertNotCalled(t, "Withdraw", mock.Anything)
	})

	t.Run("returns error when deleting empty backend frontend fails", func(t *testing.T) {
		f := newFixture(t)
		f.addService(t, newTestService())
		empty := testDomainService(domain.ProtoTCP, 80)
		f.manager.On("DeleteService", empty).Return(errors.New("delete failed")).Once()

		err := f.sp.reconcile(t.Context(), testKey)

		require.ErrorContains(t, err, "failed to delete service, need retry")
		f.announcer.AssertNotCalled(t, "Withdraw", mock.Anything)
		f.announcer.AssertNotCalled(t, "Announce", mock.Anything)
	})

	t.Run("returns error when announce fails", func(t *testing.T) {
		f := newFixture(t)
		f.addService(t, newTestService())
		f.addEndpointSlice(t, newEndpointSlice(
			[]discoveryv1.EndpointPort{endpointPort("http", corev1.ProtocolTCP, 8080)},
			"10.0.0.1",
		))
		f.checker.On("GetStatus", domain.Backend{
			IP:   netip.MustParseAddr("10.0.0.1"),
			Port: 8080,
		}).Return(true, nil).Once()
		f.manager.On("UpsertService", mock.Anything).Return(nil).Once()
		f.announcer.On("Announce", netip.MustParseAddr(testVIP)).Return(errors.New("announce failed")).Once()

		err := f.sp.reconcile(t.Context(), testKey)

		require.ErrorContains(t, err, "announce failed")
		f.metrics.AssertCalled(t, "IncAnnounceError")
		f.metrics.AssertNotCalled(t, "IncWithdrawError")
	})

	t.Run("returns error when withdraw fails", func(t *testing.T) {
		f := newFixture(t)
		f.addService(t, newTestService())
		f.manager.On("DeleteService", mock.Anything).Return(nil).Once()
		f.announcer.On("Withdraw", netip.MustParseAddr(testVIP)).Return(errors.New("withdraw failed")).Once()

		err := f.sp.reconcile(t.Context(), testKey)

		require.ErrorContains(t, err, "withdraw failed")
		f.metrics.AssertCalled(t, "IncWithdrawError")
		f.metrics.AssertNotCalled(t, "IncAnnounceError")
	})
}

func TestReconcile_RetriesFailedStaleDelete(t *testing.T) {
	f := newFixture(t)
	f.addService(t, newTestService())
	f.addEndpointSlice(t, newEndpointSlice(
		[]discoveryv1.EndpointPort{endpointPort("http", corev1.ProtocolTCP, 8080)},
		"10.0.0.1",
	))

	backend := domain.Backend{
		IP:   netip.MustParseAddr("10.0.0.1"),
		Port: 8080,
	}
	f.checker.On("GetStatus", backend).Return(true, nil).Twice()
	current := testDomainService(domain.ProtoTCP, 80, backend)
	stale := testDomainService(domain.ProtoTCP, 8080)
	f.sp.programmed[testKey] = []domain.Service{stale}

	f.manager.On("UpsertService", current).Return(nil).Twice()
	f.manager.On("DeleteService", stale).Return(errors.New("delete failed")).Once()
	f.manager.On("DeleteService", stale).Return(nil).Once()
	f.announcer.On("Announce", netip.MustParseAddr(testVIP)).Return(nil).Once()

	err := f.sp.reconcile(t.Context(), testKey)

	require.ErrorContains(t, err, "failed to delete 1 stale frontend(s)")
	require.ElementsMatch(t, []domain.Service{current, stale}, f.sp.programmed[testKey])

	err = f.sp.reconcile(t.Context(), testKey)

	require.NoError(t, err)
	require.Equal(t, []domain.Service{current}, f.sp.programmed[testKey])
}

func TestReconcile_Idempotent(t *testing.T) {
	f := newFixture(t)
	f.addService(t, newTestService())
	f.addEndpointSlice(t, newEndpointSlice(
		[]discoveryv1.EndpointPort{endpointPort("http", corev1.ProtocolTCP, 8080)},
		"10.0.0.1",
	))
	backend := domain.Backend{
		IP:   netip.MustParseAddr("10.0.0.1"),
		Port: 8080,
	}
	f.checker.On("GetStatus", backend).Return(true, nil).Twice()
	current := testDomainService(domain.ProtoTCP, 80, backend)
	f.manager.On("UpsertService", current).Return(nil).Twice()
	f.announcer.On("Announce", netip.MustParseAddr(testVIP)).Return(nil).Twice()

	require.NoError(t, f.sp.reconcile(t.Context(), testKey))
	require.NoError(t, f.sp.reconcile(t.Context(), testKey))

	f.manager.AssertNotCalled(t, "DeleteService", mock.Anything)
}

func TestReconcile_RegistersBackends(t *testing.T) {
	t.Run("registers union of backends across ports", func(t *testing.T) {
		f := newFixture(t)
		f.addService(t, newTestService(func(s *corev1.Service) {
			s.Spec.Ports = []corev1.ServicePort{
				{Name: "http", Protocol: corev1.ProtocolTCP, Port: 80, TargetPort: intstr.FromInt32(8080)},
				{Name: "dns", Protocol: corev1.ProtocolUDP, Port: 53, TargetPort: intstr.FromInt32(5353)},
			}
		}))
		f.addEndpointSlice(t, newEndpointSlice(
			[]discoveryv1.EndpointPort{
				endpointPort("http", corev1.ProtocolTCP, 8080),
				endpointPort("dns", corev1.ProtocolUDP, 5353),
			},
			"10.0.0.1", "10.0.0.2",
		))

		backends := []domain.Backend{
			{IP: netip.MustParseAddr("10.0.0.1"), Port: 8080},
			{IP: netip.MustParseAddr("10.0.0.2"), Port: 8080},
			{IP: netip.MustParseAddr("10.0.0.1"), Port: 5353},
			{IP: netip.MustParseAddr("10.0.0.2"), Port: 5353},
		}
		for _, backend := range backends {
			f.checker.On("GetStatus", backend).Return(true, nil).Once()
		}
		f.manager.On("UpsertService", mock.Anything).Return(nil).Twice()
		f.announcer.On("Announce", netip.MustParseAddr(testVIP)).Return(nil).Once()

		require.NoError(t, f.sp.reconcile(t.Context(), testKey))

		require.ElementsMatch(t, backends, backendCalls(f.checker, "AddBackend"))
		require.Empty(t, backendCalls(f.checker, "RemoveBackend"))
		require.Len(t, f.sp.registered[testKey], len(backends))
	})

	t.Run("does not re-register unchanged backends", func(t *testing.T) {
		f := newFixture(t)
		f.addService(t, newTestService())
		f.addEndpointSlice(t, newEndpointSlice(
			[]discoveryv1.EndpointPort{endpointPort("http", corev1.ProtocolTCP, 8080)},
			"10.0.0.1",
		))
		backend := domain.Backend{IP: netip.MustParseAddr("10.0.0.1"), Port: 8080}
		f.checker.On("GetStatus", backend).Return(true, nil).Twice()
		f.manager.On("UpsertService", mock.Anything).Return(nil).Twice()
		f.announcer.On("Announce", netip.MustParseAddr(testVIP)).Return(nil).Twice()

		require.NoError(t, f.sp.reconcile(t.Context(), testKey))
		require.NoError(t, f.sp.reconcile(t.Context(), testKey))

		require.Equal(t, []domain.Backend{backend}, backendCalls(f.checker, "AddBackend"))
		require.Empty(t, backendCalls(f.checker, "RemoveBackend"))
	})

	t.Run("replaces disappeared backend with new one", func(t *testing.T) {
		f := newFixture(t)
		f.addService(t, newTestService())
		f.addEndpointSlice(t, newEndpointSlice(
			[]discoveryv1.EndpointPort{endpointPort("http", corev1.ProtocolTCP, 8080)},
			"10.0.0.1",
		))
		oldBackend := domain.Backend{IP: netip.MustParseAddr("10.0.0.1"), Port: 8080}
		newBackend := domain.Backend{IP: netip.MustParseAddr("10.0.0.2"), Port: 8080}
		f.checker.On("GetStatus", oldBackend).Return(true, nil).Once()
		f.checker.On("GetStatus", newBackend).Return(true, nil).Once()
		f.manager.On("UpsertService", mock.Anything).Return(nil).Twice()
		f.announcer.On("Announce", netip.MustParseAddr(testVIP)).Return(nil).Twice()

		require.NoError(t, f.sp.reconcile(t.Context(), testKey))

		require.NoError(t, f.epIndexer.Update(newEndpointSlice(
			[]discoveryv1.EndpointPort{endpointPort("http", corev1.ProtocolTCP, 8080)},
			"10.0.0.2",
		)))
		require.NoError(t, f.sp.reconcile(t.Context(), testKey))

		require.ElementsMatch(t, []domain.Backend{oldBackend, newBackend}, backendCalls(f.checker, "AddBackend"))
		require.Equal(t, []domain.Backend{oldBackend}, backendCalls(f.checker, "RemoveBackend"))
		require.Contains(t, f.sp.registered[testKey], newBackend)
		require.NotContains(t, f.sp.registered[testKey], oldBackend)
	})
}

func TestSpeaker_OnBackendStatusChanged(t *testing.T) {
	f := newFixture(t)
	shared := domain.Backend{IP: netip.MustParseAddr("10.0.0.1"), Port: 8080}
	other := domain.Backend{IP: netip.MustParseAddr("10.0.0.2"), Port: 8080}
	unknown := domain.Backend{IP: netip.MustParseAddr("10.0.0.3"), Port: 8080}
	f.sp.registered["default/a"] = map[domain.Backend]struct{}{shared: {}}
	f.sp.registered["default/b"] = map[domain.Backend]struct{}{shared: {}}
	f.sp.registered["default/c"] = map[domain.Backend]struct{}{other: {}}

	f.sp.OnBackendStatusChanged(shared)

	var got []string
	for f.sp.queue.Len() > 0 {
		key, shutdown := f.sp.queue.Get()
		require.False(t, shutdown)
		got = append(got, key)
		f.sp.queue.Done(key)
	}
	require.ElementsMatch(t, []string{"default/a", "default/b"}, got)

	f.sp.OnBackendStatusChanged(other)
	require.Equal(t, 1, f.sp.queue.Len())
	key, shutdown := f.sp.queue.Get()
	require.False(t, shutdown)
	require.Equal(t, "default/c", key)
	f.sp.queue.Done(key)

	f.sp.OnBackendStatusChanged(unknown)
	require.Zero(t, f.sp.queue.Len())
}

func TestSpeaker_HealthCheckerIntegration(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()

	port := uint16(ln.Addr().(*net.TCPAddr).Port)
	healthMetrics := healthmocks.NewMetrics(t)
	healthMetrics.On("SetBackendUp", mock.Anything, mock.Anything).Maybe()
	healthMetrics.On("DeleteBackendUp", mock.Anything).Maybe()
	checker := health.New(1, time.Second, healthMetrics)
	t.Cleanup(checker.Stop)

	f := newFixture(t)
	f.sp.checker = checker
	checker.SetOnChange(f.sp.OnBackendStatusChanged)
	checker.Run(t.Context())

	f.addService(t, newTestService(func(s *corev1.Service) {
		s.Spec.Ports[0].TargetPort = intstr.FromInt32(int32(port))
	}))
	f.addEndpointSlice(t, newEndpointSlice(
		[]discoveryv1.EndpointPort{endpointPort("http", corev1.ProtocolTCP, int32(port))},
		"127.0.0.1",
	))

	empty := testDomainService(domain.ProtoTCP, 80)
	f.manager.On("DeleteService", empty).Return(nil).Once()
	f.announcer.On("Withdraw", netip.MustParseAddr(testVIP)).Return(nil).Once()
	require.NoError(t, f.sp.reconcile(t.Context(), testKey))

	require.Eventually(t, func() bool {
		return f.sp.queue.Len() > 0
	}, 3*time.Second, 10*time.Millisecond, "healthy transition should enqueue the service")

	backend := domain.Backend{IP: netip.MustParseAddr("127.0.0.1"), Port: port}
	want := testDomainService(domain.ProtoTCP, 80, backend)
	f.manager.On("UpsertService", want).Return(nil).Once()
	f.announcer.On("Announce", netip.MustParseAddr(testVIP)).Return(nil).Once()
	require.NoError(t, f.sp.reconcile(t.Context(), testKey))
	require.Equal(t, []domain.Service{want}, f.sp.programmed[testKey])
}

func TestCleanup(t *testing.T) {
	t.Run("does nothing with no programmed entries", func(t *testing.T) {
		f := newFixture(t)

		err := f.sp.cleanup(t.Context(), testKey)

		require.NoError(t, err)
		assertNoCalls(t, f)
	})

	t.Run("deletes each service and withdraws each VIP once", func(t *testing.T) {
		f := newFixture(t)
		tcp80 := testDomainService(domain.ProtoTCP, 80)
		udp53 := testDomainService(domain.ProtoUDP, 53)
		otherVIP := testDomainService(domain.ProtoTCP, 80)
		otherVIP.VIP = netip.MustParseAddr("192.0.2.20")
		f.sp.programmed[testKey] = []domain.Service{tcp80, udp53, otherVIP}

		f.manager.On("DeleteService", tcp80).Return(nil).Once()
		f.manager.On("DeleteService", udp53).Return(nil).Once()
		f.manager.On("DeleteService", otherVIP).Return(nil).Once()
		f.announcer.On("Withdraw", netip.MustParseAddr(testVIP)).Return(nil).Once()
		f.announcer.On("Withdraw", netip.MustParseAddr("192.0.2.20")).Return(nil).Once()

		err := f.sp.cleanup(t.Context(), testKey)

		require.NoError(t, err)
		require.NotContains(t, f.sp.programmed, testKey)
	})

	t.Run("unregisters backends of the service", func(t *testing.T) {
		f := newFixture(t)
		backend := domain.Backend{IP: netip.MustParseAddr("10.0.0.1"), Port: 8080}
		f.sp.registered[testKey] = map[domain.Backend]struct{}{backend: {}}

		err := f.sp.cleanup(t.Context(), testKey)

		require.NoError(t, err)
		require.Equal(t, []domain.Backend{backend}, backendCalls(f.checker, "RemoveBackend"))
		require.NotContains(t, f.sp.registered, testKey)
	})

	t.Run("continues cleanup and joins errors", func(t *testing.T) {
		f := newFixture(t)
		svcA := testDomainService(domain.ProtoTCP, 80)
		svcB := testDomainService(domain.ProtoTCP, 81)
		svcB.VIP = netip.MustParseAddr("192.0.2.20")
		f.sp.programmed[testKey] = []domain.Service{svcA, svcB}

		f.manager.On("DeleteService", svcA).Return(errors.New("delete failed")).Once()
		f.manager.On("DeleteService", svcB).Return(nil).Once()
		f.announcer.On("Withdraw", netip.MustParseAddr(testVIP)).Return(nil).Once()
		f.announcer.On("Withdraw", netip.MustParseAddr("192.0.2.20")).Return(errors.New("withdraw failed")).Once()

		err := f.sp.cleanup(t.Context(), testKey)

		require.ErrorContains(t, err, "delete failed")
		require.ErrorContains(t, err, "withdraw failed")
		require.NotContains(t, f.sp.programmed, testKey)
	})
}

func TestRunWorker(t *testing.T) {
	f := newFixture(t)
	f.sp.queue = workqueue.NewTypedRateLimitingQueue[string](
		workqueue.NewTypedItemExponentialFailureRateLimiter[string](time.Millisecond, time.Millisecond),
	)
	f.addService(t, newTestService())
	f.addEndpointSlice(t, newEndpointSlice(
		[]discoveryv1.EndpointPort{endpointPort("http", corev1.ProtocolTCP, 8080)},
		"10.0.0.1",
	))
	f.checker.On("GetStatus", domain.Backend{
		IP:   netip.MustParseAddr("10.0.0.1"),
		Port: 8080,
	}).Return(true, nil).Twice()
	f.manager.On("UpsertService", mock.Anything).Return(errors.New("upsert failed")).Once()
	f.manager.On("UpsertService", mock.Anything).Return(nil).Once()
	announced := make(chan struct{})
	f.announcer.On("Announce", netip.MustParseAddr(testVIP)).
		Run(func(mock.Arguments) { close(announced) }).
		Return(nil).
		Once()

	f.sp.wg.Go(func() {
		f.sp.runWorker(t.Context())
	})
	f.sp.queue.Add(testKey)

	select {
	case <-announced:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for worker to retry and succeed")
	}

	require.Eventually(t, func() bool {
		return f.sp.queue.NumRequeues(testKey) == 0
	}, time.Second, time.Millisecond, "worker should forget item after success")

	f.sp.Stop()
	f.manager.AssertNumberOfCalls(t, "UpsertService", 2)
}

package speaker

import (
	"context"
	"errors"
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

			sp := New(nil, manager, announcer, checker, tt.workers)

			require.Equal(t, tt.wantWorkers, sp.workersCount)
			require.NotNil(t, sp.queue)
			require.NotNil(t, sp.programmed)
			require.Same(t, checker, sp.checker)
		})
	}
}

func TestStart(t *testing.T) {
	t.Run("returns cache sync error when context is already canceled", func(t *testing.T) {
		sp := New(fake.NewSimpleClientset(), mocks.NewDataManager(t), mocks.NewVIPAnnouncer(t), mocks.NewBackendChecker(t), 1)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		err := sp.Start(ctx)

		require.ErrorContains(t, err, "failed to sync informer cache")
		sp.Stop()
	})
}

func TestStop(t *testing.T) {
	sp := New(nil, mocks.NewDataManager(t), mocks.NewVIPAnnouncer(t), mocks.NewBackendChecker(t), 1)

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
	})

	t.Run("returns error when withdraw fails", func(t *testing.T) {
		f := newFixture(t)
		f.addService(t, newTestService())
		f.manager.On("DeleteService", mock.Anything).Return(nil).Once()
		f.announcer.On("Withdraw", netip.MustParseAddr(testVIP)).Return(errors.New("withdraw failed")).Once()

		err := f.sp.reconcile(t.Context(), testKey)

		require.ErrorContains(t, err, "withdraw failed")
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

func TestCleanup(t *testing.T) {
	t.Run("does nothing with no programmed entries", func(t *testing.T) {
		f := newFixture(t)

		err := f.sp.cleanup(testKey)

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

		err := f.sp.cleanup(testKey)

		require.NoError(t, err)
		require.NotContains(t, f.sp.programmed, testKey)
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

		err := f.sp.cleanup(testKey)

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

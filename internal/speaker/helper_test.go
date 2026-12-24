package speaker

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	corelisters "k8s.io/client-go/listers/core/v1"
	discoveryListers "k8s.io/client-go/listers/discovery/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/zapi-web/micro-metallb/internal/domain"
	"github.com/zapi-web/micro-metallb/internal/speaker/mocks"
	"github.com/zapi-web/micro-metallb/internal/utils"
)

type fixture struct {
	sp         *Speaker
	svcIndexer cache.Indexer
	epIndexer  cache.Indexer
	manager    *mocks.DataManager
	announcer  *mocks.VIPAnnouncer
	checker    *mocks.BackendChecker
	metrics    *mocks.Metrics
}

func newFixture(t *testing.T) *fixture {
	t.Helper()

	manager := mocks.NewDataManager(t)
	announcer := mocks.NewVIPAnnouncer(t)
	checker := mocks.NewBackendChecker(t)
	checker.On("AddBackend", mock.Anything).Maybe()
	checker.On("RemoveBackend", mock.Anything).Maybe()
	metrics := mocks.NewMetrics(t)
	metrics.On("ObserveReconcile", mock.Anything, mock.Anything).Maybe()
	metrics.On("SetServiceBackends", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Maybe()
	metrics.On("DeleteServiceBackends", mock.Anything, mock.Anything, mock.Anything).Maybe()
	metrics.On("IncAnnounceError").Maybe()
	metrics.On("IncWithdrawError").Maybe()
	svcIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{
		cache.NamespaceIndex: cache.MetaNamespaceIndexFunc,
	})
	epIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{
		cache.NamespaceIndex: cache.MetaNamespaceIndexFunc,
	})

	sp := New(nil, manager, announcer, checker, metrics, 1)
	sp.svcLister = corelisters.NewServiceLister(svcIndexer)
	sp.endpointLister = discoveryListers.NewEndpointSliceLister(epIndexer)

	return &fixture{
		sp:         sp,
		svcIndexer: svcIndexer,
		epIndexer:  epIndexer,
		manager:    manager,
		announcer:  announcer,
		checker:    checker,
		metrics:    metrics,
	}
}

func (f *fixture) addService(t *testing.T, svc *corev1.Service) {
	t.Helper()
	require.NoError(t, f.svcIndexer.Add(svc))
}

func (f *fixture) addEndpointSlice(t *testing.T, slice *discoveryv1.EndpointSlice) {
	t.Helper()
	require.NoError(t, f.epIndexer.Add(slice))
}

func newTestService(mutators ...func(*corev1.Service)) *corev1.Service {
	class := utils.LBClass
	svc := &corev1.Service{
		Namespace: testNamespace,
		Name:      testServiceName,
		Spec: corev1.ServiceSpec{
			Type:              corev1.ServiceTypeLoadBalancer,
			LoadBalancerClass: &class,
			Ports: []corev1.ServicePort{{
				Name:       "http",
				Protocol:   corev1.ProtocolTCP,
				Port:       80,
				TargetPort: intstr.FromInt32(8080),
			}},
		},
		Status: corev1.ServiceStatus{
			LoadBalancer: corev1.LoadBalancerStatus{
				Ingress: []corev1.LoadBalancerIngress{{IP: testVIP}},
			},
		},
	}

	for _, mutate := range mutators {
		mutate(svc)
	}

	return svc
}

func newEndpointSlice(ports []discoveryv1.EndpointPort, addresses ...string) *discoveryv1.EndpointSlice {
	ready := true
	terminating := false

	return &discoveryv1.EndpointSlice{
		Namespace: testNamespace,
		Name:      testServiceName + "-abc",
		Labels: map[string]string{
			discoveryv1.LabelServiceName: testServiceName,
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports:       ports,
		Endpoints: []discoveryv1.Endpoint{{
			Addresses: addresses,
			Conditions: discoveryv1.EndpointConditions{
				Ready:       &ready,
				Terminating: &terminating,
			},
		}},
	}
}

func endpointPort(name string, protocol corev1.Protocol, port int32) discoveryv1.EndpointPort {
	return discoveryv1.EndpointPort{
		Name:     &name,
		Protocol: &protocol,
		Port:     &port,
	}
}

func testDomainService(protocol uint8, port uint16, backends ...domain.Backend) domain.Service {
	return domain.Service{
		VIP:      netip.MustParseAddr(testVIP),
		Protocol: protocol,
		Port:     port,
		Backends: backends,
	}
}

func assertNoCalls(t *testing.T, f *fixture) {
	t.Helper()
	f.manager.AssertNotCalled(t, "UpsertService", mock.Anything)
	f.manager.AssertNotCalled(t, "DeleteService", mock.Anything)
	f.announcer.AssertNotCalled(t, "Announce", mock.Anything)
	f.announcer.AssertNotCalled(t, "Withdraw", mock.Anything)
	f.checker.AssertNotCalled(t, "GetStatus", mock.Anything)
}

func backendCalls(m *mocks.BackendChecker, method string) []domain.Backend {
	var backends []domain.Backend
	for _, call := range m.Calls {
		if call.Method != method {
			continue
		}
		backends = append(backends, call.Arguments.Get(0).(domain.Backend))
	}
	return backends
}

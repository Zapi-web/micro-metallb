package controller

import (
	"errors"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
)

const (
	testNamespace = "default"
	testName      = "web"
	testKey       = testNamespace + "/" + testName
	testIP        = "10.0.0.7"
)

func assertNoIPAM(t *testing.T, f *fixture) {
	t.Helper()
	f.ipam.AssertNotCalled(t, "Allocate", mock.Anything)
	f.ipam.AssertNotCalled(t, "Release", mock.Anything)
}

func TestReconcileService(t *testing.T) {
	tests := []struct {
		name        string
		svc         *corev1.Service
		key         string
		setup       func(t *testing.T, f *fixture)
		wantErr     string
		wantIngress []corev1.LoadBalancerIngress
		check       func(t *testing.T, f *fixture)
	}{
		{
			name: "allocates VIP when ingress is empty",
			svc:  newService(),
			setup: func(_ *testing.T, f *fixture) {
				f.ipam.On("Allocate", testKey).Return(netip.MustParseAddr(testIP), nil).Once()
			},
			wantIngress: []corev1.LoadBalancerIngress{{IP: testIP}},
			check: func(t *testing.T, f *fixture) {
				t.Helper()
				f.metrics.AssertCalled(t, "IncAllocationSuccess")
				f.metrics.AssertNotCalled(t, "IncAllocationError")
				f.metrics.AssertCalled(t, "SetAllocated", 0)
			},
		},
		{
			name: "releases IP when service is gone",
			setup: func(_ *testing.T, f *fixture) {
				f.ipam.On("Release", testKey).Once()
			},
			check: func(t *testing.T, f *fixture) {
				t.Helper()
				f.ipam.AssertNumberOfCalls(t, "Release", 1)
			},
		},
		{
			name: "releases IP when service is not our LoadBalancer",
			svc: newService(func(s *corev1.Service) {
				s.Spec.Type = corev1.ServiceTypeClusterIP
			}),
			setup: func(_ *testing.T, f *fixture) {
				f.ipam.On("Release", testKey).Once()
			},
			check: func(t *testing.T, f *fixture) {
				t.Helper()
				f.ipam.AssertNumberOfCalls(t, "Release", 1)
			},
		},
		{
			name: "ignores service being deleted",
			svc:  newService(withDeletionTimestamp()),
			check: func(t *testing.T, f *fixture) {
				t.Helper()
				assertNoIPAM(t, f)
			},
		},
		{
			name: "ignores malformed queue key",
			key:  "a/b/c",
			check: func(t *testing.T, f *fixture) {
				t.Helper()
				assertNoIPAM(t, f)
			},
		},
		{
			name: "returns error when allocation fails",
			svc:  newService(),
			setup: func(_ *testing.T, f *fixture) {
				f.ipam.On("Allocate", testKey).Return(netip.Addr{}, errors.New("pool exhausted")).Once()
			},
			wantErr: "failed to allocate ip",
		},
		{
			name: "returns error when status update fails",
			svc:  newService(),
			setup: func(_ *testing.T, f *fixture) {
				f.ipam.On("Allocate", testKey).Return(netip.MustParseAddr(testIP), nil).Once()
				f.client.PrependReactor("update", "services", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("apiserver unavailable")
				})
			},
			wantErr: "failed to update service",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key := tt.key
			if key == "" {
				key = testKey
			}

			f := newFixture(t, tt.svc)
			if tt.setup != nil {
				tt.setup(t, f)
			}

			err := f.ctrl.reconcileService(t.Context(), key)

			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)

			if tt.wantIngress != nil {
				got, err := f.client.CoreV1().Services(testNamespace).Get(t.Context(), testName, metav1.GetOptions{})
				require.NoError(t, err)
				require.Equal(t, tt.wantIngress, got.Status.LoadBalancer.Ingress)
			}

			if tt.check != nil {
				tt.check(t, f)
			}
		})
	}
}

func TestReconcileService_Idempotent(t *testing.T) {
	f := newFixture(t, newService())

	f.ipam.On("Allocate", testKey).Return(netip.MustParseAddr(testIP), nil).Once()

	require.NoError(t, f.ctrl.reconcileService(t.Context(), testKey))

	// informer picks up the status update
	updated, err := f.client.CoreV1().Services(testNamespace).Get(t.Context(), testName, metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, f.svcIdx.Update(updated))

	require.NoError(t, f.ctrl.reconcileService(t.Context(), testKey))

	f.ipam.AssertNumberOfCalls(t, "Allocate", 1)
}

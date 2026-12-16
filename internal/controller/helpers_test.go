package controller

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/zapi-web/micro-metallb/internal/controller/mocks"
	"github.com/zapi-web/micro-metallb/internal/utils"
)

func newService(opts ...func(*corev1.Service)) *corev1.Service {
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testNamespace,
			Name:      testName,
		},
		Spec: corev1.ServiceSpec{
			Type:              corev1.ServiceTypeLoadBalancer,
			LoadBalancerClass: new(utils.LBClass),
		},
	}

	for _, opt := range opts {
		opt(svc)
	}

	return svc
}

func withDeletionTimestamp() func(*corev1.Service) {
	return func(s *corev1.Service) {
		now := metav1.NewTime(time.Now())
		s.DeletionTimestamp = &now
	}
}

type fixture struct {
	ctrl   *MicroLB
	client *fake.Clientset
	ipam   *mocks.IPAM
	svcIdx cache.Indexer
}

func newFixture(t *testing.T, svc *corev1.Service) *fixture {
	t.Helper()

	svcIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})

	var objs []runtime.Object
	if svc != nil {
		require.NoError(t, svcIdx.Add(svc))
		objs = append(objs, svc)
	}

	client := fake.NewClientset(objs...)
	ipam := mocks.NewIPAM(t)

	ctrl := New(client, ipam, workers)
	ctrl.svcLister = corelisters.NewServiceLister(svcIdx)

	return &fixture{ctrl: ctrl, client: client, ipam: ipam, svcIdx: svcIdx}
}

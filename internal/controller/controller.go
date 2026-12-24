package controller

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	"github.com/zapi-web/micro-metallb/internal/utils"
)

const workers = 1

type MicroLB struct {
	clientSet    kubernetes.Interface
	metrics      Metrics
	ipam         IPAM
	svcLister    corelisters.ServiceLister
	queue        workqueue.TypedRateLimitingInterface[string]
	wg           sync.WaitGroup
	workersCount int
}

func New(clientSet kubernetes.Interface, ipam IPAM, metrics Metrics, workersCount int) *MicroLB {
	if workersCount <= 0 {
		workersCount = workers
	}

	return &MicroLB{
		clientSet: clientSet,
		metrics:   metrics,
		ipam:      ipam,
		queue: workqueue.NewTypedRateLimitingQueue(
			workqueue.NewTypedItemExponentialFailureRateLimiter[string](
				5*time.Second,
				5*time.Minute,
			),
		),
		workersCount: workersCount,
	}
}

func (m *MicroLB) Start(ctx context.Context) error {
	factory := informers.NewSharedInformerFactory(m.clientSet, 0)
	serviceInformer := factory.Core().V1().Services().Informer()
	m.svcLister = factory.Core().V1().Services().Lister()

	_, err := serviceInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: m.enqueueService,
		UpdateFunc: func(_, newObj any) {
			m.enqueueService(newObj)
		},
		DeleteFunc: m.enqueueService,
	})

	if err != nil {
		return fmt.Errorf("failed to add event handler to service: %w", err)
	}

	factory.Start(ctx.Done())

	if !cache.WaitForCacheSync(ctx.Done(), serviceInformer.HasSynced) {
		return fmt.Errorf("failed to sync informer cache")
	}

	if err := m.ipamWarmUp(); err != nil {
		return err
	}
	m.metrics.SetAllocated(m.ipam.Len())

	for range m.workersCount {
		m.wg.Go(func() {
			m.runWorker(ctx)
		})
	}

	return nil
}

func (m *MicroLB) Stop() {
	slog.Info("shutting down queue...")
	m.queue.ShutDown()
	m.wg.Wait()
	slog.Info("all workers drained successfully")
}

func (m *MicroLB) enqueueService(obj any) {
	utils.EnqueueService(m.queue, obj)
}

func (m *MicroLB) ipamWarmUp() error {
	services, err := m.svcLister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("failed to list services for IPAM warmup: %w", err)
	}

	for _, svc := range services {
		if !utils.IsOurLoadBalancer(svc) || len(svc.Status.LoadBalancer.Ingress) == 0 {
			continue
		}
		key, err := cache.MetaNamespaceKeyFunc(svc)
		if err != nil {
			continue
		}
		if err := m.ipam.Reserve(key, svc.Status.LoadBalancer.Ingress[0].IP); err != nil {
			slog.Warn("skipping invalid/stale IP during warmup", "key", key, "err", err)
		}
	}

	return nil
}

func (m *MicroLB) runWorker(ctx context.Context) {
	recServ := func(item string) (err error) {
		start := time.Now()
		defer func() {
			m.queue.Done(item)
			m.metrics.ObserveReconcile(time.Since(start), err)
		}()
		reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return m.reconcileService(reqCtx, item)
	}

	for {
		item, shutdown := m.queue.Get()

		if shutdown {
			return
		}

		err := recServ(item)

		if err != nil {
			slog.ErrorContext(ctx, "failed to reconcile service", "key", item, "err", err)
			m.queue.AddRateLimited(item)
		} else {
			m.queue.Forget(item)
		}
	}
}

func (m *MicroLB) reconcileService(ctx context.Context, item string) error {
	defer func() { m.metrics.SetAllocated(m.ipam.Len()) }()

	ns, name, err := cache.SplitMetaNamespaceKey(item)
	if err != nil {
		return nil //nolint:nilerr // malformed queue key: drop it instead of retrying forever
	}

	svc, err := m.svcLister.Services(ns).Get(name)
	if apierrors.IsNotFound(err) {
		m.ipam.Release(item)
		return nil
	}
	if err != nil {
		return err
	}
	if !utils.IsOurLoadBalancer(svc) {
		m.ipam.Release(item)
		return nil
	}

	if !svc.DeletionTimestamp.IsZero() {
		return nil
	}

	if len(svc.Status.LoadBalancer.Ingress) == 0 {
		if _, err := m.allocateVIP(ctx, svc, item); err != nil {
			return fmt.Errorf("failed to allocate ip: %w", err)
		}
	}

	return nil
}

func (m *MicroLB) allocateVIP(ctx context.Context, svc *corev1.Service, item string) (_ netip.Addr, returnErr error) {
	defer func() {
		if returnErr != nil {
			m.metrics.IncAllocationError()
		} else {
			m.metrics.IncAllocationSuccess()
		}
	}()

	receivedIP, err := m.ipam.Allocate(item)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("failed to allocate IP to LoadBalancer %s: %w", item, err)
	}

	svc = svc.DeepCopy()
	svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{
		{
			IP: receivedIP.String(),
		},
	}

	_, err = m.clientSet.CoreV1().Services(svc.Namespace).UpdateStatus(
		ctx,
		svc,
		metav1.UpdateOptions{},
	)

	if err != nil {
		return netip.Addr{}, fmt.Errorf("failed to update service %s: %w", item, err)
	}

	return receivedIP, nil
}

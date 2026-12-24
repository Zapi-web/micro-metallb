package speaker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"
	discoveryListers "k8s.io/client-go/listers/discovery/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	"github.com/zapi-web/micro-metallb/internal/domain"
	"github.com/zapi-web/micro-metallb/internal/utils"
)

const workers = 1

type Speaker struct {
	clientSet      kubernetes.Interface
	announcer      VIPAnnouncer
	manager        DataManager
	checker        BackendChecker
	metrics        Metrics
	svcLister      corelisters.ServiceLister
	endpointLister discoveryListers.EndpointSliceLister
	queue          workqueue.TypedRateLimitingInterface[string]
	programmed     map[string][]domain.Service
	registered     map[string]map[domain.Backend]struct{}
	programmedMu   sync.Mutex
	wg             sync.WaitGroup
	workersCount   int
}

func New(
	clientSet kubernetes.Interface,
	dataManager DataManager,
	announcer VIPAnnouncer,
	checker BackendChecker,
	metrics Metrics,
	workersCount int,
) *Speaker {
	if workersCount <= 0 {
		workersCount = workers
	}

	return &Speaker{
		clientSet: clientSet,
		manager:   dataManager,
		announcer: announcer,
		metrics:   metrics,
		checker:   checker,
		queue: workqueue.NewTypedRateLimitingQueue(
			workqueue.NewTypedItemExponentialFailureRateLimiter[string](
				5*time.Second,
				5*time.Minute,
			),
		),
		programmed:   make(map[string][]domain.Service),
		registered:   make(map[string]map[domain.Backend]struct{}),
		workersCount: workersCount,
	}
}

func (s *Speaker) Start(ctx context.Context) error {
	factory := informers.NewSharedInformerFactory(s.clientSet, 0)
	serviceInformer := factory.Core().V1().Services().Informer()
	endpointInformer := factory.Discovery().V1().EndpointSlices().Informer()
	s.svcLister = factory.Core().V1().Services().Lister()
	s.endpointLister = factory.Discovery().V1().EndpointSlices().Lister()

	_, err := serviceInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: s.enqueueService,
		UpdateFunc: func(_, newObj any) {
			s.enqueueService(newObj)
		},
		DeleteFunc: s.enqueueService,
	})

	if err != nil {
		return fmt.Errorf("failed to add event handler to service: %w", err)
	}

	_, err = endpointInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: s.enqueueEndpointSlice,
		UpdateFunc: func(_, newObj any) {
			s.enqueueEndpointSlice(newObj)
		},
		DeleteFunc: s.enqueueEndpointSlice,
	})

	if err != nil {
		return fmt.Errorf("failed to add event handler to endpointSlice: %w", err)
	}

	factory.Start(ctx.Done())

	if !cache.WaitForCacheSync(ctx.Done(), serviceInformer.HasSynced, endpointInformer.HasSynced) {
		return fmt.Errorf("failed to sync informer cache")
	}

	workerCtx := context.WithoutCancel(ctx)
	for range s.workersCount {
		s.wg.Go(func() {
			s.runWorker(workerCtx)
		})
	}

	return nil
}

func (s *Speaker) Stop() {
	slog.Info("shutting down queue...")
	s.queue.ShutDown()
	s.wg.Wait()
	slog.Info("all workers drained successfully")
}

func (s *Speaker) enqueueService(obj any) {
	utils.EnqueueService(s.queue, obj)
}

func (s *Speaker) enqueueEndpointSlice(obj any) {
	utils.EnqueueEndpointSlice(s.queue, obj)
}

func (s *Speaker) reconcile(ctx context.Context, item string) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	ns, name, err := cache.SplitMetaNamespaceKey(item)
	if err != nil {
		return nil //nolint:nilerr // malformed queue key: drop it instead of retrying forever
	}

	svc, err := s.svcLister.Services(ns).Get(name)
	if apierrors.IsNotFound(err) {
		return s.cleanup(ctx, item)
	}
	if err != nil {
		return err
	}
	if !utils.IsOurLoadBalancer(svc) {
		return s.cleanup(ctx, item)
	}
	if !svc.DeletionTimestamp.IsZero() {
		return nil
	}

	var vip netip.Addr
	if len(svc.Status.LoadBalancer.Ingress) == 0 {
		slog.DebugContext(ctx, "service has no VIP yet, waiting for controller", "key", item)
		return nil
	}

	vip, err = netip.ParseAddr(svc.Status.LoadBalancer.Ingress[0].IP)
	if err != nil {
		return fmt.Errorf("invalid VIP in status: %w", err)
	}

	backends, err := utils.ListReadyBackends(s.endpointLister, svc)
	if err != nil {
		return fmt.Errorf("failed to get ready backend ips: %w", err)
	}

	s.registerBackends(item, backends)

	var services []domain.Service
	for i, port := range svc.Spec.Ports {
		if err := ctx.Err(); err != nil {
			return err
		}
		proto, ok := utils.ProtocolToNum(port.Protocol)
		if !ok || i >= len(backends) {
			continue
		}
		if port.Port < 1 || port.Port > 65535 {
			return fmt.Errorf("invalid service port %d", port.Port)
		}

		backs, err := s.healthyBackends(backends[i])
		if err != nil {
			return fmt.Errorf("failed to check backend health: %w", err)
		}

		s.metrics.SetServiceBackends(item, protocolLabel(proto), uint16(port.Port), len(backends[i]), len(backs))

		if len(backs) == 0 {
			if err := s.manager.DeleteService(domain.Service{
				VIP:      vip,
				Protocol: proto,
				Port:     uint16(port.Port),
			}); err != nil {
				return fmt.Errorf("failed to delete service, need retry: %w", err)
			}
			continue
		}

		service := domain.Service{
			VIP:      vip,
			Protocol: proto,
			Port:     uint16(port.Port),
			Backends: backs,
		}

		if err := s.manager.UpsertService(service); err != nil {
			return err
		}
		services = append(services, service)
	}

	s.programmedMu.Lock()
	old := s.programmed[item]
	s.programmedMu.Unlock()

	var failed []domain.Service
	for _, prev := range old {
		if err := ctx.Err(); err != nil {
			return err
		}
		if utils.ContainsService(services, prev) {
			continue
		}
		if err := s.manager.DeleteService(prev); err != nil {
			slog.WarnContext(ctx, "failed to delete stale frontend, will retry", "key", item, "err", err)
			failed = append(failed, prev)
		}
	}

	s.programmedMu.Lock()
	if len(failed) == 0 {
		s.programmed[item] = services
	} else {
		next := make([]domain.Service, 0, len(services)+len(failed))
		next = append(next, services...)
		next = append(next, failed...)
		s.programmed[item] = next
	}
	s.programmedMu.Unlock()

	if len(failed) > 0 {
		return fmt.Errorf("failed to delete %d stale frontend(s)", len(failed))
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if len(services) > 0 {
		if err := s.announcer.Announce(vip); err != nil {
			s.metrics.IncAnnounceError()
			return err
		}
	} else {
		if err := s.announcer.Withdraw(vip); err != nil {
			s.metrics.IncWithdrawError()
			return err
		}
	}

	return nil
}

func (s *Speaker) registerBackends(item string, backends [][]domain.Backend) {
	desired := make(map[domain.Backend]struct{})
	for _, list := range backends {
		for _, backend := range list {
			desired[backend] = struct{}{}
		}
	}

	s.programmedMu.Lock()
	current := s.registered[item]
	var toAdd, toRemove []domain.Backend
	for backend := range desired {
		if _, ok := current[backend]; !ok {
			toAdd = append(toAdd, backend)
		}
	}
	for backend := range current {
		if _, ok := desired[backend]; !ok {
			toRemove = append(toRemove, backend)
		}
	}
	if len(desired) == 0 {
		delete(s.registered, item)
	} else {
		s.registered[item] = desired
	}
	s.programmedMu.Unlock()

	for _, backend := range toAdd {
		s.checker.AddBackend(backend)
	}
	for _, backend := range toRemove {
		s.checker.RemoveBackend(backend)
	}
}

func (s *Speaker) OnBackendStatusChanged(backend domain.Backend) {
	s.programmedMu.Lock()
	keys := make([]string, 0, 1)
	for item, backends := range s.registered {
		if _, ok := backends[backend]; ok {
			keys = append(keys, item)
		}
	}
	s.programmedMu.Unlock()

	for _, key := range keys {
		s.queue.Add(key)
	}
}

func (s *Speaker) healthyBackends(backends []domain.Backend) ([]domain.Backend, error) {
	healthy := make([]domain.Backend, 0, len(backends))

	for _, backend := range backends {
		alive, err := s.checker.GetStatus(backend)

		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				continue
			}
			return nil, err
		}
		if alive {
			healthy = append(healthy, backend)
		}
	}

	return healthy, nil
}

func (s *Speaker) runWorker(ctx context.Context) {
	reconcile := func(item string) (err error) {
		start := time.Now()
		defer func() {
			s.queue.Done(item)
			s.metrics.ObserveReconcile(time.Since(start), err)
		}()

		reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return s.reconcile(reqCtx, item)
	}

	for {
		item, shutdown := s.queue.Get()
		if shutdown {
			return
		}
		if err := ctx.Err(); err != nil {
			s.queue.Done(item)
			return
		}

		err := reconcile(item)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				s.queue.Forget(item)
				continue
			}
			slog.ErrorContext(ctx, "failed to reconcile service", "key", item, "err", err)
			s.queue.AddRateLimited(item)
		} else {
			s.queue.Forget(item)
		}
	}
}

func (s *Speaker) cleanup(ctx context.Context, item string) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	s.programmedMu.Lock()
	entries := s.programmed[item]
	delete(s.programmed, item)
	registered := s.registered[item]
	delete(s.registered, item)
	s.programmedMu.Unlock()

	for backend := range registered {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.checker.RemoveBackend(backend)
	}

	seen := make(map[netip.Addr]struct{}, len(entries))
	var errs []error
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		if err := s.manager.DeleteService(e); err != nil {
			errs = append(errs, err)
		}
		if _, ok := seen[e.VIP]; ok {
			continue
		}
		seen[e.VIP] = struct{}{}
		s.metrics.DeleteServiceBackends(item, protocolLabel(uint8(e.Port)), e.Port)
		if err := s.announcer.Withdraw(e.VIP); err != nil {
			s.metrics.IncWithdrawError()
			errs = append(errs, err)
		}
	}

	if len(errs) > 0 {
		return errors.Join(errs...)
	}

	return nil
}

func protocolLabel(port uint8) string {
	switch port {
	case domain.ProtoTCP:
		return "tcp"
	case domain.ProtoUDP:
		return "udp"
	default:
		return "another"
	}
}

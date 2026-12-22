package utils

import (
	"fmt"
	"log/slog"
	"net/netip"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
	discoveryListers "k8s.io/client-go/listers/discovery/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	"github.com/zapi-web/micro-metallb/internal/domain"
)

const LBClass = "micro-metallb"

// IsOurLoadBalancer reports whether svc is a LoadBalancer owned by this controller.
func IsOurLoadBalancer(svc *corev1.Service) bool {
	if svc.Spec.Type != corev1.ServiceTypeLoadBalancer {
		return false
	}
	return svc.Spec.LoadBalancerClass != nil && *svc.Spec.LoadBalancerClass == LBClass
}

// ProtocolToNum maps a Kubernetes protocol to the data-plane protocol number.
func ProtocolToNum(p corev1.Protocol) (uint8, bool) {
	switch p {
	case corev1.ProtocolTCP:
		return domain.ProtoTCP, true
	case corev1.ProtocolUDP:
		return domain.ProtoUDP, true
	case corev1.ProtocolSCTP:
		return 0, false
	default:
		return 0, false
	}
}

// ContainsService reports whether services contains target, matching by VIP+protocol+port.
func ContainsService(services []domain.Service, target domain.Service) bool {
	for _, s := range services {
		if s.VIP == target.VIP && s.Protocol == target.Protocol && s.Port == target.Port {
			return true
		}
	}
	return false
}

// ListReadyBackends lists EndpointSlices for svc and resolves ready backends per service port.
func ListReadyBackends(lister discoveryListers.EndpointSliceLister, svc *corev1.Service) ([][]domain.Backend, error) {
	selector := labels.SelectorFromSet(labels.Set{
		discoveryv1.LabelServiceName: svc.Name,
	})
	slices, err := lister.EndpointSlices(svc.Namespace).List(selector)
	if err != nil {
		return nil, fmt.Errorf("failed to list endpointslices in %s: %w", svc.Namespace, err)
	}

	return readyBackends(svc, slices), nil
}

// readyBackends resolves ready IPv4 backends per service port from the given EndpointSlices.
func readyBackends(svc *corev1.Service, slices []*discoveryv1.EndpointSlice) [][]domain.Backend {
	backends := make([][]domain.Backend, len(svc.Spec.Ports))
	seen := make([]map[domain.Backend]struct{}, len(svc.Spec.Ports))
	for i := range seen {
		seen[i] = make(map[domain.Backend]struct{})
	}

	for _, slice := range slices {
		if slice.AddressType != discoveryv1.AddressTypeIPv4 {
			continue
		}

		var ips []netip.Addr
		for _, ep := range slice.Endpoints {
			if !isReady(ep) {
				continue
			}
			for _, address := range ep.Addresses {
				ip, err := netip.ParseAddr(address)
				if err != nil || !ip.Is4() {
					continue
				}
				ips = append(ips, ip)
			}
		}
		if len(ips) == 0 {
			continue
		}

		for i, svcPort := range svc.Spec.Ports {
			if _, ok := ProtocolToNum(svcPort.Protocol); !ok {
				continue
			}

			var port uint16
			var ok bool

			for _, epPort := range slice.Ports {
				if epPort.Port == nil || *epPort.Port < 1 || *epPort.Port > 65535 {
					continue
				}
				if epPort.Protocol != nil && *epPort.Protocol != svcPort.Protocol {
					continue
				}
				if svcPort.Name != "" {
					if epPort.Name == nil || *epPort.Name != svcPort.Name {
						continue
					}
				} else if len(slice.Ports) > 1 {
					if epPort.Name != nil && *epPort.Name != "" {
						continue
					}
				}

				port = uint16(*epPort.Port)
				ok = true
				break
			}

			if !ok && svcPort.TargetPort.Type == intstr.Int {
				if p := svcPort.TargetPort.IntVal; p >= 1 && p <= 65535 {
					port = uint16(p)
					ok = true
				}
			}

			if !ok {
				slog.Warn("no resolved endpoint port for service port",
					"service", svc.Namespace+"/"+svc.Name,
					"port", svcPort.Name,
					"targetPort", svcPort.TargetPort.String())
				continue
			}

			for _, ip := range ips {
				be := domain.Backend{IP: ip, Port: port}
				if _, exists := seen[i][be]; exists {
					continue
				}
				seen[i][be] = struct{}{}
				backends[i] = append(backends[i], be)
			}
		}
	}

	return backends
}

func isReady(ep discoveryv1.Endpoint) bool {
	ready := ep.Conditions.Ready != nil && *ep.Conditions.Ready
	term := ep.Conditions.Terminating != nil && *ep.Conditions.Terminating
	return ready && !term
}

// EnqueueService adds the Service's namespace/name key to q.
func EnqueueService(q workqueue.TypedRateLimitingInterface[string], obj any) {
	key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj)
	if err != nil {
		slog.Warn("failed to extract key", "err", err)
		return
	}

	q.Add(key)
}

// EnqueueEndpointSlice adds the owning Service's namespace/name key to q.
func EnqueueEndpointSlice(q workqueue.TypedRateLimitingInterface[string], obj any) {
	if d, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = d.Obj
	}

	slice, ok := obj.(*discoveryv1.EndpointSlice)
	if !ok {
		return
	}

	svcName := slice.Labels[discoveryv1.LabelServiceName]
	if svcName == "" {
		return
	}

	q.Add(slice.Namespace + "/" + svcName)
}

package utils

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	"github.com/zapi-web/micro-metallb/internal/domain"
)

func TestIsOurLoadBalancer(t *testing.T) {
	class := func(c string) *string { return &c }

	tests := []struct {
		name string
		svc  *corev1.Service
		want bool
	}{
		{
			name: "LoadBalancer with matching class",
			svc: &corev1.Service{
				Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer, LoadBalancerClass: class(LBClass)},
			},
			want: true,
		},
		{
			name: "LoadBalancer without class",
			svc:  &corev1.Service{Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer}},
			want: false,
		},
		{
			name: "LoadBalancer with another class",
			svc: &corev1.Service{
				Spec: corev1.ServiceSpec{
					Type:              corev1.ServiceTypeLoadBalancer,
					LoadBalancerClass: class("metallb.io/metallb"),
				},
			},
			want: false,
		},
		{
			name: "LoadBalancer with empty class",
			svc: &corev1.Service{
				Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer, LoadBalancerClass: class("")},
			},
			want: false,
		},
		{
			name: "ClusterIP with matching class",
			svc: &corev1.Service{
				Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP, LoadBalancerClass: class(LBClass)},
			},
			want: false,
		},
		{
			name: "NodePort with matching class",
			svc: &corev1.Service{
				Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeNodePort, LoadBalancerClass: class(LBClass)},
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, IsOurLoadBalancer(tt.svc))
		})
	}
}

func TestProtocolToNum(t *testing.T) {
	proto, ok := ProtocolToNum(corev1.ProtocolTCP)
	require.True(t, ok)
	require.Equal(t, domain.ProtoTCP, proto)

	proto, ok = ProtocolToNum(corev1.ProtocolUDP)
	require.True(t, ok)
	require.Equal(t, domain.ProtoUDP, proto)

	_, ok = ProtocolToNum(corev1.ProtocolSCTP)
	require.False(t, ok)
}

func TestContainsService(t *testing.T) {
	vip := netip.MustParseAddr("192.168.1.10")
	services := []domain.Service{{VIP: vip, Protocol: domain.ProtoTCP, Port: 80}}

	require.True(t, ContainsService(services, domain.Service{VIP: vip, Protocol: domain.ProtoTCP, Port: 80}))
	require.False(t, ContainsService(services, domain.Service{VIP: vip, Protocol: domain.ProtoUDP, Port: 80}))
	require.False(t, ContainsService(services, domain.Service{VIP: vip, Protocol: domain.ProtoTCP, Port: 443}))
	require.False(t, ContainsService(nil, domain.Service{VIP: vip, Protocol: domain.ProtoTCP, Port: 80}))
}

// SPDX-License-Identifier: GPL-2.0

#include "vmlinux.h"
#include <bpf/bpf_helpers.h>
#include <bpf/bpf_endian.h>

#define ETH_P_IP      0x0800
#define IP_MF         0x2000
#define IP_OFFSET     0x1FFF
#define MAX_BACKENDS  64
#define CT_PROBE_MAX  32
#define AF_INET       2

struct lb_key {
	__be32 vip;    // destination virtual IP
	__be16 dport;  // service port
	__u8   proto;  // IPPROTO_TCP / IPPROTO_UDP
	__u8   pad;
};

struct lb_backend {
	__be32 ip;
	__be16 port;
	__u16  pad;
};

struct lb_service {
	__u32 count;                       // active backends
	__u32 rr;                          // round-robin cursor
	struct lb_backend backends[MAX_BACKENDS];
};

// 5-tuple as it appears in the packet (both directions).
struct ct_key {
	__be32 saddr;
	__be32 daddr;
	__be16 sport;
	__be16 dport;
	__u8   proto;
	__u8   pad[3];
};

// Target tuple: where to rewrite the packet.
struct ct_val {
	__be32 saddr;
	__be32 daddr;
	__be16 sport;
	__be16 dport;
	__u32  pad;
};

struct lb_config {
	__be32 snat_ip;      // source IP the LB rewrites to (network order)
	__be16 port_min;     // SNAT port range (network order)
	__be16 port_max;
	__u32  pad;
};

struct lb_stats {
	__u64 rx;        // TCP/UDP packets seen
	__u64 ct_hit;    // matched an existing flow
	__u64 new_flow;  // new flow created
	__u64 tx;        // forwarded (redirected)
	__u64 no_svc;    // TCP/UDP but not one of our services
	__u64 snat_fail; // could not allocate a SNAT port
	__u64 frag;      // fragmented (unsupported, passed through)
	__u64 fib_fail;  // no route / redirect failed
	__u64 local_pass; // delivered through host stack (local backend / non-ingress route)
};

struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 1024);
	__type(key, struct lb_key);
	__type(value, struct lb_service);
} lb_services SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_LRU_HASH);
	__uint(max_entries, 262144);
	__type(key, struct ct_key);
	__type(value, struct ct_val);
} lb_conntrack SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_ARRAY);
	__uint(max_entries, 1);
	__type(key, __u32);
	__type(value, struct lb_config);
} lb_cfg SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
	__uint(max_entries, 1);
	__type(key, __u32);
	__type(value, struct lb_stats);
} lb_stats SEC(".maps");

enum {
	ST_RX = 0,
	ST_CT_HIT,
	ST_NEW_FLOW,
	ST_TX,
	ST_NO_SVC,
	ST_SNAT_FAIL,
	ST_FRAG,
	ST_FIB_FAIL,
	ST_LOCAL_PASS,
};

static __always_inline void stats_inc(__u32 idx) {
	__u32 key = 0;
	struct lb_stats *st = bpf_map_lookup_elem(&lb_stats, &key);
	if (!st)
		return;

	switch (idx) {
	case ST_RX:        st->rx++;        break;
	case ST_CT_HIT:    st->ct_hit++;    break;
	case ST_NEW_FLOW:  st->new_flow++;  break;
	case ST_TX:        st->tx++;        break;
	case ST_NO_SVC:    st->no_svc++;    break;
	case ST_SNAT_FAIL: st->snat_fail++; break;
	case ST_FRAG:      st->frag++;      break;
	case ST_FIB_FAIL:  st->fib_fail++;  break;
	case ST_LOCAL_PASS: st->local_pass++; break;
	}
}

static __always_inline __sum16 csum_fold(__wsum csum) {
	__wsum sum = (csum & 0xffff) + (csum >> 16);
	sum = (sum & 0xffff) + (sum >> 16);
	return (__sum16)~sum;
}

static __always_inline __wsum csum_unfold(__sum16 sum) {
	return (__wsum)(__u16)~sum;
}

static __always_inline void csum_replace2(__sum16 *sum, __be16 old, __be16 new) {
	__wsum diff = (__wsum)(__u16)~old + (__wsum)(__u16)new;
	*sum = csum_fold(csum_unfold(*sum) + diff);
}

static __always_inline void csum_replace4(__sum16 *sum, __be32 old, __be32 new) {
	__wsum diff = bpf_csum_diff(&old, sizeof(old), &new, sizeof(new), 0);
	*sum = csum_fold(csum_unfold(*sum) + diff);
}

static __always_inline __u32 flow_hash(__be32 saddr, __be32 daddr, __be16 sport, __be16 dport, __u8 proto) {
	__u32 h = 2166136261u;
	h = (h ^ saddr) * 16777619u;
	h = (h ^ daddr) * 16777619u;
	h = (h ^ sport) * 16777619u;
	h = (h ^ dport) * 16777619u;
	h = (h ^ proto) * 16777619u;
	return h;
}

static __always_inline int rewrite_packet(void *data_end, struct iphdr *iph, void *l4,const struct ct_key *old, const struct ct_val *nw) {
	__be32 os = old->saddr, od = old->daddr;
	__be16 osp = old->sport, odp = old->dport;
	__be32 ns = nw->saddr, nd = nw->daddr;
	__be16 nsp = nw->sport, ndp = nw->dport;

	/* IPv4 header: source/destination change (SNAT + DNAT). */
	if (os != ns)
		csum_replace4(&iph->check, os, ns);
	if (od != nd)
		csum_replace4(&iph->check, od, nd);

	iph->saddr = ns;
	iph->daddr = nd;

	if (old->proto == IPPROTO_TCP) {
		struct tcphdr *tcp = l4;
		if ((void *)(tcp + 1) > data_end) return -1;

		if (os != ns)
			csum_replace4(&tcp->check, os, ns);
		if (od != nd)
			csum_replace4(&tcp->check, od, nd);
		if (osp != nsp)
			csum_replace2(&tcp->check, osp, nsp);
		if (odp != ndp)
			csum_replace2(&tcp->check, odp, ndp);

		tcp->source = nsp;
		tcp->dest = ndp;
	} else {
		struct udphdr *udp = l4;
		if ((void *)(udp + 1) > data_end) return -1;

		/* checksum 0 means "no checksum" for IPv4 UDP; keep it 0. */
		if (udp->check != 0) {
			if (os != ns)
				csum_replace4(&udp->check, os, ns);
			if (od != nd)
				csum_replace4(&udp->check, od, nd);
			if (osp != nsp)
				csum_replace2(&udp->check, osp, nsp);
			if (odp != ndp)
				csum_replace2(&udp->check, odp, ndp);
		}

		udp->source = nsp;
		udp->dest = ndp;
	}

	return 0;
}

enum {
	FIB_OK = 0,    // route via ingress_ifindex, safe to redirect
	FIB_LOCAL = 1, // local backend or route via another interface: pass to stack
	FIB_FAIL = 2,  // no usable route
};

static __always_inline int fib_resolve(struct xdp_md *ctx, struct iphdr *iph,
				       const struct ct_val *nw,
				       struct bpf_fib_lookup *fib)
{
	fib->family      = AF_INET;
	fib->tos         = iph->tos;
	fib->l4_protocol = iph->protocol;
	fib->tot_len     = bpf_ntohs(iph->tot_len);
	fib->ifindex     = ctx->ingress_ifindex;
	fib->ipv4_src    = nw->saddr;
	fib->ipv4_dst    = nw->daddr;

	int ret = bpf_fib_lookup(ctx, fib, sizeof(*fib), 0);
	if (ret == BPF_FIB_LKUP_RET_NOT_FWDED)
		return FIB_LOCAL;
	if (ret != BPF_FIB_LKUP_RET_SUCCESS)
		return FIB_FAIL;
	if (fib->ifindex != ctx->ingress_ifindex)
		return FIB_LOCAL;
	return FIB_OK;
}

static __always_inline int send_fib(struct ethhdr *eth,
				    const struct bpf_fib_lookup *fib)
{
	__builtin_memcpy(eth->h_dest,   fib->dmac, sizeof(eth->h_dest));
	__builtin_memcpy(eth->h_source, fib->smac, sizeof(eth->h_source));

	stats_inc(ST_TX);
	return XDP_TX;
}

static __always_inline int select_target(struct iphdr *iph, __be16 sport, __be16 dport,
					 struct lb_service *svc, struct ct_key *fkey,
					 struct ct_val *fval, struct ct_key *rkey,
					 struct ct_val *rval, __u16 *pmin,
					 __u16 *pmax, __u32 *off)
{
	__u32 count = svc->count;
	if (count == 0 || count > MAX_BACKENDS)
		return 0;

	__u32 idx = __sync_fetch_and_add(&svc->rr, 1) % count;
	barrier_var(idx);
	if (idx >= MAX_BACKENDS)
		return 0;

	struct lb_backend *be = &svc->backends[idx];

	__u32 zero = 0;
	struct lb_config *cfg = bpf_map_lookup_elem(&lb_cfg, &zero);
	if (!cfg || !cfg->snat_ip)
		return 0;

	__u16 lo = bpf_ntohs(cfg->port_min);
	__u16 hi = bpf_ntohs(cfg->port_max);
	if (hi < lo || lo == 0)
		return 0;

	fkey->saddr = iph->saddr;
	fkey->daddr = iph->daddr;
	fkey->sport = sport;
	fkey->dport = dport;
	fkey->proto = iph->protocol;

	fval->saddr = cfg->snat_ip;   /* SNAT_IP */
	fval->daddr = be->ip;         /* backend */
	fval->dport = be->port;

	rkey->saddr = be->ip;
	rkey->daddr = cfg->snat_ip;
	rkey->sport = be->port;
	rkey->proto = iph->protocol;

	rval->saddr = iph->daddr;   /* VIP */
	rval->daddr = iph->saddr;   /* client */
	rval->sport = dport;        /* service port */
	rval->dport = sport;        /* client port */

	*pmin = lo;
	*pmax = hi;
	*off  = flow_hash(iph->saddr, iph->daddr, sport, dport, iph->protocol)
		% ((__u32)(hi - lo) + 1);

	return 1;
}

static __always_inline int commit_flow(struct ct_key *fkey, struct ct_val *fval,
				       struct ct_key *rkey, struct ct_val *rval,
				       __u16 pmin, __u16 pmax, __u32 off)
{
	__u32 range = (__u32)(pmax - pmin) + 1;

#pragma unroll
	for (int i = 0; i < CT_PROBE_MAX; i++) {
		__u16 p = pmin + (__u16)((off + (__u32)i) % range);
		__be16 np = bpf_htons(p);

		rkey->dport = np;
		fval->sport = np;

		/* Reverse entry first: it claims the SNAT port. */
		if (bpf_map_update_elem(&lb_conntrack, rkey, rval, BPF_NOEXIST) != 0)
			continue;

		/* Forward entry; if a concurrent CPU won the race, use its value. */
		if (bpf_map_update_elem(&lb_conntrack, fkey, fval, BPF_NOEXIST) != 0) {
			struct ct_val *ex = bpf_map_lookup_elem(&lb_conntrack, fkey);
			bpf_map_delete_elem(&lb_conntrack, rkey);
			if (!ex)
				return 0;
			*fval = *ex;
		}
		return 1;
	}

	return 0;
}

SEC("xdp")
int xdp_lb(struct xdp_md *ctx) {
   	void *data_end = (void *)(long)ctx->data_end;
	void *data = (void *)(long)ctx->data;

	struct ethhdr *eth = data;
	if ((void *)(eth + 1) > data_end)
		return XDP_PASS;

	if (eth->h_proto != bpf_htons(ETH_P_IP))
		return XDP_PASS;

	struct iphdr *iph = (void *)(eth + 1);
	if ((void *)(iph + 1) > data_end)
		return XDP_PASS;

	if (iph->version != 4)
		return XDP_PASS;

	/* NAT cannot reassemble fragments; pass them through untouched. */
	if (iph->frag_off & bpf_htons(IP_MF | IP_OFFSET)) {
		stats_inc(ST_FRAG);
		return XDP_PASS;
	}

	__u8 proto = iph->protocol;
	if (proto != IPPROTO_TCP && proto != IPPROTO_UDP)
		return XDP_PASS;

	__u32 ihl = iph->ihl * 4;
	if (ihl < sizeof(*iph))
		return XDP_PASS;

	void *l4 = (void *)iph + ihl;
	__be16 sport, dport;
	if (proto == IPPROTO_TCP) {
		struct tcphdr *tcp = l4;
		if ((void *)(tcp + 1) > data_end)
			return XDP_PASS;
		sport = tcp->source;
		dport = tcp->dest;
	} else {
		struct udphdr *udp = l4;
		if ((void *)(udp + 1) > data_end)
			return XDP_PASS;
		sport = udp->source;
		dport = udp->dest;
	}

	stats_inc(ST_RX);

	struct ct_key k = {
		.saddr = iph->saddr,
		.daddr = iph->daddr,
		.sport = sport,
		.dport = dport,
		.proto = proto,
	};

	struct ct_val *cv = bpf_map_lookup_elem(&lb_conntrack, &k);
	if (cv) {
		struct bpf_fib_lookup fib = {};

		if (fib_resolve(ctx, iph, cv, &fib) != FIB_OK) {
			stats_inc(ST_FIB_FAIL);
			return XDP_PASS;
		}
		if (rewrite_packet(data_end, iph, l4, &k, cv))
			return XDP_PASS;
		stats_inc(ST_CT_HIT);
		return send_fib(eth, &fib);
	}

	/* 2. New flow: only if we have a service for this VIP:port:proto. */
	struct lb_key sk = {
		.vip = iph->daddr,
		.dport = dport,
		.proto = proto,
	};
	struct lb_service *svc = bpf_map_lookup_elem(&lb_services, &sk);
	if (!svc) {
		stats_inc(ST_NO_SVC);
		return XDP_PASS;
	}

	struct ct_key fkey = {};
	struct ct_val fval = {};
	struct ct_key rkey = {};
	struct ct_val rval = {};
	__u16 pmin = 0, pmax = 0;
	__u32 off = 0;

	if (!select_target(iph, sport, dport, svc, &fkey, &fval, &rkey, &rval,
			   &pmin, &pmax, &off)) {
		stats_inc(ST_SNAT_FAIL);
		return XDP_DROP;
	}

	struct bpf_fib_lookup fib = {};
	int fib_rc = fib_resolve(ctx, iph, &fval, &fib);
	if (fib_rc == FIB_LOCAL) {
		stats_inc(ST_LOCAL_PASS);
		return XDP_PASS;
	}
	if (fib_rc != FIB_OK) {
		stats_inc(ST_FIB_FAIL);
		return XDP_PASS;
	}

	if (!commit_flow(&fkey, &fval, &rkey, &rval, pmin, pmax, off)) {
		stats_inc(ST_SNAT_FAIL);
		return XDP_DROP;
	}

	if (rewrite_packet(data_end, iph, l4, &fkey, &fval))
		return XDP_PASS;
	stats_inc(ST_NEW_FLOW);
	return send_fib(eth, &fib);
}

char LICENSE[] SEC("license") = "GPL";

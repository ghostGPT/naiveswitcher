package types

// TargetKind comes from the original SOCKS request. A hostname does not
// identify the family subsequently used by a remote resolver.
type TargetKind uint8

const (
	TargetUnknown TargetKind = iota
	TargetIPv4
	TargetIPv6
	TargetDomain
)

type TargetCounts struct {
	TCP         uint64 `json:"tcp"`
	UDP         uint64 `json:"udp"`
	Failures    int    `json:"failures"`
	Unconfirmed int    `json:"unconfirmed"`
}

type TargetStats struct {
	IPv4    TargetCounts `json:"ipv4"`
	IPv6    TargetCounts `json:"ipv6"`
	Domain  TargetCounts `json:"domain"`
	Unknown TargetCounts `json:"unknown"`
}

func (t *TargetStats) counts(kind TargetKind) *TargetCounts {
	switch kind {
	case TargetIPv4:
		return &t.IPv4
	case TargetIPv6:
		return &t.IPv6
	case TargetDomain:
		return &t.Domain
	default:
		return &t.Unknown
	}
}

// Count one completed TCP connection or one newly established UDP flow,
// never individual packets. Counters belong to this Naive process only.
func (s *GlobalState) RecordFlow(generation uint64, kind TargetKind, udp bool) {
	h := &s.health
	h.mu.Lock()
	defer h.mu.Unlock()
	if generation != h.generation {
		return
	}
	c := h.targets.counts(kind)
	if udp {
		c.UDP++
	} else {
		c.TCP++
	}
}

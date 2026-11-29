package punch

import (
	"net"
	"os"
	"testing"
	"time"

	"p2p/core/protocol"
	"p2p/core/stun"
)

// P2P_PARAMSWEEP=1 go test ./core/punch -run TestParamSweepAgainstRivalConfig -v
//
// Compares the live-validated local parameters against the ones the other
// implementation proposed, on the same simulated destination-rotating CGNAT, so
// the choice rests on measured time-to-direct rather than on either author's
// confidence. It is opt-in because it is a measurement, not an assertion: the
// numbers move with machine load, and a CI job that turns them red would teach
// nothing.

type sweepParams struct {
	name       string
	sockets    int
	spray      int
	probeMs    int
	escalateMs int
	sprayIPMax int
}

var localTuned = sweepParams{"local(128/1024/200ms/3s/64)", 128, 1024, 200, 3000, 64}
var rivalTuned = sweepParams{"rival(192/512/60ms/2s/64)", 192, 512, 60, 2000, 64}

// sweepOne runs one trial on the rotating-pool scenario: the peer-direction
// egress IP is deliberately absent from the sampled candidate set, so only the
// announced pool plus the spray can reach it. Returns time to a direct link, or
// -1 when the trial failed inside the budget.
func sweepOne(t *testing.T, p sweepParams, budget time.Duration) time.Duration {
	t.Helper()
	in := &internet{owner: map[string]*nat{}}
	poolIP := []string{"127.0.4.212", "127.0.4.216", "127.0.4.220", "127.0.4.224"}
	announced := &net.IPNet{IP: net.ParseIP("127.0.4.208").To4(), Mask: net.CIDRMask(28, 32)}

	p4 := newNat(in, true, poolIP, p.sockets)
	p3 := newNat(in, false, []string{"127.9.0.3"}, 1)
	adv3 := p3[0].n.external(0, &net.UDPAddr{IP: net.ParseIP(poolIP[0]).To4(), Port: 1})
	egress := p4[0].n.external(0, adv3)

	// Sample two addresses that are NOT the egress: the hard case the announced
	// pool exists to solve.
	var cand []net.IP
	for _, s := range poolIP {
		ip := net.ParseIP(s).To4()
		if ip.Equal(egress.IP) {
			continue
		}
		if len(cand) < 2 {
			cand = append(cand, ip)
		}
	}
	adv4 := &net.UDPAddr{IP: cand[0], Port: 6000}

	id4, id3 := protocol.NewPeerID(), protocol.NewPeerID()
	ph4 := New(p4[0], id4, NATInfo{Type: stun.NatSymmetric, PublicAddr: adv4}, Config{
		PredictionSockets: p.sockets, PeerPortOffset: 2, SymmetricSpray: p.spray,
		ProbeIntervalMs: p.probeMs, PunchTimeoutMs: 9000, PunchPPS: 1000000, ProbeBackoffMs: 1,
		EscalateAfterMs: p.escalateMs, SprayIPMax: p.sprayIPMax,
	})
	ph4.Conns = asPC(p4)
	ph3 := New(p3[0], id3, NATInfo{Type: stun.NatPortRestrictedCone, PublicAddr: adv3}, Config{
		PredictionSockets: 1, SymmetricSpray: p.spray, ProbeIntervalMs: p.probeMs,
		PunchTimeoutMs: 9000, PunchPPS: 1000000, ProbeBackoffMs: 1, EscalateAfterMs: p.escalateMs, SprayIPMax: p.sprayIPMax,
	})
	ph3.Conns = asPC(p3)
	ph4.Start()
	ph3.Start()
	defer func() {
		closeAll(p4)
		closeAll(p3)
		ph4.Stop()
		ph3.Stop()
	}()
	ph4.AddPeer(id3, NATInfo{Type: stun.NatPortRestrictedCone, PublicAddr: adv3})
	ph3.AddPeer(id4, NATInfo{Type: stun.NatSymmetric, PublicAddr: adv4, PublicIPs: cand, PoolCIDR: announced})

	start := time.Now()
	deadline := start.Add(budget)
	for time.Now().Before(deadline) {
		ok4, t4 := ph4.Connected(id3)
		ok3, t3 := ph3.Connected(id4)
		if ok4 && ok3 && t4 == StatePunched && t3 == StatePunched {
			return time.Since(start)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return -1
}

// sweepHardOnHard runs a NAT4<->NAT4 pair, both sides announcing a pool: the
// double-filter case where more planted sockets and a wider spray can each help,
// so it is the scenario most favourable to the rival numbers.
func sweepHardOnHard(t *testing.T, p sweepParams, budget time.Duration) time.Duration {
	t.Helper()
	in := &internet{owner: map[string]*nat{}}
	poolA := []string{"127.0.6.10", "127.0.6.14", "127.0.6.18"}
	poolB := []string{"127.0.7.11", "127.0.7.15", "127.0.7.19"}
	a := newNat(in, true, poolA, p.sockets)
	b := newNat(in, true, poolB, p.sockets)
	idA, idB := protocol.NewPeerID(), protocol.NewPeerID()
	advA := &net.UDPAddr{IP: net.ParseIP(poolA[0]).To4(), Port: 6000}
	advB := &net.UDPAddr{IP: net.ParseIP(poolB[0]).To4(), Port: 6001}
	cfg := Config{PredictionSockets: p.sockets, PeerPortOffset: 2, SymmetricSpray: p.spray,
		ProbeIntervalMs: p.probeMs, PunchTimeoutMs: 9000, PunchPPS: 1000000, ProbeBackoffMs: 1,
		EscalateAfterMs: p.escalateMs, SprayIPMax: p.sprayIPMax}
	pa := New(a[0], idA, NATInfo{Type: stun.NatSymmetric, PublicAddr: advA}, cfg)
	pa.Conns = asPC(a)
	pbb := New(b[0], idB, NATInfo{Type: stun.NatSymmetric, PublicAddr: advB}, cfg)
	pbb.Conns = asPC(b)
	pa.Start()
	pbb.Start()
	defer func() {
		closeAll(a)
		closeAll(b)
		pa.Stop()
		pbb.Stop()
	}()
	pa.AddPeer(idB, NATInfo{Type: stun.NatSymmetric, PublicAddr: advB,
		PublicIPs: []net.IP{net.ParseIP(poolB[0]), net.ParseIP(poolB[1])},
		PoolCIDR:  &net.IPNet{IP: net.ParseIP("127.0.7.8").To4(), Mask: net.CIDRMask(29, 32)}})
	pbb.AddPeer(idA, NATInfo{Type: stun.NatSymmetric, PublicAddr: advA,
		PublicIPs: []net.IP{net.ParseIP(poolA[0]), net.ParseIP(poolA[1])},
		PoolCIDR:  &net.IPNet{IP: net.ParseIP("127.0.6.8").To4(), Mask: net.CIDRMask(29, 32)}})
	start := time.Now()
	for time.Now().Before(start.Add(budget)) {
		oa, ta := pa.Connected(idB)
		ob, tb := pbb.Connected(idA)
		if oa && ob && ta == StatePunched && tb == StatePunched {
			return time.Since(start)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return -1
}

// sweepNoPool is the case that rewards plant density over spray width: the peer
// announces no pool at all, so only observation points can be aimed at, and the
// only lever left is how many mappings each side plants.
func sweepNoPool(t *testing.T, p sweepParams, budget time.Duration) time.Duration {
	t.Helper()
	in := &internet{owner: map[string]*nat{}}
	poolIP := []string{"127.0.4.212", "127.0.4.216", "127.0.4.220"}
	p4 := newNat(in, true, poolIP, p.sockets)
	p3 := newNat(in, false, []string{"127.9.0.3"}, 1)
	adv3 := p3[0].n.external(0, &net.UDPAddr{IP: net.ParseIP(poolIP[0]).To4(), Port: 1})
	egress := p4[0].n.external(0, adv3)
	var cand []net.IP
	for _, x := range poolIP {
		ip := net.ParseIP(x).To4()
		if ip.Equal(egress.IP) {
			continue
		}
		if len(cand) < 2 {
			cand = append(cand, ip)
		}
	}
	adv4 := &net.UDPAddr{IP: cand[0], Port: 6000}
	id4, id3 := protocol.NewPeerID(), protocol.NewPeerID()
	ph4 := New(p4[0], id4, NATInfo{Type: stun.NatSymmetric, PublicAddr: adv4}, Config{
		PredictionSockets: p.sockets, PeerPortOffset: 2, SymmetricSpray: p.spray,
		ProbeIntervalMs: p.probeMs, PunchTimeoutMs: 9000, PunchPPS: 1000000, ProbeBackoffMs: 1,
		EscalateAfterMs: p.escalateMs, SprayIPMax: p.sprayIPMax})
	ph4.Conns = asPC(p4)
	ph3 := New(p3[0], id3, NATInfo{Type: stun.NatPortRestrictedCone, PublicAddr: adv3}, Config{
		PredictionSockets: 1, SymmetricSpray: p.spray, ProbeIntervalMs: p.probeMs,
		PunchTimeoutMs: 9000, PunchPPS: 1000000, ProbeBackoffMs: 1, EscalateAfterMs: p.escalateMs, SprayIPMax: p.sprayIPMax})
	ph3.Conns = asPC(p3)
	ph4.Start()
	ph3.Start()
	defer func() {
		closeAll(p4)
		closeAll(p3)
		ph4.Stop()
		ph3.Stop()
	}()
	ph4.AddPeer(id3, NATInfo{Type: stun.NatPortRestrictedCone, PublicAddr: adv3})
	// No PoolCIDR: the egress used toward the peer was never sampled.
	ph3.AddPeer(id4, NATInfo{Type: stun.NatSymmetric, PublicAddr: adv4, PublicIPs: cand})
	start := time.Now()
	for time.Now().Before(start.Add(budget)) {
		ok4, t4 := ph4.Connected(id3)
		ok3, t3 := ph3.Connected(id4)
		if ok4 && ok3 && t4 == StatePunched && t3 == StatePunched {
			return time.Since(start)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return -1
}

func TestParamSweepAgainstRivalConfig(t *testing.T) {
	if os.Getenv("P2P_PARAMSWEEP") == "" {
		t.Skip("opt-in measurement: run with P2P_PARAMSWEEP=1 (numbers depend on machine load)")
	}
	const trials = 8
	scenarios := []struct {
		name   string
		budget time.Duration
		run    func(*testing.T, sweepParams, time.Duration) time.Duration
	}{
		{"rotating pool, announced", 12 * time.Second, sweepOne},
		{"NAT4<->NAT4, both announced", 25 * time.Second, sweepHardOnHard},
		{"rotating pool, NOT announced", 12 * time.Second, sweepNoPool},
	}
	for _, sc := range scenarios {
		for _, p := range []sweepParams{localTuned, rivalTuned} {
			var hits int
			var total, worst time.Duration
			for i := 0; i < trials; i++ {
				d := sc.run(t, p, sc.budget)
				if d >= 0 {
					hits++
					total += d
					if d > worst {
						worst = d
					}
				}
			}
			mean := time.Duration(0)
			if hits > 0 {
				mean = total / time.Duration(hits)
			}
			t.Logf("%-28s %-30s success %d/%d  mean %-10v worst %-10v", sc.name, p.name, hits, trials, mean.Round(time.Millisecond), worst.Round(time.Millisecond))
		}
	}
}

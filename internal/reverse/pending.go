package reverse

import (
	"net"
	"net/netip"
	"sync"

	"github.com/devarashs/sluice/internal/limits"
)

// pendingSet bounds the tunnel connections that have not authenticated yet.
//
// When it is full it makes room instead of turning the newcomer away, because
// a peer that connects and says nothing is indistinguishable from a client
// about to speak, and refusing would let a handful of silent peers keep every
// real client out. Room is made at the expense of the source holding the most
// connections, oldest first: a real client finishes its handshake within a few
// round trips and is rarely the oldest or from the busiest source.
type pendingSet struct {
	max int

	mu       sync.Mutex
	entries  []*pendingConn // oldest first
	bySource map[netip.Prefix]int
}

type pendingConn struct {
	conn   net.Conn
	source netip.Prefix
}

func newPendingSet(max int) *pendingSet {
	return &pendingSet{max: max, bySource: make(map[netip.Prefix]int)}
}

// add admits conn. If that takes the set over its maximum, another connection
// is dropped from the set and closed, and displaced is true.
func (p *pendingSet) add(conn net.Conn) (entry *pendingConn, displaced bool) {
	entry = &pendingConn{conn: conn}
	if addr, ok := limits.ClientAddr(conn.RemoteAddr()); ok {
		entry.source = limits.ClientKey(addr)
	}

	p.mu.Lock()
	p.bySource[entry.source]++
	var victim *pendingConn
	if len(p.entries) >= p.max {
		for _, e := range p.entries {
			if victim == nil || p.bySource[e.source] > p.bySource[victim.source] {
				victim = e
			}
		}
		p.removeLocked(victim)
	}
	p.entries = append(p.entries, entry)
	p.mu.Unlock()

	if victim != nil {
		victim.conn.Close()
	}
	return entry, victim != nil
}

// remove takes entry out of the set. It reports false when the entry had
// already been displaced, in which case its connection is closed.
func (p *pendingSet) remove(entry *pendingConn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.removeLocked(entry)
}

func (p *pendingSet) removeLocked(entry *pendingConn) bool {
	for i, e := range p.entries {
		if e != entry {
			continue
		}
		p.entries = append(p.entries[:i], p.entries[i+1:]...)
		if p.bySource[entry.source]--; p.bySource[entry.source] == 0 {
			delete(p.bySource, entry.source)
		}
		return true
	}
	return false
}

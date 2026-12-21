// Copyright 2026 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package tcp

import (
	"encoding/binary"
	"fmt"
	"math"
	"net/netip"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	tcpinternal "gvisor.dev/gvisor/pkg/tcpip/internal/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/ports"
	"gvisor.dev/gvisor/pkg/tcpip/seqnum"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

// compactTWRecordSize is the fixed byte width of one serialized compactTimeWait record:
// 16B local IP + 16B remote IP + 2B local port + 2B remote port + 4B netProto +
// 4B rcvNxt + 4B sndNxt + 4B maxSentAck + 4B recentTS + 4B tsOffset + 4B recentTSAgeMs +
// 8B remainingNs + 2B rcvWnd + 2B ipv6HopLimit + 1B ipv4TTL + 1B tos + 1B flags + 4B mark.
const compactTWRecordSize = 83

// twPortProto keys the wildcard-bind port index for compact TIME-WAIT conflict checks.
type twPortProto struct {
	netProto tcpip.NetworkProtocolNumber
	port     uint16
}

// twPortAddr keys the concrete-address port index for compact TIME-WAIT conflict checks.
type twPortAddr struct {
	netProto tcpip.NetworkProtocolNumber
	addr     netip.Addr
	port     uint16
}

// compactTimeWait holds the minimal RFC 793/7323 state for a user-closed TCP
// connection in TIME-WAIT without retaining the full Endpoint object.
type compactTimeWait struct {
	id           stack.TransportEndpointID
	netProto     tcpip.NetworkProtocolNumber
	rcvNxt       seqnum.Value
	sndNxt       seqnum.Value
	maxSentAck   seqnum.Value
	rcvWnd       uint16
	sendTSOk     bool
	df           bool
	recentTS     uint32
	tsOffset     tcpinternal.TSOffset
	recentTSTime tcpip.MonotonicTime
	expiresAt    tcpip.MonotonicTime
	ipv4TTL      uint8
	ipv6HopLimit int16
	tos          uint8
	mark         uint32
	prev, next   *compactTimeWait
}

// timeWaitDuration returns the stack's configured TCP TIME-WAIT timeout.
func (p *protocol) timeWaitDuration() time.Duration {
	dur := DefaultTCPTimeWaitTimeout
	var twOpt tcpip.TCPTimeWaitTimeoutOption
	if err := p.stack.TransportProtocolOption(ProtocolNumber, &twOpt); err == nil {
		dur = time.Duration(twOpt)
	}
	return dur
}

// enterCompactTimeWait replaces a user-closed Endpoint with a compact record,
// releasing the full Endpoint and its PortManager entry so checkpoint size and
// save/restore time stay bounded under high close rates.
// +checklocks:ep.mu
func (p *protocol) enterCompactTimeWait(ep *Endpoint, dur time.Duration) bool {
	if !ep.closed || dur <= 0 || ep.snd == nil || ep.rcv == nil ||
		!ep.isRegistered || !ep.isPortReserved ||
		ep.boundBindToDevice != 0 ||
		len(ep.effectiveNetProtos) != 1 ||
		!ep.boundDest.IsValid() ||
		ep.boundPortFlags != (ports.Flags{}) {
		return false
	}
	now := p.stack.Clock().NowMonotonic()
	scaledWnd := min(ep.rcv.rcvWnd>>ep.rcv.RcvWndScale, math.MaxUint16)
	entry := &compactTimeWait{
		id:           ep.TransportEndpointInfo.ID,
		netProto:     ep.effectiveNetProtos[0],
		rcvNxt:       ep.rcv.RcvNxt,
		sndNxt:       ep.snd.SndNxt,
		maxSentAck:   ep.snd.MaxSentAck,
		rcvWnd:       uint16(scaledWnd),
		sendTSOk:     ep.SendTSOk,
		df:           ep.pmtud == tcpip.PMTUDiscoveryWant || ep.pmtud == tcpip.PMTUDiscoveryDo || ep.pmtud == tcpip.PMTUDiscoveryProbe,
		recentTS:     ep.RecentTS,
		tsOffset:     ep.TSOffset,
		recentTSTime: ep.recentTSTime,
		expiresAt:    now.Add(dur),
		ipv4TTL:      ep.ipv4TTL,
		ipv6HopLimit: ep.ipv6HopLimit,
		tos:          ep.sendTOS,
		mark:         ep.ops.GetMark(),
	}

	// Publish before releasing the PortManager reservation so there is no gap
	// where neither structure guards the 4-tuple.
	p.twMu.Lock()
	if p.twPaused {
		p.twMu.Unlock()
		return false
	}
	if p.tw == nil {
		p.tw = make(map[stack.TransportEndpointID]*compactTimeWait)
		p.twByPort = make(map[twPortProto]uint32)
		p.twByPortAddr = make(map[twPortAddr]uint32)
	}
	p.insertCompactTWLocked(entry)
	p.armEarlierTWTimerLocked(now, entry.expiresAt)
	p.twMu.Unlock()

	ep.transitionToStateCloseLocked()
	return true
}

// linkTWLocked inserts e into the expiry-ordered doubly linked list.
// +checklocks:p.twMu
func (p *protocol) linkTWLocked(e *compactTimeWait) {
	if p.twTail == nil {
		e.prev, e.next = nil, nil
		p.twHead, p.twTail = e, e
		return
	}
	if !e.expiresAt.Before(p.twTail.expiresAt) {
		e.prev, e.next = p.twTail, nil
		p.twTail.next = e
		p.twTail = e
		return
	}
	cur := p.twTail.prev
	for cur != nil && e.expiresAt.Before(cur.expiresAt) {
		cur = cur.prev
	}
	if cur == nil {
		e.prev, e.next = nil, p.twHead
		p.twHead.prev = e
		p.twHead = e
		return
	}
	e.prev, e.next = cur, cur.next
	cur.next.prev = e
	cur.next = e
}

// unlinkTWLocked removes e from the expiry-ordered doubly linked list.
// +checklocks:p.twMu
func (p *protocol) unlinkTWLocked(e *compactTimeWait) {
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		p.twHead = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		p.twTail = e.prev
	}
	e.prev, e.next = nil, nil
}

// insertCompactTWLocked stores entry in tw, the expiry list, and the port indexes.
// +checklocks:p.twMu
func (p *protocol) insertCompactTWLocked(entry *compactTimeWait) {
	if old, existed := p.tw[entry.id]; existed {
		p.unlinkTWLocked(old)
		p.decTWPortLocked(old.netProto, old.id.Local)
	}
	p.tw[entry.id] = entry
	p.linkTWLocked(entry)
	p.twByPort[twPortProto{netProto: entry.netProto, port: entry.id.Local.Port()}]++
	p.twByPortAddr[twPortAddr{netProto: entry.netProto, addr: entry.id.Local.Addr(), port: entry.id.Local.Port()}]++
	p.twCount.Store(uint32(len(p.tw)))
}

// decTWPortLocked decrements the port index refcounts for (netProto, local).
// +checklocks:p.twMu
func (p *protocol) decTWPortLocked(netProto tcpip.NetworkProtocolNumber, local netip.AddrPort) {
	pk := twPortProto{netProto: netProto, port: local.Port()}
	if c := p.twByPort[pk]; c <= 1 {
		delete(p.twByPort, pk)
	} else {
		p.twByPort[pk] = c - 1
	}
	ak := twPortAddr{netProto: netProto, addr: local.Addr(), port: local.Port()}
	if c := p.twByPortAddr[ak]; c <= 1 {
		delete(p.twByPortAddr, ak)
	} else {
		p.twByPortAddr[ak] = c - 1
	}
}

// deleteCompactTWLocked removes id from tw, the expiry list, and twByPort.
// +checklocks:p.twMu
func (p *protocol) deleteCompactTWLocked(id stack.TransportEndpointID) {
	old, ok := p.tw[id]
	if !ok {
		return
	}
	delete(p.tw, id)
	p.unlinkTWLocked(old)
	p.decTWPortLocked(old.netProto, old.id.Local)
	p.twCount.Store(uint32(len(p.tw)))
}

// allowCompactTimeWaitConnect reports whether an outbound connect on id may
// proceed, retiring a compacted entry older than 1 s when reuse is enabled.
func (p *protocol) allowCompactTimeWaitConnect(id stack.TransportEndpointID, reuse bool) bool {
	if p.twCount.Load() == 0 {
		return true
	}
	p.twMu.RLock()
	e, ok := p.tw[id]
	if !ok {
		p.twMu.RUnlock()
		return true
	}
	if !reuse || p.stack.Clock().NowMonotonic().Sub(e.recentTSTime) < time.Second {
		p.twMu.RUnlock()
		return false
	}
	p.twMu.RUnlock()

	p.twMu.Lock()
	defer p.twMu.Unlock()
	e, ok = p.tw[id]
	if !ok {
		return true
	}
	if p.stack.Clock().NowMonotonic().Sub(e.recentTSTime) < time.Second {
		return false
	}
	p.deleteCompactTWLocked(id)
	return true
}

// hasCompactTimeWaitBindConflict reports whether binding localAddr:port with
// flags conflicts with any compacted TIME-WAIT entry.
func (p *protocol) hasCompactTimeWaitBindConflict(
	netProtos []tcpip.NetworkProtocolNumber,
	localAddr netip.Addr,
	port uint16,
	flags ports.Flags,
	portSpecified bool,
) bool {
	if p.twCount.Load() == 0 {
		return false
	}
	// Compact entries hold non-shared reservations with concrete destinations.
	// Explicit-port binds with SO_REUSEPORT (LoadBalanced) may share the port,
	// whereas SO_REUSEADDR (TupleOnly) still conflicts with a wildcard-destination
	// bind, matching ports.PortManager.
	if portSpecified && flags.LoadBalanced {
		return false
	}
	p.twMu.RLock()
	defer p.twMu.RUnlock()
	for _, np := range netProtos {
		if !localAddr.IsValid() {
			if p.twByPort[twPortProto{netProto: np, port: port}] > 0 {
				return true
			}
		} else if p.twByPortAddr[twPortAddr{netProto: np, addr: localAddr, port: port}] > 0 {
			return true
		}
	}
	return false
}

// pauseCompactTimeWait stops the expiry timer and freezes the table during save.
func (p *protocol) pauseCompactTimeWait() {
	p.twMu.Lock()
	p.twPaused = true
	p.twTimerArmed = false
	if p.twTimer != nil {
		p.twTimer.Stop()
	}
	p.twMu.Unlock()
}

// resumeCompactTimeWait re-enables expiry timers after a stack pause.
func (p *protocol) resumeCompactTimeWait() {
	p.twMu.Lock()
	p.twPaused = false
	if p.twHead != nil {
		p.rescheduleTWTimerLocked(p.stack.Clock().NowMonotonic())
	}
	p.twMu.Unlock()
}

// closeCompactTimeWait stops the expiry timer and releases all compacted entries.
func (p *protocol) closeCompactTimeWait() {
	p.twMu.Lock()
	p.twPaused = true
	p.twTimerArmed = false
	if p.twTimer != nil {
		p.twTimer.Stop()
		p.twTimer = nil
	}
	p.tw = nil
	p.twByPort = nil
	p.twByPortAddr = nil
	p.twHead = nil
	p.twTail = nil
	p.twCount.Store(0)
	p.twMu.Unlock()
}

// armEarlierTWTimerLocked schedules the expiry timer when expiresAt precedes the current wake.
// +checklocks:p.twMu
func (p *protocol) armEarlierTWTimerLocked(now, expiresAt tcpip.MonotonicTime) {
	if p.twPaused || (p.twTimerArmed && !expiresAt.Before(p.twNextExpiry)) {
		return
	}
	wait := expiresAt.Sub(now)
	if wait < 0 {
		wait = 0
	}
	p.twNextExpiry = expiresAt
	p.twTimerArmed = true
	if p.twTimer == nil {
		p.twTimer = p.stack.Clock().AfterFunc(wait, p.reapCompactTimeWait)
	} else {
		p.twTimer.Stop()
		p.twTimer.Reset(wait)
	}
}

// rescheduleTWTimerLocked rearms the expiry timer for twHead or stops it when empty.
// +checklocks:p.twMu
func (p *protocol) rescheduleTWTimerLocked(now tcpip.MonotonicTime) {
	if p.twPaused || p.twHead == nil {
		p.twTimerArmed = false
		if p.twTimer != nil {
			p.twTimer.Stop()
		}
		return
	}
	p.twTimerArmed = false
	p.armEarlierTWTimerLocked(now, p.twHead.expiresAt)
}

// reapCompactTimeWait deletes all expired entries and rearms the timer for the next head.
func (p *protocol) reapCompactTimeWait() {
	now := p.stack.Clock().NowMonotonic()
	p.twMu.Lock()
	defer p.twMu.Unlock()
	if p.twPaused {
		return
	}
	for p.twHead != nil && !now.Before(p.twHead.expiresAt) {
		p.deleteCompactTWLocked(p.twHead.id)
	}
	p.rescheduleTWTimerLocked(now)
}

// handleCompactTimeWait processes an incoming segment against a compacted
// TIME-WAIT record, returning true if the segment was consumed.
func (p *protocol) handleCompactTimeWait(s *segment, hasListener bool) bool {
	if p.twCount.Load() == 0 {
		return false
	}
	// Read the TIME-WAIT timeout option before taking twMu so twMu never nests over p.mu.
	dur := DefaultTCPTimeWaitTimeout
	if s.flags.Contains(header.TCPFlagFin) {
		dur = p.timeWaitDuration()
	}
	id := s.id
	p.twMu.RLock()
	if _, ok := p.tw[id]; !ok {
		p.twMu.RUnlock()
		return false
	}
	p.twMu.RUnlock()

	p.twMu.Lock()
	e, ok := p.tw[id]
	if !ok {
		p.twMu.Unlock()
		return false
	}
	if s.flags.Contains(header.TCPFlagRst) {
		p.twMu.Unlock()
		return true
	}
	// Match receiver.handleTimeWaitSegment: any SYN with seq > rcvNxt (with or
	// without ACK) either reincarnates through a listener or is dropped silently.
	if s.flags.Contains(header.TCPFlagSyn) && e.rcvNxt.LessThan(s.sequenceNumber) {
		if hasListener {
			p.deleteCompactTWLocked(id)
			p.twMu.Unlock()
			return false
		}
		p.twMu.Unlock()
		return true
	}
	if !s.flags.Contains(header.TCPFlagAck) {
		p.twMu.Unlock()
		return true
	}
	segSeq := s.sequenceNumber
	segLen := seqnum.Size(s.payloadSize())
	now := p.stack.Clock().NowMonotonic()
	if e.sendTSOk && s.parsedOptions.TS &&
		seqnum.Value(e.recentTS).LessThan(seqnum.Value(s.parsedOptions.TSVal)) &&
		segSeq.LessThanEq(e.maxSentAck) {
		e.recentTS = s.parsedOptions.TSVal
		e.recentTSTime = now
	}
	sendAck := false
	if segSeq.Add(1) == e.rcvNxt && s.flags.Contains(header.TCPFlagFin) {
		p.unlinkTWLocked(e)
		e.expiresAt = now.Add(dur)
		p.linkTWLocked(e)
		p.rescheduleTWTimerLocked(now)
		sendAck = true
	} else if segSeq != e.rcvNxt || segLen != 0 {
		sendAck = true
	}
	snap := *e
	p.twMu.Unlock()
	if sendAck {
		p.sendCompactTWAck(&snap, s)
	}
	return true
}

// sendCompactTWAck builds and transmits a duplicate-FIN or out-of-window ACK
// for a compacted TIME-WAIT entry.
func (p *protocol) sendCompactTWAck(e *compactTimeWait, s *segment) {
	net := s.pkt.Network()
	r, err := p.stack.FindRoute(s.pkt.NICID, net.DestinationAddress(), net.SourceAddress(), s.pkt.NetworkProtocolNumber, false)
	if err != nil {
		return
	}
	defer r.Release()
	var opts [header.TCPOptionsMaximumSize]byte
	optLen := 0
	if e.sendTSOk {
		tsVal := e.tsOffset.TSVal(p.stack.Clock().NowMonotonic())
		optLen = header.EncodeNOP(opts[:])
		optLen += header.EncodeNOP(opts[optLen:])
		optLen += header.EncodeTSOption(tsVal, e.recentTS, opts[optLen:])
	}
	hdrSize := header.TCPMinimumSize + optLen + int(r.MaxHeaderLength())
	pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{ReserveHeaderBytes: hdrSize, Mark: e.mark})
	defer pkt.DecRef()
	_ = sendTCP(r, tcpFields{
		id:     e.id,
		ttl:    calculateTTL(r, e.ipv4TTL, e.ipv6HopLimit),
		tos:    e.tos,
		flags:  header.TCPFlagAck,
		seq:    e.sndNxt,
		ack:    e.rcvNxt,
		rcvWnd: seqnum.Size(e.rcvWnd),
		opts:   opts[:optLen],
		df:     e.df,
	}, pkt, stack.GSO{}, nil)
}

// encodeCompactTimeWait serializes all unexpired compacted TIME-WAIT entries
// into a flat little-endian byte slice for checkpoint storage.
func (p *protocol) encodeCompactTimeWait() []byte {
	p.twMu.Lock()
	defer p.twMu.Unlock()
	if len(p.tw) == 0 {
		return nil
	}
	now := p.stack.Clock().NowMonotonic()
	buf := make([]byte, 0, len(p.tw)*compactTWRecordSize)
	var rec [compactTWRecordSize]byte
	for e := p.twHead; e != nil; e = e.next {
		rem := e.expiresAt.Sub(now)
		if rem <= 0 {
			continue
		}
		clear(rec[:])
		la := e.id.Local.Addr().As16()
		ra := e.id.Remote.Addr().As16()
		copy(rec[0:16], la[:])
		copy(rec[16:32], ra[:])
		binary.LittleEndian.PutUint16(rec[32:34], e.id.Local.Port())
		binary.LittleEndian.PutUint16(rec[34:36], e.id.Remote.Port())
		binary.LittleEndian.PutUint32(rec[36:40], uint32(e.netProto))
		binary.LittleEndian.PutUint32(rec[40:44], uint32(e.rcvNxt))
		binary.LittleEndian.PutUint32(rec[44:48], uint32(e.sndNxt))
		binary.LittleEndian.PutUint32(rec[48:52], uint32(e.maxSentAck))
		binary.LittleEndian.PutUint32(rec[52:56], e.recentTS)
		binary.LittleEndian.PutUint32(rec[56:60], e.tsOffset.TSVal(tcpip.MonotonicTime{}))
		ageMs := now.Sub(e.recentTSTime).Milliseconds()
		if ageMs < 0 {
			ageMs = 0
		} else if ageMs > math.MaxUint32 {
			ageMs = math.MaxUint32
		}
		binary.LittleEndian.PutUint32(rec[60:64], uint32(ageMs))
		binary.LittleEndian.PutUint64(rec[64:72], uint64(rem))
		binary.LittleEndian.PutUint16(rec[72:74], e.rcvWnd)
		binary.LittleEndian.PutUint16(rec[74:76], uint16(e.ipv6HopLimit))
		rec[76] = e.ipv4TTL
		rec[77] = e.tos
		var flags uint8
		if e.id.Local.Addr().Is4() {
			flags |= 1
		}
		if e.id.Remote.Addr().Is4() {
			flags |= 2
		}
		if e.sendTSOk {
			flags |= 4
		}
		if e.df {
			flags |= 8
		}
		rec[78] = flags
		binary.LittleEndian.PutUint32(rec[79:83], e.mark)
		buf = append(buf, rec[:]...)
	}
	return buf
}

// decodeCompactTimeWait restores compacted TIME-WAIT records from buf and arms
// the expiry timer against the restored stack clock.
func (p *protocol) decodeCompactTimeWait(buf []byte) {
	if len(buf) == 0 {
		return
	}
	if len(buf)%compactTWRecordSize != 0 {
		panic(fmt.Sprintf("corrupt compact TIME-WAIT buffer length %d", len(buf)))
	}
	now := p.stack.Clock().NowMonotonic()
	n := len(buf) / compactTWRecordSize
	p.twMu.Lock()
	p.tw = make(map[stack.TransportEndpointID]*compactTimeWait, n)
	p.twByPort = make(map[twPortProto]uint32, n)
	p.twByPortAddr = make(map[twPortAddr]uint32, n)
	p.twHead = nil
	p.twTail = nil
	for i := 0; i < n; i++ {
		rec := buf[i*compactTWRecordSize : (i+1)*compactTWRecordSize]
		flags := rec[78]
		var la, ra netip.Addr
		if flags&1 != 0 {
			la = netip.AddrFrom4([4]byte(rec[12:16]))
		} else {
			la = netip.AddrFrom16([16]byte(rec[0:16]))
		}
		if flags&2 != 0 {
			ra = netip.AddrFrom4([4]byte(rec[28:32]))
		} else {
			ra = netip.AddrFrom16([16]byte(rec[16:32]))
		}
		id := stack.TransportEndpointID{
			Local:  netip.AddrPortFrom(la, binary.LittleEndian.Uint16(rec[32:34])),
			Remote: netip.AddrPortFrom(ra, binary.LittleEndian.Uint16(rec[34:36])),
		}
		e := &compactTimeWait{
			id:           id,
			netProto:     tcpip.NetworkProtocolNumber(binary.LittleEndian.Uint32(rec[36:40])),
			rcvNxt:       seqnum.Value(binary.LittleEndian.Uint32(rec[40:44])),
			sndNxt:       seqnum.Value(binary.LittleEndian.Uint32(rec[44:48])),
			maxSentAck:   seqnum.Value(binary.LittleEndian.Uint32(rec[48:52])),
			recentTS:     binary.LittleEndian.Uint32(rec[52:56]),
			tsOffset:     tcpinternal.NewTSOffset(binary.LittleEndian.Uint32(rec[56:60])),
			recentTSTime: now.Add(-time.Duration(binary.LittleEndian.Uint32(rec[60:64])) * time.Millisecond),
			expiresAt:    now.Add(time.Duration(binary.LittleEndian.Uint64(rec[64:72]))),
			rcvWnd:       binary.LittleEndian.Uint16(rec[72:74]),
			ipv6HopLimit: int16(binary.LittleEndian.Uint16(rec[74:76])),
			ipv4TTL:      rec[76],
			tos:          rec[77],
			sendTSOk:     flags&4 != 0,
			df:           flags&8 != 0,
			mark:         binary.LittleEndian.Uint32(rec[79:83]),
		}
		p.insertCompactTWLocked(e)
	}
	p.twPaused = false
	p.rescheduleTWTimerLocked(now)
	p.twMu.Unlock()
}

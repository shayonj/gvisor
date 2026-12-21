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
	"bytes"
	"context"
	"net/netip"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/state"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/checksum"
	"gvisor.dev/gvisor/pkg/tcpip/faketime"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	tcpinternal "gvisor.dev/gvisor/pkg/tcpip/internal/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv6"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/waiter"
)

func newTWTestStack(t testing.TB, clock tcpip.Clock) (*stack.Stack, *channel.Endpoint) {
	t.Helper()
	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol, ipv6.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{NewProtocol},
		Clock:              clock,
	})
	linkEP := channel.New(64, 1500, "")
	if err := s.CreateNIC(1, linkEP); err != nil {
		t.Fatalf("CreateNIC: %v", err)
	}
	for _, ap := range []netip.Prefix{
		netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 0, 0, 2}), 24),
		netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 0, 0, 3}), 24),
	} {
		if err := s.AddProtocolAddress(1, tcpip.ProtocolAddress{
			Protocol:          ipv4.ProtocolNumber,
			AddressWithPrefix: ap,
		}, stack.AddressProperties{}); err != nil {
			t.Fatalf("AddProtocolAddress(%v): %v", ap, err)
		}
	}
	if err := s.AddProtocolAddress(1, tcpip.ProtocolAddress{
		Protocol:          ipv6.ProtocolNumber,
		AddressWithPrefix: netip.PrefixFrom(netip.MustParseAddr("2001:db8::2"), 64),
	}, stack.AddressProperties{}); err != nil {
		t.Fatalf("AddProtocolAddress(v6): %v", err)
	}
	s.SetRouteTable([]tcpip.Route{
		{Destination: header.IPv4EmptySubnet, NIC: 1},
		{Destination: header.IPv6EmptySubnet, NIC: 1},
	})
	return s, linkEP
}

func injectIPv4TCP(linkEP *channel.Endpoint, src, dst netip.Addr, srcPort, dstPort uint16, seq, ack uint32, flags header.TCPFlags, opts []byte) {
	tcpLen := header.TCPMinimumSize + len(opts)
	totalLen := header.IPv4MinimumSize + tcpLen
	buf := make([]byte, totalLen)
	ip := header.IPv4(buf)
	ip.Encode(&header.IPv4Fields{
		TotalLength: uint16(totalLen),
		TTL:         64,
		Protocol:    uint8(ProtocolNumber),
		SrcAddr:     src,
		DstAddr:     dst,
	})
	ip.SetChecksum(^ip.CalculateChecksum())
	th := header.TCP(buf[header.IPv4MinimumSize:])
	th.Encode(&header.TCPFields{
		SrcPort:    srcPort,
		DstPort:    dstPort,
		SeqNum:     seq,
		AckNum:     ack,
		DataOffset: uint8(tcpLen),
		Flags:      flags,
		WindowSize: 65535,
	})
	copy(buf[header.IPv4MinimumSize+header.TCPMinimumSize:], opts)
	xsum := header.PseudoHeaderChecksum(ProtocolNumber, src, dst, uint16(tcpLen))
	xsum = checksum.Checksum(buf[header.IPv4MinimumSize:], xsum)
	th.SetChecksum(^xsum)
	pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(buf)})
	linkEP.InjectInbound(ipv4.ProtocolNumber, pkt)
	pkt.DecRef()
}

func pktBytes(pkt *stack.PacketBuffer) []byte {
	v := pkt.ToView()
	defer v.Release()
	return append([]byte(nil), v.AsSlice()...)
}

func waitPacket(t *testing.T, linkEP *channel.Endpoint) *stack.PacketBuffer {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	pkt := linkEP.ReadContext(ctx)
	if pkt == nil {
		t.Fatal("timed out waiting for outbound packet")
	}
	return pkt
}

func saveAndRestoreStack(t *testing.T, s *stack.Stack) (*stack.Stack, *channel.Endpoint) {
	t.Helper()
	s.SetRemoveConf(true)
	s.Pause()
	var buf bytes.Buffer
	if _, err := state.Save(context.Background(), &buf, s); err != nil {
		t.Fatalf("state.Save: %v", err)
	}
	s.Resume()
	s.Destroy()

	s2 := &stack.Stack{}
	if _, err := state.Load(context.Background(), &buf, s2); err != nil {
		t.Fatalf("state.Load: %v", err)
	}
	cfgStack, linkEP2 := newTWTestStack(t, faketime.NewManualClock())
	s2.ResetConfig()
	s2.ReplaceConfig(cfgStack)
	cfgStack.ResetConfig()
	cfgStack.Destroy()
	s2.Restore()
	return s2, linkEP2
}

func assertBindRules(t *testing.T, s *stack.Stack, localIP, otherIP netip.Addr, port uint16, expectConflict bool) {
	t.Helper()
	tryBind := func(netProto tcpip.NetworkProtocolNumber, addr netip.Addr, reuseAddr, reusePort bool) tcpip.Error {
		var wq waiter.Queue
		ep, err := s.NewEndpoint(ProtocolNumber, netProto, &wq)
		if err != nil {
			t.Fatalf("NewEndpoint: %v", err)
		}
		defer ep.Close()
		if reuseAddr {
			ep.SocketOptions().SetReuseAddress(true)
		}
		if reusePort {
			ep.SocketOptions().SetReusePort(true)
		}
		return ep.Bind(tcpip.FullAddress{Addr: addr, Port: port})
	}
	err := tryBind(ipv4.ProtocolNumber, localIP, false, false)
	if expectConflict && err == nil {
		t.Fatalf("expected bind conflict on %v:%d", localIP, port)
	}
	if !expectConflict && err != nil {
		t.Fatalf("expected bind on %v:%d to succeed, got %v", localIP, port, err)
	}
	// SO_REUSEADDR (TupleOnly) still conflicts with a wildcard-destination bind.
	err = tryBind(ipv4.ProtocolNumber, localIP, true, false)
	if expectConflict && err == nil {
		t.Fatalf("expected SO_REUSEADDR bind conflict on %v:%d", localIP, port)
	}
	if !expectConflict && err != nil {
		t.Fatalf("expected SO_REUSEADDR bind on %v:%d to succeed, got %v", localIP, port, err)
	}
	err = tryBind(ipv4.ProtocolNumber, netip.Addr{}, false, false)
	if expectConflict && err == nil {
		t.Fatalf("expected wildcard bind conflict on port %d", port)
	}
	if !expectConflict && err != nil {
		t.Fatalf("expected wildcard bind on port %d to succeed, got %v", port, err)
	}
	if err := tryBind(ipv4.ProtocolNumber, otherIP, false, false); err != nil {
		t.Fatalf("distinct IPv4 bind %v:%d failed: %v", otherIP, port, err)
	}
	if err := tryBind(ipv6.ProtocolNumber, netip.MustParseAddr("2001:db8::2"), false, false); err != nil {
		t.Fatalf("IPv6-only bind failed: %v", err)
	}
	if err := tryBind(ipv4.ProtocolNumber, localIP, false, true); err != nil {
		t.Fatalf("SO_REUSEPORT bind on %v:%d failed: %v", localIP, port, err)
	}
	// Dual-stack IPv6 wildcard bind [::] covers IPv4 and must conflict when an IPv4 entry holds the port.
	err = tryBind(ipv6.ProtocolNumber, netip.Addr{}, false, false)
	if expectConflict && err == nil {
		t.Fatalf("expected dual-stack [::] bind conflict on port %d", port)
	}
	if !expectConflict && err != nil {
		t.Fatalf("expected dual-stack [::] bind on port %d to succeed, got %v", port, err)
	}
}

func TestCompactTimeWaitEndToEndSaveRestoreAndWire(t *testing.T) {
	localIP := netip.AddrFrom4([4]byte{10, 0, 0, 2})
	otherIP := netip.AddrFrom4([4]byte{10, 0, 0, 3})
	remoteIP := netip.AddrFrom4([4]byte{10, 0, 0, 1})

	s, linkEP := newTWTestStack(t, faketime.NewManualClock())
	twOpt := tcpip.TCPTimeWaitTimeoutOption(800 * time.Millisecond)
	if err := s.SetTransportProtocolOption(ProtocolNumber, &twOpt); err != nil {
		t.Fatalf("SetTransportProtocolOption: %v", err)
	}

	var wq waiter.Queue
	ep, err := s.NewEndpoint(ProtocolNumber, ipv4.ProtocolNumber, &wq)
	if err != nil {
		t.Fatalf("NewEndpoint: %v", err)
	}
	if err := ep.Connect(tcpip.FullAddress{Addr: remoteIP, Port: 443}); err != nil {
		if _, ok := err.(*tcpip.ErrConnectStarted); !ok {
			t.Fatalf("Connect: %v", err)
		}
	}

	synPkt := waitPacket(t, linkEP)
	synIP := header.IPv4(pktBytes(synPkt))
	synTCP := header.TCP(synIP.Payload())
	clientPort := synTCP.SourcePort()
	clientISN := synTCP.SequenceNumber()
	synOpts := header.ParseTCPOptions(synTCP.Options())
	synPkt.DecRef()

	peerSeq := uint32(5000)
	var tsOpt [12]byte
	off := header.EncodeNOP(tsOpt[:])
	off += header.EncodeNOP(tsOpt[off:])
	off += header.EncodeTSOption(2000, synOpts.TSVal, tsOpt[off:])
	injectIPv4TCP(linkEP, remoteIP, localIP, 443, clientPort, peerSeq, clientISN+1, header.TCPFlagSyn|header.TCPFlagAck, tsOpt[:off])
	ackPkt := waitPacket(t, linkEP)
	ackPkt.DecRef()

	// Guest-initiated close -> FIN_WAIT_1 -> peer FIN+ACK -> compact TIME_WAIT.
	ep.Close()
	finPkt := waitPacket(t, linkEP)
	finPkt.DecRef()
	injectIPv4TCP(linkEP, remoteIP, localIP, 443, clientPort, peerSeq+1, clientISN+2, header.TCPFlagFin|header.TCPFlagAck, tsOpt[:off])
	finalAck := waitPacket(t, linkEP)
	finalAck.DecRef()

	p := s.TransportProtocolInstance(ProtocolNumber).(*protocol)
	deadline := time.Now().Add(2 * time.Second)
	for p.twCount.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := p.twCount.Load(); got != 1 {
		t.Fatalf("twCount = %d, want 1", got)
	}

	// Real Bind and bound Connect conflict checks before save.
	assertBindRules(t, s, localIP, otherIP, clientPort, true)

	// Two consecutive real state.Save / state.Load cycles.
	s2, _ := saveAndRestoreStack(t, s)
	s3, linkEP3 := saveAndRestoreStack(t, s2)
	defer s3.Destroy()

	p3 := s3.TransportProtocolInstance(ProtocolNumber).(*protocol)
	if got := p3.twCount.Load(); got != 1 {
		t.Fatalf("restored twCount after 2 saves = %d, want 1", got)
	}

	// Real Bind conflict checks still hold after two restores.
	assertBindRules(t, s3, localIP, otherIP, clientPort, true)

	// Bound Connect with SO_REUSEPORT to the same 4-tuple must still be refused.
	var cwq waiter.Queue
	cep, err := s3.NewEndpoint(ProtocolNumber, ipv4.ProtocolNumber, &cwq)
	if err != nil {
		t.Fatalf("NewEndpoint(connect): %v", err)
	}
	cep.SocketOptions().SetReusePort(true)
	if err := cep.Bind(tcpip.FullAddress{Addr: localIP, Port: clientPort}); err != nil {
		t.Fatalf("Bind(SO_REUSEPORT): %v", err)
	}
	if err := cep.Connect(tcpip.FullAddress{Addr: remoteIP, Port: 443}); err == nil {
		t.Fatal("expected bound Connect to same 4-tuple in TIME_WAIT to fail")
	}
	cep.Close()

	// Inject duplicate FIN+ACK after 2 restores: verify real ACK wire TTL (>0) and echoed TS.
	off = header.EncodeNOP(tsOpt[:])
	off += header.EncodeNOP(tsOpt[off:])
	off += header.EncodeTSOption(2500, synOpts.TSVal, tsOpt[off:])
	injectIPv4TCP(linkEP3, remoteIP, localIP, 443, clientPort, peerSeq+1, clientISN+2, header.TCPFlagFin|header.TCPFlagAck, tsOpt[:off])
	dupAck := waitPacket(t, linkEP3)
	dupIP := header.IPv4(pktBytes(dupAck))
	if dupIP.TTL() == 0 {
		t.Fatal("duplicate-FIN ACK had TTL=0")
	}
	dupTCP := header.TCP(dupIP.Payload())
	if !dupTCP.Flags().Contains(header.TCPFlagAck) || dupTCP.Flags().Contains(header.TCPFlagRst) {
		t.Fatalf("expected plain ACK, got flags %v", dupTCP.Flags())
	}
	if dupTCP.AckNumber() != peerSeq+2 {
		t.Fatalf("ACK number = %d, want %d", dupTCP.AckNumber(), peerSeq+2)
	}
	dupOpts := header.ParseTCPOptions(dupTCP.Options())
	if !dupOpts.TS || dupOpts.TSEcr != 2500 {
		t.Fatalf("expected TSEcr=2500, got TS=%v TSEcr=%d", dupOpts.TS, dupOpts.TSEcr)
	}
	dupAck.DecRef()

	// Stale lower TS must not move recentTS backward.
	off = header.EncodeNOP(tsOpt[:])
	off += header.EncodeNOP(tsOpt[off:])
	off += header.EncodeTSOption(1500, synOpts.TSVal, tsOpt[off:])
	injectIPv4TCP(linkEP3, remoteIP, localIP, 443, clientPort, peerSeq+1, clientISN+2, header.TCPFlagFin|header.TCPFlagAck, tsOpt[:off])
	staleAck := waitPacket(t, linkEP3)
	staleTCP := header.TCP(header.IPv4(pktBytes(staleAck)).Payload())
	staleOpts := header.ParseTCPOptions(staleTCP.Options())
	if staleOpts.TSEcr != 2500 {
		t.Fatalf("stale duplicate moved recentTS backward: TSEcr=%d, want 2500", staleOpts.TSEcr)
	}
	staleAck.DecRef()

	// SYN+ACK with seq < rcvNxt is treated like an ACK (matches receiver.handleTimeWaitSegment):
	// it updates TS.Recent and replies with a duplicate ACK.
	off = header.EncodeNOP(tsOpt[:])
	off += header.EncodeNOP(tsOpt[off:])
	off += header.EncodeTSOption(2600, synOpts.TSVal, tsOpt[off:])
	injectIPv4TCP(linkEP3, remoteIP, localIP, 443, clientPort, peerSeq, clientISN+2, header.TCPFlagSyn|header.TCPFlagAck, tsOpt[:off])
	synAckResp := waitPacket(t, linkEP3)
	synAckTCP := header.TCP(header.IPv4(pktBytes(synAckResp)).Payload())
	synAckOpts := header.ParseTCPOptions(synAckTCP.Options())
	if synAckOpts.TSEcr != 2600 || synAckTCP.Flags() != header.TCPFlagAck {
		t.Fatalf("SYN+ACK response flags=%v TSEcr=%d, want ACK and 2600", synAckTCP.Flags(), synAckOpts.TSEcr)
	}
	synAckResp.DecRef()

	// Pure SYN without listener is handled synchronously inside InjectInbound and dropped silently.
	injectIPv4TCP(linkEP3, remoteIP, localIP, 443, clientPort, peerSeq+100, 0, header.TCPFlagSyn, nil)
	if pkt := linkEP3.Read(); pkt != nil {
		pkt.DecRef()
		t.Fatal("expected pure SYN without listener to be dropped silently")
	}
	if p3.twCount.Load() != 1 {
		t.Fatal("pure SYN without listener deleted TIME_WAIT entry")
	}

	// SYN+ACK with seq > rcvNxt without listener is also dropped silently (matching receiver.handleTimeWaitSegment).
	injectIPv4TCP(linkEP3, remoteIP, localIP, 443, clientPort, peerSeq+100, clientISN+2, header.TCPFlagSyn|header.TCPFlagAck, nil)
	if pkt := linkEP3.Read(); pkt != nil {
		pkt.DecRef()
		t.Fatal("expected SYN+ACK with seq > rcvNxt without listener to be dropped silently")
	}
	if p3.twCount.Load() != 1 {
		t.Fatal("SYN+ACK with seq > rcvNxt without listener deleted TIME_WAIT entry")
	}

	// Segment with neither ACK nor SYN is dropped silently.
	injectIPv4TCP(linkEP3, remoteIP, localIP, 443, clientPort, peerSeq+2, 0, header.TCPFlagFin, nil)
	if pkt := linkEP3.Read(); pkt != nil {
		pkt.DecRef()
		t.Fatal("expected bare FIN without ACK to be dropped silently")
	}

	// RST in TIME_WAIT is ignored synchronously without deleting the entry.
	injectIPv4TCP(linkEP3, remoteIP, localIP, 443, clientPort, peerSeq+2, clientISN+2, header.TCPFlagRst, nil)
	if pkt := linkEP3.Read(); pkt != nil {
		pkt.DecRef()
		t.Fatal("expected RST in TIME_WAIT to produce no reply")
	}
	if got := p3.twCount.Load(); got != 1 {
		t.Fatalf("RST deleted compact TIME_WAIT entry: twCount=%d", got)
	}

	// Verify duplicate FIN extends TIME-WAIT expiry: advance 600ms (of 800ms),
	// send duplicate FIN, advance another 600ms (total 1200ms > 800ms) -> still alive,
	// then advance 300ms past the extended expiry -> expired.
	clk3 := s3.Clock().(*faketime.ManualClock)
	clk3.Advance(600 * time.Millisecond)
	if p3.twCount.Load() != 1 {
		t.Fatalf("entry expired early at 600ms: twCount=%d", p3.twCount.Load())
	}
	injectIPv4TCP(linkEP3, remoteIP, localIP, 443, clientPort, peerSeq+1, clientISN+2, header.TCPFlagFin|header.TCPFlagAck, nil)
	extAck := waitPacket(t, linkEP3)
	extAck.DecRef()
	clk3.Advance(600 * time.Millisecond)
	if p3.twCount.Load() != 1 {
		t.Fatalf("duplicate FIN did not extend TIME_WAIT expiry: twCount=%d", p3.twCount.Load())
	}
	clk3.Advance(300 * time.Millisecond)
	if p3.twCount.Load() != 0 {
		t.Fatalf("compact TIME_WAIT entry did not expire, twCount=%d", p3.twCount.Load())
	}
	assertBindRules(t, s3, localIP, otherIP, clientPort, false)
}

func TestCompactTimeWaitReuseAgePreservedAcrossRestore(t *testing.T) {
	clk1 := faketime.NewManualClock()
	s1, _ := newTWTestStack(t, clk1)
	defer s1.Destroy()
	p1 := s1.TransportProtocolInstance(ProtocolNumber).(*protocol)

	id := stack.TransportEndpointID{
		Local:  netip.AddrPortFrom(netip.AddrFrom4([4]byte{10, 0, 0, 2}), 40000),
		Remote: netip.AddrPortFrom(netip.AddrFrom4([4]byte{10, 0, 0, 1}), 443),
	}
	p1.twMu.Lock()
	p1.tw = make(map[stack.TransportEndpointID]*compactTimeWait)
	p1.twByPort = make(map[twPortProto]uint32)
	p1.twByPortAddr = make(map[twPortAddr]uint32)
	p1.insertCompactTWLocked(&compactTimeWait{
		id:           id,
		netProto:     ipv4.ProtocolNumber,
		recentTSTime: clk1.NowMonotonic(),
		expiresAt:    clk1.NowMonotonic().Add(time.Minute),
	})
	p1.twMu.Unlock()

	clk1.Advance(200 * time.Millisecond)
	saved := p1.encodeCompactTimeWait()
	if len(saved) != compactTWRecordSize {
		t.Fatalf("encoded len = %d, want %d", len(saved), compactTWRecordSize)
	}

	clk2 := faketime.NewManualClock()
	s2, _ := newTWTestStack(t, clk2)
	defer s2.Destroy()
	p2 := s2.TransportProtocolInstance(ProtocolNumber).(*protocol)
	p2.decodeCompactTimeWait(saved)

	if p2.allowCompactTimeWaitConnect(id, true) {
		t.Fatal("reuse allowed at 200ms age (< 1s)")
	}
	clk2.Advance(850 * time.Millisecond)
	if !p2.allowCompactTimeWaitConnect(id, true) {
		t.Fatal("reuse rejected at 1050ms age (>= 1s)")
	}
	if p2.twCount.Load() != 0 {
		t.Fatal("entry not removed on reuse")
	}
}

func TestCompactTimeWaitAheadOfWildcardListener(t *testing.T) {
	localIP := netip.AddrFrom4([4]byte{10, 0, 0, 2})
	remoteIP := netip.AddrFrom4([4]byte{10, 0, 0, 1})
	s, linkEP := newTWTestStack(t, faketime.NewManualClock())
	defer s.Destroy()
	p := s.TransportProtocolInstance(ProtocolNumber).(*protocol)

	var lwq waiter.Queue
	ln, err := s.NewEndpoint(ProtocolNumber, ipv4.ProtocolNumber, &lwq)
	if err != nil {
		t.Fatalf("NewEndpoint(listen): %v", err)
	}
	defer ln.Close()
	if err := ln.Bind(tcpip.FullAddress{Port: 8080}); err != nil {
		t.Fatalf("Bind(wildcard): %v", err)
	}
	if err := ln.Listen(16); err != nil {
		t.Fatalf("Listen: %v", err)
	}

	// Complete real handshake into the wildcard listener, accept, and close server-first -> compact TIME_WAIT.
	peerISN := uint32(1000)
	injectIPv4TCP(linkEP, remoteIP, localIP, 50000, 8080, peerISN, 0, header.TCPFlagSyn, nil)
	synAck := waitPacket(t, linkEP)
	saTCP := header.TCP(header.IPv4(pktBytes(synAck)).Payload())
	srvISN := saTCP.SequenceNumber()
	synAck.DecRef()
	injectIPv4TCP(linkEP, remoteIP, localIP, 50000, 8080, peerISN+1, srvISN+1, header.TCPFlagAck, nil)

	var accepted tcpip.Endpoint
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		accepted, _, err = ln.Accept(nil)
		if err == nil {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if accepted == nil {
		t.Fatalf("Accept failed: %v", err)
	}
	accepted.Close()
	srvFin := waitPacket(t, linkEP)
	srvFin.DecRef()
	injectIPv4TCP(linkEP, remoteIP, localIP, 50000, 8080, peerISN+1, srvISN+2, header.TCPFlagFin|header.TCPFlagAck, nil)
	finalAck := waitPacket(t, linkEP)
	finalAck.DecRef()

	deadline = time.Now().Add(2 * time.Second)
	for p.twCount.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := p.twCount.Load(); got != 1 {
		t.Fatalf("accepted server-first close twCount = %d, want 1", got)
	}

	// Duplicate FIN+ACK on the same 4-tuple must hit compact TIME_WAIT ahead of the wildcard listener (ACK, not RST).
	injectIPv4TCP(linkEP, remoteIP, localIP, 50000, 8080, peerISN+1, srvISN+2, header.TCPFlagFin|header.TCPFlagAck, nil)
	reply := waitPacket(t, linkEP)
	replyTCP := header.TCP(header.IPv4(pktBytes(reply)).Payload())
	if !replyTCP.Flags().Contains(header.TCPFlagAck) || replyTCP.Flags().Contains(header.TCPFlagRst) {
		t.Fatalf("duplicate FIN against wildcard listener got flags %v, want ACK", replyTCP.Flags())
	}
	reply.DecRef()

	// Fresh SYN with newer sequence must evict TIME_WAIT and reach the listener (SYN+ACK).
	injectIPv4TCP(linkEP, remoteIP, localIP, 50000, 8080, peerISN+1000, 0, header.TCPFlagSyn, nil)
	synAck2 := waitPacket(t, linkEP)
	saTCP2 := header.TCP(header.IPv4(pktBytes(synAck2)).Payload())
	if !saTCP2.Flags().Contains(header.TCPFlagSyn | header.TCPFlagAck) {
		t.Fatalf("fresh SYN against listener got flags %v, want SYN+ACK", saTCP2.Flags())
	}
	synAck2.DecRef()
	if got := p.twCount.Load(); got != 0 {
		t.Fatalf("twCount after SYN reuse = %d, want 0", got)
	}
}

func TestCompactTimeWaitPauseDoesNotRearm(t *testing.T) {
	clk := faketime.NewManualClock()
	s, _ := newTWTestStack(t, clk)
	defer s.Destroy()
	p := s.TransportProtocolInstance(ProtocolNumber).(*protocol)

	base := clk.NowMonotonic()
	p.twMu.Lock()
	p.tw = make(map[stack.TransportEndpointID]*compactTimeWait)
	p.twByPort = make(map[twPortProto]uint32)
	p.twByPortAddr = make(map[twPortAddr]uint32)
	for i := 0; i < 4100; i++ {
		at := base.Add(time.Duration(i) * time.Millisecond)
		e := &compactTimeWait{
			id: stack.TransportEndpointID{
				Local:  netip.AddrPortFrom(netip.AddrFrom4([4]byte{10, 0, 0, 2}), uint16(10000+i)),
				Remote: netip.AddrPortFrom(netip.AddrFrom4([4]byte{10, 0, 0, 1}), 443),
			},
			netProto:  ipv4.ProtocolNumber,
			expiresAt: at.Add(time.Minute),
		}
		p.insertCompactTWLocked(e)
		p.armEarlierTWTimerLocked(base, e.expiresAt)
	}
	p.twMu.Unlock()

	s.Pause()
	// Advance past all 4,100 expiries while paused; stopped timer must not fire,
	// and an in-flight reap callback must be a no-op without rearming.
	clk.Advance(2 * time.Minute)
	p.reapCompactTimeWait()
	if got := p.twCount.Load(); got != 4100 {
		t.Fatalf("reap during pause removed entries: twCount=%d, want 4100", got)
	}
	p.twMu.Lock()
	armed := p.twTimerArmed
	p.twMu.Unlock()
	if armed {
		t.Fatal("reap during pause rearmed timer")
	}
	s.Resume()
	clk.Advance(time.Millisecond)
	if got := p.twCount.Load(); got != 0 {
		t.Fatalf("twCount after resume expiry = %d, want 0", got)
	}
}

func BenchmarkCompactTimeWaitEncodeDecode(b *testing.B) {
	clk := faketime.NewManualClock()
	s, _ := newTWTestStack(b, clk)
	defer s.Destroy()
	p := s.TransportProtocolInstance(ProtocolNumber).(*protocol)
	p.twMu.Lock()
	p.tw = make(map[stack.TransportEndpointID]*compactTimeWait, 4100)
	p.twByPort = make(map[twPortProto]uint32, 4100)
	p.twByPortAddr = make(map[twPortAddr]uint32, 4100)
	now := clk.NowMonotonic()
	for i := 0; i < 4100; i++ {
		p.insertCompactTWLocked(&compactTimeWait{
			id: stack.TransportEndpointID{
				Local:  netip.AddrPortFrom(netip.AddrFrom4([4]byte{10, 0, 0, 2}), uint16(10000+i)),
				Remote: netip.AddrPortFrom(netip.AddrFrom4([4]byte{10, 0, 0, 1}), 443),
			},
			netProto:  ipv4.ProtocolNumber,
			expiresAt: now.Add(time.Minute + time.Duration(i)*time.Millisecond),
		})
	}
	p.twMu.Unlock()

	var encoded []byte
	b.Run("Encode4100", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			encoded = p.encodeCompactTimeWait()
		}
	})
	b.Run("Decode4100", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			p.decodeCompactTimeWait(encoded)
		}
	})
}

func TestCompactTimeWaitIPv6AndFieldsRoundTrip(t *testing.T) {
	clk1 := faketime.NewManualClock()
	s1, _ := newTWTestStack(t, clk1)
	defer s1.Destroy()
	p1 := s1.TransportProtocolInstance(ProtocolNumber).(*protocol)

	id := stack.TransportEndpointID{
		Local:  netip.AddrPortFrom(netip.MustParseAddr("2001:db8::2"), 41234),
		Remote: netip.AddrPortFrom(netip.MustParseAddr("2001:db8::1"), 443),
	}
	orig := &compactTimeWait{
		id:           id,
		netProto:     ipv6.ProtocolNumber,
		rcvNxt:       123456,
		sndNxt:       654321,
		maxSentAck:   123450,
		rcvWnd:       4096,
		sendTSOk:     true,
		df:           true,
		recentTS:     7777,
		tsOffset:     tcpinternal.NewTSOffset(98765),
		recentTSTime: clk1.NowMonotonic(),
		expiresAt:    clk1.NowMonotonic().Add(30 * time.Second),
		ipv4TTL:      42,
		ipv6HopLimit: -1,
		tos:          0x28,
		mark:         0xdeadbeef,
	}
	p1.twMu.Lock()
	p1.tw = make(map[stack.TransportEndpointID]*compactTimeWait)
	p1.twByPort = make(map[twPortProto]uint32)
	p1.twByPortAddr = make(map[twPortAddr]uint32)
	p1.insertCompactTWLocked(orig)
	p1.twMu.Unlock()

	saved := p1.encodeCompactTimeWait()
	if len(saved) != compactTWRecordSize {
		t.Fatalf("encoded len = %d, want %d", len(saved), compactTWRecordSize)
	}

	clk2 := faketime.NewManualClock()
	s2, _ := newTWTestStack(t, clk2)
	defer s2.Destroy()
	p2 := s2.TransportProtocolInstance(ProtocolNumber).(*protocol)
	p2.decodeCompactTimeWait(saved)

	p2.twMu.Lock()
	got := p2.tw[id]
	p2.twMu.Unlock()
	if got == nil {
		t.Fatal("IPv6 entry missing after decode")
	}
	if got.id != orig.id || got.netProto != orig.netProto ||
		got.rcvNxt != orig.rcvNxt || got.sndNxt != orig.sndNxt || got.maxSentAck != orig.maxSentAck ||
		got.rcvWnd != orig.rcvWnd || got.sendTSOk != orig.sendTSOk || got.df != orig.df ||
		got.recentTS != orig.recentTS ||
		got.tsOffset.TSVal(tcpip.MonotonicTime{}) != orig.tsOffset.TSVal(tcpip.MonotonicTime{}) ||
		got.ipv4TTL != orig.ipv4TTL || got.ipv6HopLimit != orig.ipv6HopLimit ||
		got.tos != orig.tos || got.mark != orig.mark {
		t.Fatalf("decoded entry mismatch:\ngot:  %+v\nwant: %+v", *got, *orig)
	}
}

func TestCompactTimeWaitConnectEphemeralReuse(t *testing.T) {
	clk := faketime.NewManualClock()
	s, _ := newTWTestStack(t, clk)
	defer s.Destroy()

	const singlePort = 45000
	if err := s.SetPortRange(singlePort, singlePort); err != nil {
		t.Fatalf("SetPortRange: %v", err)
	}
	localIP := netip.AddrFrom4([4]byte{10, 0, 0, 2})
	remoteIP := netip.AddrFrom4([4]byte{10, 0, 0, 1})
	p := s.TransportProtocolInstance(ProtocolNumber).(*protocol)
	id := stack.TransportEndpointID{
		Local:  netip.AddrPortFrom(localIP, singlePort),
		Remote: netip.AddrPortFrom(remoteIP, 443),
	}
	p.twMu.Lock()
	p.tw = make(map[stack.TransportEndpointID]*compactTimeWait)
	p.twByPort = make(map[twPortProto]uint32)
	p.twByPortAddr = make(map[twPortAddr]uint32)
	p.insertCompactTWLocked(&compactTimeWait{
		id:           id,
		netProto:     ipv4.ProtocolNumber,
		recentTSTime: clk.NowMonotonic(),
		expiresAt:    clk.NowMonotonic().Add(time.Minute),
	})
	p.twMu.Unlock()

	// With reuse disabled, Connect cannot reuse the sole ephemeral port in TIME-WAIT.
	var wq1 waiter.Queue
	ep1, err := s.NewEndpoint(ProtocolNumber, ipv4.ProtocolNumber, &wq1)
	if err != nil {
		t.Fatalf("NewEndpoint: %v", err)
	}
	defer ep1.Close()
	if err := ep1.Connect(tcpip.FullAddress{Addr: remoteIP, Port: 443}); err == nil {
		t.Fatal("Connect unexpectedly succeeded with TIME-WAIT reuse disabled")
	}

	// Enable TCPTimeWaitReuseGlobal and advance past 1s; Connect must retire and reuse the tuple.
	reuseOpt := tcpip.TCPTimeWaitReuseOption(tcpip.TCPTimeWaitReuseGlobal)
	if err := s.SetTransportProtocolOption(ProtocolNumber, &reuseOpt); err != nil {
		t.Fatalf("SetTransportProtocolOption: %v", err)
	}
	clk.Advance(1500 * time.Millisecond)

	var wq2 waiter.Queue
	ep2, err := s.NewEndpoint(ProtocolNumber, ipv4.ProtocolNumber, &wq2)
	if err != nil {
		t.Fatalf("NewEndpoint: %v", err)
	}
	defer ep2.Close()
	if err := ep2.Connect(tcpip.FullAddress{Addr: remoteIP, Port: 443}); err != nil {
		if _, ok := err.(*tcpip.ErrConnectStarted); !ok {
			t.Fatalf("Connect with reuse enabled failed: %v", err)
		}
	}
	if got := p.twCount.Load(); got != 0 {
		t.Fatalf("Connect with reuse did not retire compact TIME-WAIT entry, twCount=%d", got)
	}
}

func TestCompactTimeWaitForwarder(t *testing.T) {
	clk := faketime.NewManualClock()
	s, linkEP := newTWTestStack(t, clk)
	defer s.Destroy()

	localIP := netip.AddrFrom4([4]byte{10, 0, 0, 2})
	remoteIP := netip.AddrFrom4([4]byte{10, 0, 0, 1})
	forwarded := make(chan struct{}, 2)
	fwd := NewForwarder(s, 0, 10, func(r *ForwarderRequest) {
		forwarded <- struct{}{}
		r.Complete(true)
	})
	s.SetTransportProtocolHandler(ProtocolNumber, fwd.HandlePacket)

	p := s.TransportProtocolInstance(ProtocolNumber).(*protocol)
	id := stack.TransportEndpointID{
		Local:  netip.AddrPortFrom(localIP, 8080),
		Remote: netip.AddrPortFrom(remoteIP, 50000),
	}
	p.twMu.Lock()
	p.tw = make(map[stack.TransportEndpointID]*compactTimeWait)
	p.twByPort = make(map[twPortProto]uint32)
	p.twByPortAddr = make(map[twPortAddr]uint32)
	entry := &compactTimeWait{
		id:        id,
		netProto:  ipv4.ProtocolNumber,
		rcvNxt:    1000,
		sndNxt:    2000,
		expiresAt: clk.NowMonotonic().Add(time.Minute),
	}
	p.insertCompactTWLocked(entry)
	p.armEarlierTWTimerLocked(clk.NowMonotonic(), entry.expiresAt)
	p.twMu.Unlock()

	// Forwarder matches full endpoints in TIME-WAIT: SYNs are dropped silently while in TIME-WAIT.
	injectIPv4TCP(linkEP, remoteIP, localIP, 50000, 8080, 1500, 0, header.TCPFlagSyn, nil)
	if pkt := linkEP.Read(); pkt != nil {
		pkt.DecRef()
		t.Fatal("expected SYN to compacted forwarded tuple to be dropped silently")
	}
	if p.twCount.Load() != 1 {
		t.Fatal("SYN to compacted forwarded tuple unexpectedly removed entry")
	}
	select {
	case <-forwarded:
		t.Fatal("forwarder handler invoked while tuple was in compact TIME-WAIT")
	default:
	}

	// Once TIME-WAIT expires, a new SYN reaches the forwarder and triggers a RST (Complete(true)).
	clk.Advance(time.Minute + time.Millisecond)
	if p.twCount.Load() != 0 {
		t.Fatalf("compact TIME-WAIT entry did not expire, twCount=%d", p.twCount.Load())
	}
	injectIPv4TCP(linkEP, remoteIP, localIP, 50000, 8080, 1500, 0, header.TCPFlagSyn, nil)
	select {
	case <-forwarded:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for forwarder handler after TIME-WAIT expiry")
	}
	rst := waitPacket(t, linkEP)
	rstTCP := header.TCP(header.IPv4(pktBytes(rst)).Payload())
	if !rstTCP.Flags().Contains(header.TCPFlagRst) {
		t.Fatalf("expected RST from Complete(true), got flags %v", rstTCP.Flags())
	}
	rst.DecRef()
}

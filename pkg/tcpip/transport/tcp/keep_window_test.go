package tcp_test

import (
	"io"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/pipe"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
)

func keepWindowStack(t *testing.T, ep stack.LinkEndpoint, addr tcpip.Address) *stack.Stack {
	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol},
	})
	t.Cleanup(s.Destroy)
	if err := s.CreateNIC(1, ep); err != nil {
		t.Fatal(err)
	}
	if err := s.AddProtocolAddress(1, tcpip.ProtocolAddress{Protocol: ipv4.ProtocolNumber, AddressWithPrefix: addr.WithPrefix()}, stack.AddressProperties{}); err != nil {
		t.Fatal(err)
	}
	s.SetRouteTable([]tcpip.Route{{Destination: header.IPv4EmptySubnet, NIC: 1}})
	return s
}

// A connection keeps its window when it pauses for longer than its
// retransmission timeout.
func TestKeepWindowAfterIdle(t *testing.T) {
	a, b := tcpip.AddrFrom4([4]byte{10, 0, 0, 1}), tcpip.AddrFrom4([4]byte{10, 0, 0, 2})
	epA, epB := pipe.New("\x02\x00\x00\x00\x00\x01", "\x02\x00\x00\x00\x00\x02", 1500)
	from, to := keepWindowStack(t, epA, a), keepWindowStack(t, epB, b)
	l, err := gonet.ListenTCP(to, tcpip.FullAddress{Port: 80}, ipv4.ProtocolNumber)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	c, err := gonet.DialTCP(from, tcpip.FullAddress{Addr: b, Port: 80}, ipv4.ProtocolNumber)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	peer, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { peer.Close() })

	info := func() (i tcpip.TCPInfoOption) {
		t.Helper()
		if err := from.RegisteredEndpoints()[0].(tcpip.Endpoint).GetSockOpt(&i); err != nil {
			t.Fatal(err)
		}
		return i
	}
	window := func() uint32 { return info().SndCwnd }
	// send sends n bytes and then pauses for longer than the timeout.
	send := func(n int) {
		t.Helper()
		go c.Write(make([]byte, n))
		if _, err := io.ReadFull(peer, make([]byte, n)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * info().RTO)
	}

	for window() <= 3*tcp.InitialCwnd {
		send(1 << 20)
	}
	grown := window()
	send(1)
	if got := window(); got < grown {
		t.Errorf("window is %d after a pause, want at least %d", got, grown)
	}
}

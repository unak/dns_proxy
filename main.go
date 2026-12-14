// dns_proxy is a minimal DNS proxy that forwards incoming queries to the DNS servers configured on Windows.
package main

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"io"
	"log"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

const (
	timeout = 3 * time.Second        // per-upstream query timeout
	stagger = 300 * time.Millisecond // delay before querying the next upstream
	idle    = 10 * time.Second       // idle timeout for TCP clients
)

var listenAddr = flag.String("addr", "127.0.0.1:53", "address:port to listen on")

func main() {
	flag.Parse()
	isService, err := svc.IsWindowsService()
	if err != nil {
		log.Fatal(err)
	}
	if isService {
		if err := svc.Run("dns_proxy", handler{}); err != nil {
			log.Fatal(err)
		}
		return
	}
	if _, err := start(*listenAddr); err != nil {
		log.Fatal(err)
	}
	log.Printf("listening on %s", *listenAddr)
	select {}
}

type handler struct{}

func (handler) Execute(_ []string, req <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	status <- svc.Status{State: svc.StartPending}
	s, err := start(*listenAddr)
	if err != nil {
		return true, 1
	}
	status <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	for c := range req {
		switch c.Cmd {
		case svc.Interrogate:
			status <- c.CurrentStatus
		case svc.Stop, svc.Shutdown:
			status <- svc.Status{State: svc.StopPending}
			s.udp.Close()
			s.tcp.Close()
			return false, 0
		}
	}
	return false, 0
}

type server struct {
	udp  net.PacketConn
	tcp  net.Listener
	self netip.AddrPort
}

func start(addr string) (*server, error) {
	u, err := net.ListenPacket("udp", addr)
	if err != nil {
		return nil, err
	}
	t, err := net.Listen("tcp", addr)
	if err != nil {
		u.Close()
		return nil, err
	}
	self := u.LocalAddr().(*net.UDPAddr).AddrPort()
	s := &server{udp: u, tcp: t, self: netip.AddrPortFrom(self.Addr().Unmap(), self.Port())}
	go s.serveUDP()
	go s.serveTCP()
	return s, nil
}

func (s *server) serveUDP() {
	buf := make([]byte, 65535)
	for {
		n, from, err := s.udp.ReadFrom(buf)
		if errors.Is(err, net.ErrClosed) {
			return
		} else if err != nil {
			continue // on Windows, ICMP port unreachable surfaces as WSAECONNRESET; ignore it
		}
		q := append([]byte(nil), buf[:n]...)
		go func() {
			if resp := s.resolve("udp", q); resp != nil {
				s.udp.WriteTo(resp, from)
			}
		}()
	}
}

func (s *server) serveTCP() {
	for {
		c, err := s.tcp.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		} else if err != nil {
			continue
		}
		go func() {
			defer c.Close()
			for {
				c.SetDeadline(time.Now().Add(idle))
				q, err := readTCP(c)
				if err != nil {
					return
				}
				resp := s.resolve("tcp", q)
				if resp == nil {
					return
				}
				c.SetDeadline(time.Now().Add(idle))
				if _, err := c.Write(frame(resp)); err != nil {
					return
				}
			}
		}()
	}
}

func readTCP(c net.Conn) ([]byte, error) {
	var l [2]byte
	if _, err := io.ReadFull(c, l[:]); err != nil {
		return nil, err
	}
	b := make([]byte, binary.BigEndian.Uint16(l[:]))
	_, err := io.ReadFull(c, b)
	return b, err
}

// frame prepends the 2-byte length prefix used by DNS over TCP.
func frame(m []byte) []byte {
	return append(binary.BigEndian.AppendUint16(nil, uint16(len(m))), m...)
}

// resolve queries the upstreams one after another, stagger apart, and returns the first response.
func (s *server) resolve(network string, q []byte) []byte {
	ups := upstreams(s.self)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := make(chan []byte, len(ups))
	for i, up := range ups {
		go func() {
			select {
			case <-time.After(time.Duration(i) * stagger):
				resp, _ := exchange(ctx, network, up, q)
				ch <- resp
			case <-ctx.Done():
				ch <- nil
			}
		}()
	}
	for range ups {
		if resp := <-ch; resp != nil {
			return resp
		}
	}
	return nil
}

func exchange(ctx context.Context, network, up string, q []byte) ([]byte, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, network, up)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(timeout))
	defer context.AfterFunc(ctx, func() { c.SetDeadline(time.Unix(1, 0)) })()

	if network == "tcp" {
		if _, err := c.Write(frame(q)); err != nil {
			return nil, err
		}
		return readTCP(c)
	}
	if _, err := c.Write(q); err != nil {
		return nil, err
	}
	buf := make([]byte, 65535)
	for {
		n, err := c.Read(buf)
		if err != nil {
			return nil, err
		}
		if n >= 2 && len(q) >= 2 && buf[0] == q[0] && buf[1] == q[1] {
			return buf[:n], nil
		}
	}
}

// upstreams returns the DNS servers configured on the Windows network adapters,
// ordered with adapters that have a gateway first, then by interface metric.
// Servers matching the listen address are excluded to avoid forwarding to ourselves.
func upstreams(self netip.AddrPort) []string {
	size := uint32(16 * 1024)
	var buf []byte
	for {
		buf = make([]byte, size)
		err := windows.GetAdaptersAddresses(windows.AF_UNSPEC,
			windows.GAA_FLAG_INCLUDE_GATEWAYS|windows.GAA_FLAG_SKIP_ANYCAST|windows.GAA_FLAG_SKIP_MULTICAST|windows.GAA_FLAG_SKIP_FRIENDLY_NAME,
			0, (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0])), &size)
		if err == nil {
			break
		} else if !errors.Is(err, windows.ERROR_BUFFER_OVERFLOW) {
			log.Printf("GetAdaptersAddresses: %v", err)
			return nil
		}
	}

	var adapters []*windows.IpAdapterAddresses
	local := map[netip.Addr]bool{}
	for a := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0])); a != nil; a = a.Next {
		for u := a.FirstUnicastAddress; u != nil; u = u.Next {
			if ip, ok := netip.AddrFromSlice(u.Address.IP()); ok {
				local[ip.Unmap()] = true
			}
		}
		if a.OperStatus == windows.IfOperStatusUp {
			adapters = append(adapters, a)
		}
	}
	slices.SortStableFunc(adapters, func(a, b *windows.IpAdapterAddresses) int {
		return cmp.Or(
			cmp.Compare(btoi(a.FirstGatewayAddress == nil), btoi(b.FirstGatewayAddress == nil)),
			cmp.Compare(min(a.Ipv4Metric, a.Ipv6Metric), min(b.Ipv4Metric, b.Ipv6Metric)),
		)
	})

	isSelf := func(ip netip.Addr) bool {
		if self.Port() != 53 {
			return false
		}
		if self.Addr().IsUnspecified() {
			return ip.IsLoopback() || local[ip]
		}
		return ip == self.Addr()
	}

	var out []string
	seen := map[netip.Addr]bool{}
	for _, a := range adapters {
		for d := a.FirstDnsServerAddress; d != nil; d = d.Next {
			ip, ok := netip.AddrFromSlice(d.Address.IP())
			if !ok {
				continue
			}
			ip = ip.Unmap()
			// skip fec0:0:0:ffff::1-3, the defaults Windows reports when no IPv6 DNS is configured
			if ip.Is6() && ip.As16()[0] == 0xfe && ip.As16()[1] == 0xc0 {
				continue
			}
			if seen[ip] || isSelf(ip) {
				continue
			}
			seen[ip] = true
			if ip.Is6() && ip.IsLinkLocalUnicast() {
				ip = ip.WithZone(strconv.Itoa(int(a.Ipv6IfIndex)))
			}
			out = append(out, netip.AddrPortFrom(ip, 53).String())
		}
	}
	return out
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

package api

import (
	"bufio"
	"net"
	"net/netip"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/proxyproto"
)

// clientAddrConn reports the client address named by a trusted forwarder's
// PROXY header, so HTTP handlers (through Request.RemoteAddr) and the Redis
// protocol (through RemoteAddr) see the real client instead of the forwarder.
type clientAddrConn struct {
	net.Conn
	client net.Addr
}

func (c *clientAddrConn) RemoteAddr() net.Addr { return c.client }

// acceptProxyHeader consumes a PROXY protocol v1 header when the connection
// comes from an address listed in trusted-proxies. It returns the connection
// to route, or ok=false when a trusted peer sent a malformed header and the
// connection must be closed. Other peers are never parsed: from them the
// header is ordinary bytes, which the HTTP server rejects.
func (s *Server) acceptProxyHeader(conn net.Conn, reader *bufio.Reader) (net.Conn, bool) {
	if !s.trustedProxyPeer(conn.RemoteAddr()) || !proxyproto.HasSignature(reader) {
		return conn, true
	}
	client, err := proxyproto.Read(reader)
	if err != nil {
		return nil, false
	}
	if client == nil {
		return conn, true
	}
	return &clientAddrConn{Conn: conn, client: client}, true
}

func (s *Server) trustedProxyPeer(addr net.Addr) bool {
	tcp, ok := addr.(*net.TCPAddr)
	if !ok || tcp == nil {
		return false
	}
	peer, ok := netip.AddrFromSlice(tcp.IP)
	if !ok {
		return false
	}
	peer = peer.Unmap()
	cfg := s.getConfig()
	if cfg == nil {
		return false
	}
	for _, entry := range cfg.TrustedProxies {
		entry = strings.TrimSpace(entry)
		if prefix, err := netip.ParsePrefix(entry); err == nil {
			if prefix.Contains(peer) {
				return true
			}
			continue
		}
		if trusted, err := netip.ParseAddr(entry); err == nil && trusted.Unmap() == peer {
			return true
		}
	}
	return false
}

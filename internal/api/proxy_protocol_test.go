package api

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// startProxyProtocolMux serves gin's view of the client (ClientIP) and the
// raw Request.RemoteAddr behind the gateway's protocol multiplexer.
func startProxyProtocolMux(t *testing.T, trusted []string) string {
	t.Helper()
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	if err := engine.SetTrustedProxies(trusted); err != nil {
		t.Fatalf("SetTrustedProxies: %v", err)
	}
	engine.GET("/whoami", func(c *gin.Context) {
		c.String(http.StatusOK, c.ClientIP()+" "+c.Request.RemoteAddr)
	})

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	cfg := &config.Config{}
	cfg.TrustedProxies = trusted
	server := &Server{cfg: cfg}
	muxLn := newMuxListener(listener.Addr(), 16)
	go func() { _ = server.acceptMuxConnections(listener, muxLn) }()
	srv := httptest.NewUnstartedServer(engine)
	srv.Listener = muxLn
	srv.Start()
	t.Cleanup(func() {
		_ = listener.Close()
		srv.Close()
	})
	return listener.Addr().String()
}

// exchange sends raw bytes on a fresh connection and returns everything the
// server writes before closing it.
func exchange(t *testing.T, addr, raw string) string {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err = conn.Write([]byte(raw)); err != nil {
		t.Fatalf("write: %v", err)
	}
	out, _ := io.ReadAll(conn)
	return string(out)
}

const whoami = "GET /whoami HTTP/1.1\r\nHost: gateway\r\nConnection: close\r\n"

func TestTrustedForwarderPassesTheClientAddress(t *testing.T) {
	addr := startProxyProtocolMux(t, []string{"127.0.0.1"})

	got := exchange(t, addr, "PROXY TCP4 100.64.1.2 100.105.235.98 51000 8317\r\n"+whoami+"\r\n")
	if !strings.Contains(got, "200 OK") || !strings.Contains(got, "100.64.1.2 100.64.1.2:51000") {
		t.Fatalf("IPv4 client not seen:\n%s", got)
	}

	got = exchange(t, addr, "PROXY TCP6 fd7a:115c:a1e0::1 fd7a:115c:a1e0::202a:eb63 40000 8317\r\n"+whoami+"\r\n")
	if !strings.Contains(got, "fd7a:115c:a1e0::1 [fd7a:115c:a1e0::1]:40000") {
		t.Fatalf("IPv6 client not seen:\n%s", got)
	}

	// A client behind the forwarder cannot pick its own address with
	// X-Forwarded-For: the address it arrives with is not a trusted proxy.
	got = exchange(t, addr, "PROXY TCP4 100.64.1.2 100.105.235.98 51000 8317\r\n"+whoami+"X-Forwarded-For: 127.0.0.1\r\n\r\n")
	if !strings.Contains(got, "100.64.1.2 100.64.1.2:51000") {
		t.Fatalf("forwarded header overrode the PROXY address:\n%s", got)
	}

	// Without a header a trusted peer is itself the client, as before.
	got = exchange(t, addr, whoami+"\r\n")
	if !strings.Contains(got, "200 OK") || !strings.Contains(got, " 127.0.0.1:") {
		t.Fatalf("direct loopback request changed:\n%s", got)
	}

	// UNKNOWN keeps the connection's own address.
	got = exchange(t, addr, "PROXY UNKNOWN\r\n"+whoami+"\r\n")
	if !strings.Contains(got, "200 OK") || !strings.Contains(got, " 127.0.0.1:") {
		t.Fatalf("UNKNOWN header not handled:\n%s", got)
	}
}

func TestUntrustedPeerCannotSendProxyHeader(t *testing.T) {
	for _, trusted := range [][]string{nil, {"127.0.0.2"}, {"10.0.0.0/8"}} {
		addr := startProxyProtocolMux(t, trusted)
		got := exchange(t, addr, "PROXY TCP4 100.64.1.2 100.105.235.98 51000 8317\r\n"+whoami+"\r\n")
		if strings.Contains(got, "100.64.1.2") || !strings.Contains(got, "400 Bad Request") {
			t.Fatalf("trusted=%v: untrusted PROXY header was honoured:\n%s", trusted, got)
		}
	}
}

func TestTrustedPeerMalformedProxyHeaderClosesConnection(t *testing.T) {
	addr := startProxyProtocolMux(t, []string{"127.0.0.0/8"})
	for _, header := range []string{
		"PROXY TCP4 100.64.1.2 100.105.235.98 51000\r\n",
		"PROXY TCP4 not-an-ip 100.105.235.98 1 2\r\n",
		"PROXY " + strings.Repeat("x", 200) + "\r\n",
	} {
		if got := exchange(t, addr, header+whoami+"\r\n"); got != "" {
			t.Fatalf("malformed header %q got a response:\n%s", header, got)
		}
	}
}

func TestProxyHeaderAddressReachesRedisProtocolAuth(t *testing.T) {
	cfg := &config.Config{}
	cfg.TrustedProxies = []string{"127.0.0.1"}
	server := &Server{cfg: cfg}
	client, peer := net.Pipe()
	defer client.Close()
	defer peer.Close()
	conn := &fixedRemoteConn{Conn: peer, remote: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 40000}}
	go func() {
		_, _ = client.Write([]byte("PROXY TCP4 100.64.1.2 100.105.235.98 51000 8317\r\n*1\r\n$4\r\nPING\r\n"))
	}()
	reader := bufio.NewReader(conn)
	routed, ok := server.acceptProxyHeader(conn, reader)
	if !ok {
		t.Fatal("valid header refused")
	}
	ip, local := resolveRemoteIP(routed.RemoteAddr())
	if ip != "100.64.1.2" || local {
		t.Fatalf("Redis protocol sees %q local=%v", ip, local)
	}
	if prefix, err := reader.Peek(1); err != nil || !isRedisRESPPrefix(prefix[0]) {
		t.Fatalf("RESP payload not left for the router: %q %v", prefix, err)
	}
}

type fixedRemoteConn struct {
	net.Conn
	remote net.Addr
}

func (c *fixedRemoteConn) RemoteAddr() net.Addr { return c.remote }

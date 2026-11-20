package proxyproto

import (
	"bufio"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
)

func TestHeaderRoundTrip(t *testing.T) {
	cases := []struct {
		name   string
		client *net.TCPAddr
		server *net.TCPAddr
		header string
	}{
		{"ipv4", &net.TCPAddr{IP: net.ParseIP("100.64.1.2"), Port: 51000}, &net.TCPAddr{IP: net.ParseIP("100.105.235.98"), Port: 8317},
			"PROXY TCP4 100.64.1.2 100.105.235.98 51000 8317\r\n"},
		{"ipv6", &net.TCPAddr{IP: net.ParseIP("fd7a:115c:a1e0::1"), Port: 40000}, &net.TCPAddr{IP: net.ParseIP("fd7a:115c:a1e0::202a:eb63"), Port: 8317},
			"PROXY TCP6 fd7a:115c:a1e0::1 fd7a:115c:a1e0::202a:eb63 40000 8317\r\n"},
		{"ipv4-mapped", &net.TCPAddr{IP: net.ParseIP("::ffff:100.64.1.2"), Port: 1}, &net.TCPAddr{IP: net.ParseIP("100.105.235.98"), Port: 8317},
			"PROXY TCP4 100.64.1.2 100.105.235.98 1 8317\r\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			header := string(Header(tc.client, tc.server))
			if header != tc.header {
				t.Fatalf("header = %q, want %q", header, tc.header)
			}
			reader := bufio.NewReader(strings.NewReader(header + "GET / HTTP/1.1\r\n"))
			if !HasSignature(reader) {
				t.Fatal("signature not recognised")
			}
			addr, err := Read(reader)
			if err != nil {
				t.Fatalf("Read: %v", err)
			}
			want := &net.TCPAddr{IP: net.ParseIP(strings.Fields(tc.header)[2]), Port: tc.client.Port}
			if addr.String() != want.String() {
				t.Fatalf("address = %s, want %s", addr, want)
			}
			rest, _ := io.ReadAll(reader)
			if string(rest) != "GET / HTTP/1.1\r\n" {
				t.Fatalf("payload after header = %q", rest)
			}
		})
	}
}

func TestHeaderUnknownForMixedOrNonTCP(t *testing.T) {
	v4 := &net.TCPAddr{IP: net.ParseIP("100.64.1.2"), Port: 1}
	v6 := &net.TCPAddr{IP: net.ParseIP("fd7a::1"), Port: 2}
	if got := string(Header(v4, v6)); got != "PROXY UNKNOWN\r\n" {
		t.Fatalf("mixed families = %q", got)
	}
	if got := string(Header(&net.UnixAddr{Name: "x"}, v4)); got != "PROXY UNKNOWN\r\n" {
		t.Fatalf("unix = %q", got)
	}
	addr, err := Read(bufio.NewReader(strings.NewReader("PROXY UNKNOWN\r\n")))
	if err != nil || addr != nil {
		t.Fatalf("UNKNOWN = %v, %v", addr, err)
	}
}

func TestHasSignatureDoesNotWaitForShortMessages(t *testing.T) {
	for _, prefix := range []string{"GET / HTTP/1.1\r\n", "*1\r\n$4\r\nPING\r\n", "PING\r\n", "POST /x"} {
		client, server := net.Pipe()
		go func() { _, _ = client.Write([]byte(prefix)) }()
		reader := bufio.NewReader(server)
		if HasSignature(reader) {
			t.Fatalf("%q recognised as a PROXY header", prefix)
		}
		_ = client.Close()
		_ = server.Close()
	}
}

func TestReadRejectsMalformedHeaders(t *testing.T) {
	for _, header := range []string{
		"PROXY TCP4 100.64.1.2 100.105.235.98 51000 8317\n",
		"PROXY TCP4 100.64.1.2 100.105.235.98 51000\r\n",
		"PROXY TCP4 fd7a::1 100.105.235.98 1 2\r\n",
		"PROXY TCP6 100.64.1.2 fd7a::1 1 2\r\n",
		"PROXY TCP4 100.64.1.2 100.105.235.98 051000 8317\r\n",
		"PROXY TCP4 100.64.1.2 100.105.235.98 70000 8317\r\n",
		"PROXY TCP4 100.64.1.2 100.105.235.98 -1 8317\r\n",
		"PROXY UDP4 100.64.1.2 100.105.235.98 1 2\r\n",
		"PROXY TCP4 host 100.105.235.98 1 2\r\n",
		"PROXY TCP4  100.64.1.2 100.105.235.98 1 2\r\n",
		"PROXY TCP4 100.64.1.2 100.105.235.98 1 2",
		"PROXY " + strings.Repeat("1", 120) + "\r\n",
	} {
		if _, err := Read(bufio.NewReader(strings.NewReader(header))); !errors.Is(err, ErrInvalidHeader) {
			t.Fatalf("%q accepted (err %v)", header, err)
		}
	}
}

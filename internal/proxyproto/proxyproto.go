// Package proxyproto writes and reads the human-readable PROXY protocol
// version 1 header. A TCP forwarder in front of the gateway uses it to pass
// the original client address, which a plain TCP relay would otherwise hide.
//
// Specification: https://www.haproxy.org/download/2.9/doc/proxy-protocol.txt
package proxyproto

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

// Signature starts every version 1 header.
const Signature = "PROXY "

// maxHeaderLength is the longest valid version 1 header, CRLF included.
const maxHeaderLength = 107

// ErrInvalidHeader reports a header that starts with the signature but does
// not follow the specification. The connection must be closed.
var ErrInvalidHeader = errors.New("invalid PROXY protocol header")

// Header returns the version 1 header for a connection from client to server.
// Addresses that are not TCP, or whose families differ, produce the UNKNOWN
// form, which tells the receiver to keep the connection's own address.
func Header(client, server net.Addr) []byte {
	source, okSource := tcpAddrPort(client)
	destination, okDestination := tcpAddrPort(server)
	if !okSource || !okDestination || source.Addr().Is4() != destination.Addr().Is4() {
		return []byte("PROXY UNKNOWN\r\n")
	}
	family := "TCP6"
	if source.Addr().Is4() {
		family = "TCP4"
	}
	return []byte(fmt.Sprintf("PROXY %s %s %s %d %d\r\n", family,
		source.Addr().String(), destination.Addr().String(), source.Port(), destination.Port()))
}

func tcpAddrPort(addr net.Addr) (netip.AddrPort, bool) {
	tcp, ok := addr.(*net.TCPAddr)
	if !ok || tcp == nil {
		return netip.AddrPort{}, false
	}
	ip, ok := netip.AddrFromSlice(tcp.IP)
	if !ok {
		return netip.AddrPort{}, false
	}
	// A dual-stack socket reports IPv4 peers as IPv4-mapped IPv6 addresses.
	return netip.AddrPortFrom(ip.Unmap(), uint16(tcp.Port)), true
}

// HasSignature reports whether the buffered stream starts with a version 1
// header. It waits only for as many bytes as it needs to rule one out, so a
// client that sends a short first message is never blocked.
func HasSignature(reader *bufio.Reader) bool {
	for n := 1; n <= len(Signature); n++ {
		prefix, err := reader.Peek(n)
		if err != nil || !bytes.Equal(prefix, []byte(Signature[:n])) {
			return false
		}
	}
	return true
}

// Read consumes a version 1 header from reader. It returns the client address
// it names, or nil for the UNKNOWN form. Call it only after HasSignature.
func Read(reader *bufio.Reader) (net.Addr, error) {
	line := make([]byte, 0, maxHeaderLength)
	for {
		b, err := reader.ReadByte()
		if err != nil {
			return nil, ErrInvalidHeader
		}
		line = append(line, b)
		if b == '\n' {
			break
		}
		if len(line) >= maxHeaderLength {
			return nil, ErrInvalidHeader
		}
	}
	text, ok := strings.CutSuffix(string(line), "\r\n")
	if !ok {
		return nil, ErrInvalidHeader
	}
	fields := strings.Split(text, " ")
	if len(fields) >= 2 && fields[0] == "PROXY" && fields[1] == "UNKNOWN" {
		return nil, nil
	}
	if len(fields) != 6 || fields[0] != "PROXY" {
		return nil, ErrInvalidHeader
	}
	source, errSource := netip.ParseAddr(fields[2])
	destination, errDestination := netip.ParseAddr(fields[3])
	if errSource != nil || errDestination != nil || source.Zone() != "" || destination.Zone() != "" {
		return nil, ErrInvalidHeader
	}
	switch fields[1] {
	case "TCP4":
		if !source.Is4() || !destination.Is4() {
			return nil, ErrInvalidHeader
		}
	case "TCP6":
		if !source.Is6() || !destination.Is6() {
			return nil, ErrInvalidHeader
		}
	default:
		return nil, ErrInvalidHeader
	}
	sourcePort, okSource := parsePort(fields[4])
	_, okDestination := parsePort(fields[5])
	if !okSource || !okDestination {
		return nil, ErrInvalidHeader
	}
	return net.TCPAddrFromAddrPort(netip.AddrPortFrom(source, sourcePort)), nil
}

// parsePort accepts a decimal port without sign or leading zeros.
func parsePort(value string) (uint16, bool) {
	if value == "" || (len(value) > 1 && value[0] == '0') {
		return 0, false
	}
	port, err := strconv.ParseUint(value, 10, 16)
	if err != nil {
		return 0, false
	}
	return uint16(port), true
}

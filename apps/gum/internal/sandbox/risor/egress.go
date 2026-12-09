// Package risor — egress allowlist helper for gum-9wb (spec §11).
package risor

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"syscall"
)

// matchHostAllowlist is documented in sandbox.go.
// (function body is in sandbox.go)

var (
	cgnatPrefix    = netip.MustParsePrefix("100.64.0.0/10")
	reservedPrefix = netip.MustParsePrefix("240.0.0.0/4")
)

// isBlockedEgressAddr reports whether addr falls in a range the sandbox must
// not reach when AllowPrivateEgress is false (gum-j1ly). Zones are stripped and
// IPv4-mapped IPv6 forms are unmapped before classification so zoned link-local
// addresses (fe80::1%en0) and ::ffff:100.64.0.1 cannot bypass the guard.
func isBlockedEgressAddr(addr netip.Addr) bool {
	a := addr.WithZone("").Unmap()
	return a.IsLoopback() ||
		a.IsPrivate() ||
		a.IsLinkLocalUnicast() ||
		a.IsLinkLocalMulticast() ||
		a.IsMulticast() ||
		a.IsUnspecified() ||
		cgnatPrefix.Contains(a) ||
		reservedPrefix.Contains(a)
}

// isBlockedEgressIP adapts net.IP callers (tests) to isBlockedEgressAddr.
func isBlockedEgressIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	addr, ok := netip.AddrFromSlice(ip)
	return !ok || isBlockedEgressAddr(addr)
}

// egressDialControl is the net.Dialer Control hook that enforces the SSRF
// guard (gum-j1ly). Control runs after DNS resolution with the concrete
// ip:port about to be dialed, so it rejects both literal private-IP targets
// and hostnames that resolve into an internal range. Unparseable addresses
// fail closed.
func egressDialControl(_, address string, _ syscall.RawConn) error {
	host, _, splitErr := net.SplitHostPort(address)
	if splitErr != nil {
		host = address
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || isBlockedEgressAddr(addr) {
		return fmt.Errorf("EGRESS_PRIVATE_IP_DENIED: refusing to dial private/loopback/link-local address %s", address)
	}
	return nil
}

// syncDialTransport is a minimal http.RoundTripper that dials synchronously
// within the request's context. It never spawns background goroutines, unlike
// http.Transport which deliberately detaches its dial goroutines from the
// request context (via context.WithoutCancel in getConn) to support connection
// reuse. For the sandbox's short-lived, no-keepalive HTTP calls this
// transparent detachment causes goroutine leaks that goleak catches in tests.
//
// Implementation: resolve → dial → (TLS) → write request → read response,
// all inside the request context. One goroutine, no background work.
type syncDialTransport struct {
	// allowPrivateEgress, when true, disables the SSRF guard so the dialer may
	// reach private/loopback/link-local addresses (test-only). See Options.
	allowPrivateEgress bool
}

func (t syncDialTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	addr := req.URL.Host
	if req.URL.Port() == "" {
		if strings.ToLower(req.URL.Scheme) == "https" {
			addr = net.JoinHostPort(req.URL.Hostname(), "443")
		} else {
			addr = net.JoinHostPort(req.URL.Hostname(), "80")
		}
	}

	// Dial synchronously with the request context (includes the HTTPTimeout).
	// FallbackDelay: -1 disables Happy Eyeballs to avoid parallel goroutines.
	dialer := &net.Dialer{FallbackDelay: -1}
	if !t.allowPrivateEgress {
		dialer.Control = egressDialControl
	}
	rawConn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("dial: %w", err)
	}

	var conn interface {
		net.Conn
	} = rawConn

	// Wrap in TLS if needed.
	if strings.ToLower(req.URL.Scheme) == "https" {
		tlsConn := tls.Client(rawConn, &tls.Config{
			ServerName: req.URL.Hostname(),
			MinVersion: tls.VersionTLS12,
		})
		// Handshake with the request context.
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = rawConn.Close()
			return nil, fmt.Errorf("tls handshake: %w", err)
		}
		conn = tlsConn
	}

	// Propagate context cancellation to the connection I/O.
	// When ctx is done, close the connection so pending reads/writes unblock.
	// Ownership of the cancel handle transfers to connClosingBody on the
	// success path; on error paths the deferred cleanup fires the cancel.
	stopFn := context.AfterFunc(ctx, func() { _ = conn.Close() })
	ownedByBody := false
	defer func() {
		if !ownedByBody {
			stopFn()
		}
	}()

	// ctxErrOrWrap returns the context error if the context is done (so the
	// caller gets "deadline exceeded" / "context canceled" instead of the
	// lower-level "use of closed network connection").
	ctxErrOrWrap := func(op string, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("%s: %w", op, err)
	}

	// Write request.
	if err := req.Write(conn); err != nil {
		_ = conn.Close()
		return nil, ctxErrOrWrap("write request", err)
	}

	// Read response.
	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		_ = conn.Close()
		return nil, ctxErrOrWrap("read response", err)
	}

	// The response body reads from conn. Transfer ownership to connClosingBody.
	resp.Body = &connClosingBody{ReadCloser: resp.Body, conn: conn, stop: stopFn}
	ownedByBody = true
	return resp, nil
}

// connClosingBody wraps a response body and closes the underlying connection
// when the body is closed.
type connClosingBody struct {
	io.ReadCloser
	conn net.Conn
	stop func() bool // cancel the AfterFunc
}

func (b *connClosingBody) Close() error {
	b.stop()
	err := b.ReadCloser.Close()
	if connErr := b.conn.Close(); connErr != nil {
		return errors.Join(err, connErr)
	}
	return err
}

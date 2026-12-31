// Package egress is the only way out of a sandbox: it decides, at the moment of each connection, which
// address a function may reach.
package egress

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Ranges that net/netip does not already name as private, loopback, link-local or multicast.
var reserved = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
}

// The part of IPv6 given to the public internet. What it holds for tunnels leads back to IPv4.
var (
	publicV6 = netip.MustParsePrefix("2000::/3")
	tunnels  = []netip.Prefix{
		netip.MustParsePrefix("2001::/23"),
		netip.MustParsePrefix("2001:db8::/32"),
		netip.MustParsePrefix("2002::/16"),
		netip.MustParsePrefix("3fff::/20"),
	}
)

func public(address netip.Addr) bool {
	address = address.Unmap()
	in := func(prefix netip.Prefix) bool { return prefix.Contains(address) }
	if address.Is4() {
		return address.IsGlobalUnicast() && !address.IsPrivate() && !slices.ContainsFunc(reserved, in)
	}
	return address.Zone() == "" && publicV6.Contains(address) && !slices.ContainsFunc(tunnels, in)
}

// attached tells whether address is on a network of this service, where the other services are:
// Docker can give one public addresses, of IPv6 above all.
func attached(address netip.Addr, own []net.Addr) bool {
	return slices.ContainsFunc(own, func(one net.Addr) bool {
		network, ok := one.(*net.IPNet)
		return ok && network.Contains(address.Unmap().AsSlice())
	})
}

// ErrRefused reports a destination that functions may not reach.
var ErrRefused = errors.New("destination refused")

// dialPublic connects to an address it checked itself: the name is not resolved a second time. A
// name with one private address among public ones is refused.
func dialPublic(ctx context.Context, network, target string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		return nil, err
	}
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	own, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	for _, address := range addresses {
		if !public(address) || attached(address, own) {
			return nil, fmt.Errorf("%w: %s", ErrRefused, host)
		}
	}
	dialer := net.Dialer{Timeout: dialTimeout}
	for _, address := range addresses {
		var connection net.Conn
		if connection, err = dialer.DialContext(ctx, network, net.JoinHostPort(address.Unmap().String(), port)); err == nil {
			return connection, nil
		}
	}
	if err == nil {
		err = errors.New("no address")
	}
	return nil, err
}

// APIHost is the name under which a function calls the project's own API, through the gateway.
const APIHost = "api.baseveo.internal"

const (
	// DepthHeader counts how many functions called each other to get here.
	DepthHeader = "Baseveo-Function-Depth"
	// KeyHeader shows the gateway that a call comes from a function, so that all functions
	// together are not counted as one client address.
	KeyHeader = "Baseveo-Functions-Key"

	dialTimeout = 5 * time.Second
)

// Settings say what every proxy of the service allows.
type Settings struct {
	// Gateway is the internal host and port of the gateway.
	Gateway string
	// GatewayKey goes with each call to the gateway.
	GatewayKey string
	// AllowedHosts, when not empty, are the only names a function may reach. ".example.com"
	// stands for every name below example.com.
	AllowedHosts []string
	// Connections bounds what one process holds open.
	Connections int
	// Refused is called for each refused destination, for metrics.
	Refused func()
}

// Proxy serves the connections of one process.
type Proxy struct {
	settings  Settings
	slots     chan struct{}
	transport *http.Transport
	// depth is the number of the current call in a chain of functions.
	depth func() int
}

// New returns a proxy. depth tells how deep in a chain of functions the current call is.
func New(settings Settings, depth func() int) *Proxy {
	proxy := &Proxy{settings: settings, slots: make(chan struct{}, settings.Connections), depth: depth}
	proxy.transport = &http.Transport{DialContext: proxy.dial, DisableKeepAlives: true, DisableCompression: true}
	return proxy
}

func isAPI(host string) bool { return strings.EqualFold(strings.TrimSuffix(host, "."), APIHost) }

func (proxy *Proxy) dial(ctx context.Context, _, target string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		return nil, err
	}
	if isAPI(host) {
		if port != "80" {
			return nil, fmt.Errorf("%w: %s", ErrRefused, target)
		}
		return (&net.Dialer{Timeout: dialTimeout}).DialContext(ctx, "tcp", proxy.settings.Gateway)
	}
	if !proxy.allows(host) {
		return nil, fmt.Errorf("%w: %s is not an allowed host", ErrRefused, host)
	}
	return dialPublic(ctx, "tcp", target)
}

func (proxy *Proxy) allows(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	return len(proxy.settings.AllowedHosts) == 0 || slices.ContainsFunc(proxy.settings.AllowedHosts, func(allowed string) bool {
		return host == allowed || strings.HasPrefix(allowed, ".") && strings.HasSuffix(host, allowed)
	})
}

func (proxy *Proxy) take() bool {
	select {
	case proxy.slots <- struct{}{}:
		return true
	default:
		return false
	}
}

func (proxy *Proxy) release() { <-proxy.slots }

// ServeHTTP answers the requests of HTTP_PROXY and HTTPS_PROXY.
func (proxy *Proxy) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if !proxy.take() {
		http.Error(writer, "too many connections in this process", http.StatusTooManyRequests)
		return
	}
	defer proxy.release()
	if request.Method == http.MethodConnect {
		proxy.tunnel(writer, request)
		return
	}
	if request.URL.Scheme != "http" || request.URL.Host == "" {
		http.Error(writer, "not a proxy request", http.StatusBadRequest)
		return
	}
	(&httputil.ReverseProxy{
		Rewrite: func(out *httputil.ProxyRequest) {
			// Whatever the function wrote there, only the service says these.
			out.Out.Header.Del(KeyHeader)
			out.Out.Header.Del(DepthHeader)
			if isAPI(out.In.URL.Hostname()) {
				out.Out.Header.Set(KeyHeader, proxy.settings.GatewayKey)
				out.Out.Header.Set(DepthHeader, strconv.Itoa(proxy.depth()+1))
			}
		},
		Transport:     proxy.transport,
		FlushInterval: -1,
		ErrorHandler:  func(writer http.ResponseWriter, _ *http.Request, err error) { proxy.fail(writer, err) },
	}).ServeHTTP(writer, request)
}

func (proxy *Proxy) tunnel(writer http.ResponseWriter, request *http.Request) {
	// In a tunnel the gateway would not learn that a function calls, nor how deep.
	if host, _, err := net.SplitHostPort(request.Host); err == nil && isAPI(host) {
		proxy.fail(writer, fmt.Errorf("%w: a tunnel to the project's API", ErrRefused))
		return
	}
	outside, err := proxy.dial(request.Context(), "tcp", request.Host)
	if err != nil {
		proxy.fail(writer, err)
		return
	}
	defer func() { _ = outside.Close() }()
	inside, buffered, err := http.NewResponseController(writer).Hijack()
	if err != nil {
		return
	}
	defer func() { _ = inside.Close() }()
	if _, err := io.WriteString(inside, "HTTP/1.1 200 OK\r\n\r\n"); err != nil {
		return
	}
	Join(inside, buffered.Reader, outside)
}

// fail says which of the two happened, and nothing about the addresses behind a name.
func (proxy *Proxy) fail(writer http.ResponseWriter, err error) {
	if errors.Is(err, ErrRefused) {
		if proxy.settings.Refused != nil {
			proxy.settings.Refused()
		}
		http.Error(writer, "functions may not reach this destination", http.StatusForbidden)
		return
	}
	http.Error(writer, "the destination does not answer", http.StatusBadGateway)
}

// Forward serves one declared TCP destination, until listener closes.
func (proxy *Proxy) Forward(listener net.Listener, target string) {
	for {
		inside, err := listener.Accept()
		if err != nil {
			return
		}
		go func() {
			defer func() { _ = inside.Close() }()
			if !proxy.take() {
				return
			}
			defer proxy.release()
			ctx, cancel := context.WithTimeout(context.Background(), 2*dialTimeout)
			outside, err := proxy.dialDeclared(ctx, target)
			cancel()
			if err != nil {
				if errors.Is(err, ErrRefused) && proxy.settings.Refused != nil {
					proxy.settings.Refused()
				}
				return
			}
			defer func() { _ = outside.Close() }()
			Join(inside, bufio.NewReader(inside), outside)
		}()
	}
}

// dialDeclared reaches a declared destination. The operator's list of hosts counts there too: a
// version declares its own destinations.
func (proxy *Proxy) dialDeclared(ctx context.Context, target string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(target)
	if err != nil {
		return nil, err
	}
	if !proxy.allows(host) {
		return nil, fmt.Errorf("%w: %s is not an allowed host", ErrRefused, host)
	}
	return dialPublic(ctx, "tcp", target)
}

// Join copies both ways until both are done. fromInside reads inside, with what was already read.
func Join(inside net.Conn, fromInside io.Reader, outside net.Conn) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, err := io.Copy(outside, fromInside)
		closeWrite(outside, err)
	}()
	_, err := io.Copy(inside, outside)
	closeWrite(inside, err)
	<-done
}

// closeWrite passes the end of a stream on. A stream that broke ends both ways, so that the other
// copy does not wait for ever.
func closeWrite(connection net.Conn, err error) {
	if half, ok := connection.(interface{ CloseWrite() error }); ok && err == nil {
		_ = half.CloseWrite()
		return
	}
	_ = connection.Close()
}

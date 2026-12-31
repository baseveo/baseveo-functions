package egress

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPublic(t *testing.T) {
	for _, address := range []string{"1.1.1.1", "93.184.215.14", "2606:4700:4700::1111", "::ffff:1.1.1.1"} {
		if !public(netip.MustParseAddr(address)) {
			t.Errorf("%s must be allowed", address)
		}
	}
	for _, address := range []string{
		"0.0.0.0", "10.1.2.3", "100.64.0.1", "127.0.0.1", "169.254.169.254", "172.17.0.1", "192.168.0.1", "198.18.0.1", "224.0.0.1", "255.255.255.255",
		"::", "::1", "::ffff:127.0.0.1", "::ffff:169.254.169.254", "fc00::1", "fd00:ec2::254", "fe80::1", "fe80::1%eth0", "ff02::1",
		"64:ff9b::a00:1", "2001::1", "2001:db8::1", "2002:a00:1::", "::10.0.0.1",
	} {
		if public(netip.MustParseAddr(address)) {
			t.Errorf("%s must be refused", address)
		}
	}
}

func TestTheNetworksOfTheServiceAreRefusedEvenWithPublicAddresses(t *testing.T) {
	var own []net.Addr
	for _, network := range []string{"2a01:4f8::5/64", "51.15.0.9/24"} {
		address, block, err := net.ParseCIDR(network)
		require.NoError(t, err)
		own = append(own, &net.IPNet{IP: address, Mask: block.Mask})
	}
	for address, expected := range map[string]bool{
		"2a01:4f8::1": true, "51.15.0.1": true, "::ffff:51.15.0.1": true, "2a01:4f8:0:1::1": false, "51.15.1.1": false,
	} {
		assert.Equal(t, expected, attached(netip.MustParseAddr(address), own), address)
	}
}

func TestTheListOfHostsCountsForDeclaredDestinations(t *testing.T) {
	proxy := New(Settings{AllowedHosts: []string{".allowed.test"}, Connections: 1}, func() int { return 0 })
	_, err := proxy.dialDeclared(t.Context(), "db.other.test:5432")
	require.ErrorIs(t, err, ErrRefused)
	_, err = proxy.dialDeclared(t.Context(), "db.allowed.test:5432")
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrRefused, "only its name is unknown here")
}

func TestTheGatewayAlwaysLearnsThatAFunctionCalls(t *testing.T) {
	var seen []string
	gateway := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		seen = append(seen, request.Header.Get(KeyHeader)+" "+request.Header.Get(DepthHeader))
	}))
	defer gateway.Close()
	proxy := httptest.NewServer(New(Settings{Gateway: gateway.Listener.Addr().String(), GatewayKey: "key", Connections: 9}, func() int { return 2 }))
	defer proxy.Close()
	address, err := url.Parse(proxy.URL)
	require.NoError(t, err)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(address)}}
	for _, host := range []string{APIHost, "API.baseveo.internal", APIHost + "."} {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+host+"/", nil)
		require.NoError(t, err)
		request.Header.Set(DepthHeader, "0")
		response, err := client.Do(request)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())

		tunnel := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: host + ":80"}, Host: host + ":80", Header: http.Header{}}
		answer := httptest.NewRecorder()
		New(Settings{Gateway: gateway.Listener.Addr().String(), Connections: 9}, func() int { return 2 }).ServeHTTP(answer, tunnel)
		assert.Equal(t, http.StatusForbidden, answer.Code, host)
	}
	assert.Equal(t, []string{"key 3", "key 3", "key 3"}, seen)
}

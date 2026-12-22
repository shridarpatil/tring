package main

import (
	"net"
	"net/netip"
)

// rtcAdvertise is the private host:port a gateway announces for its /rtc,
// where the api relays browser sockets. set (gateway_rtc_advertise) wins when
// given. Otherwise the gateway works it out, so gateways started from one
// image and one config each announce their own address: the port is the one
// it listens on (listen, gateway_addr), and the host is the listen host when
// that names one interface, else the local address this machine uses to reach
// Redis. The api shares Redis with every gateway, so that is an address on a
// network the api is on too: loopback when they share a box, the private
// address when they do not. Without Redis (redisAddr empty) only a process
// running both roles relays, to itself, over loopback.
//
// localAddr reports the local IP used to reach a host:port; nil in production
// (localAddrFor), a fake in tests.
func rtcAdvertise(set, listen, redisAddr string, localAddr func(hostport string) (netip.Addr, error)) string {
	if set != "" {
		return set
	}
	if localAddr == nil {
		localAddr = localAddrFor
	}
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		// Not a host:port we can read a port from; the api will refuse it and
		// say so, which is clearer than guessing one.
		return listen
	}
	if ip, perr := netip.ParseAddr(host); perr == nil && !ip.IsUnspecified() {
		return net.JoinHostPort(ip.String(), port)
	}
	ip := netip.AddrFrom4([4]byte{127, 0, 0, 1})
	if redisAddr != "" {
		if a, lerr := localAddr(redisAddr); lerr == nil && a.IsValid() {
			ip = a.Unmap()
		}
	}
	return net.JoinHostPort(ip.String(), port)
}

// localAddrFor reports the local IP the kernel would use to reach hostport.
// Connecting a UDP socket sends nothing; it only makes the kernel choose the
// route. IPv4 first: the relay and gateway_cidrs are written for it.
func localAddrFor(hostport string) (netip.Addr, error) {
	var lastErr error
	for _, network := range []string{"udp4", "udp"} {
		c, err := net.Dial(network, hostport)
		if err != nil {
			lastErr = err
			continue
		}
		ap, perr := netip.ParseAddrPort(c.LocalAddr().String())
		_ = c.Close()
		if perr != nil {
			lastErr = perr
			continue
		}
		return ap.Addr(), nil
	}
	return netip.Addr{}, lastErr
}

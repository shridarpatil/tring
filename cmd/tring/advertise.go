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

// sipAdvertise is the IP a gateway gives FreeSWITCH for its phone legs: where
// a pulled call's SIP is sent and where its RTP goes. set
// (fsplug_sip_advertise) wins when given. Otherwise the gateway works it out
// as the local address this machine uses to reach FreeSWITCH (fsSIP,
// fsplug_fs_sip), so gateways started from one image and one config each
// give their own: loopback when FreeSWITCH shares the box, the private
// address when it does not. A wrong address here is silent, a call that
// connects with no audio, so a route that cannot be read falls back to
// loopback, which only ever reaches a FreeSWITCH on the same box.
//
// localAddr is as in rtcAdvertise.
func sipAdvertise(set, fsSIP string, localAddr func(hostport string) (netip.Addr, error)) string {
	if set != "" {
		return set
	}
	if localAddr == nil {
		localAddr = localAddrFor
	}
	if fsSIP != "" {
		if a, err := localAddr(fsSIP); err == nil && a.IsValid() && !a.IsUnspecified() {
			return a.Unmap().String()
		}
	}
	return "127.0.0.1"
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

package esphome

import (
	"context"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/libp2p/zeroconf/v2"
	"gitlab.com/tozd/go/errors"
)

// ServiceType is the mDNS (DNS-SD) service ESPHome devices announce, and
// linux-voice-assistant too.
const ServiceType = "_esphomelib._tcp"

// Service is an ESPHome device announced on the local network.
type Service struct {
	// Name is the device's name: its mDNS instance name, e.g.
	// "home-assistant-voice-0a1b2c".
	Name string
	// FriendlyName is the TXT record's friendly_name; it may be empty.
	FriendlyName string
	// MAC is the TXT record's mac, normalized (NormalizeMAC); it may be
	// empty.
	MAC string
	// Address is host:port to dial, from the device's announced IPv4
	// address (a routable one before a link-local one).
	Address string
	// Addresses are host:port for every IPv4 address the device announced,
	// Address among them; a device with several isn't moving when the order
	// changes.
	Addresses []string
	// Encrypted reports the TXT record's api_encryption: the device
	// expects an API encryption key.
	Encrypted bool
}

const (
	// rebrowseEvery restarts browsing, which reports every device again:
	// a browse reports a device only once per announcement, so an address
	// change would otherwise go unnoticed until its record expires.
	rebrowseEvery = 2 * time.Minute
	// retryEvery is how long Browse waits after mDNS failed (e.g. no
	// network yet).
	retryEvery = 30 * time.Second
)

// Browse reports the ESPHome devices announced on the local network over
// mDNS, calling found from one goroutine, until ctx ends. Each device is
// reported when it's first seen and again every few minutes while it's
// announced (with its current address), so found should ignore devices it
// already knows at the same address. When mDNS fails (no network yet),
// Browse logs it and tries again. It returns when ctx ends.
func Browse(ctx context.Context, logger *slog.Logger, found func(Service)) {
	for ctx.Err() == nil {
		bctx, cancel := context.WithTimeout(ctx, rebrowseEvery)
		err := browse(bctx, found)
		cancel()
		if err == nil || ctx.Err() != nil {
			continue
		}
		logger.Warn("Can't look for satellites on the network (mDNS), retrying",
			slog.Duration("in", retryEvery), slog.String("error", err.Error()))
		select {
		case <-ctx.Done():
		case <-time.After(retryEvery):
		}
	}
}

// browse runs one mDNS browse until ctx ends.
func browse(ctx context.Context, found func(Service)) error {
	entries := make(chan *zeroconf.ServiceEntry)
	errc := make(chan error, 1)
	// IPv4 only: satellites are dialled over IPv4, and a host without IPv6
	// would fail the browse altogether.
	go func() {
		errc <- zeroconf.Browse(ctx, ServiceType, "local.", entries, zeroconf.SelectIPTraffic(zeroconf.IPv4))
	}()
	for {
		select {
		case e, ok := <-entries:
			if !ok { // the browse ended; its result follows
				return errors.WithStack(<-errc)
			}
			if s, ok := service(e); ok {
				found(s)
			}
		case err := <-errc:
			// The browse ended, and entries is closed, or it never started
			// (then entries is never closed).
			return errors.WithStack(err)
		}
	}
}

// service converts a browse entry; ok is false for one without an IPv4
// address or port.
func service(e *zeroconf.ServiceEntry) (Service, bool) {
	ip := pickIPv4(e.AddrIPv4)
	if ip == nil || e.Port == 0 {
		return Service{}, false
	}
	txt := parseTXT(e.Text)
	port := strconv.Itoa(e.Port)
	var addrs []string
	for _, a := range e.AddrIPv4 {
		if a.To4() != nil && !a.IsUnspecified() {
			addrs = append(addrs, net.JoinHostPort(a.String(), port))
		}
	}
	return Service{
		Name:         e.Instance,
		FriendlyName: txt["friendly_name"],
		MAC:          NormalizeMAC(txt["mac"]),
		Address:      net.JoinHostPort(ip.String(), port),
		Addresses:    addrs,
		Encrypted:    txt["api_encryption"] != "",
	}, true
}

// Has reports whether address is one of the device's announced addresses.
func (s Service) Has(address string) bool {
	return address == s.Address || slices.Contains(s.Addresses, address)
}

// pickIPv4 prefers a routable address over a link-local one.
func pickIPv4(ips []net.IP) net.IP {
	var fallback net.IP
	for _, ip := range ips {
		if ip.To4() == nil || ip.IsUnspecified() {
			continue
		}
		if !ip.IsLinkLocalUnicast() {
			return ip
		}
		if fallback == nil {
			fallback = ip
		}
	}
	return fallback
}

// parseTXT turns TXT strings ("key=value") into a map.
func parseTXT(txt []string) map[string]string {
	m := make(map[string]string, len(txt))
	for _, kv := range txt {
		k, v, _ := strings.Cut(kv, "=")
		m[strings.ToLower(k)] = v
	}
	return m
}

// NormalizeMAC writes a MAC address as lowercase hex digits without
// separators ("AA:BB:CC:DD:EE:FF" and "aabbccddeeff" are both
// "aabbccddeeff"), so addresses from mDNS, device info and configuration
// compare equal.
func NormalizeMAC(mac string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'f':
			return r
		case r >= 'A' && r <= 'F':
			return r + ('a' - 'A')
		default:
			return -1
		}
	}, mac)
}

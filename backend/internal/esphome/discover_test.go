package esphome

import (
	"context"
	"log/slog"
	"net"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/libp2p/zeroconf/v2"
)

func TestNormalizeMAC(t *testing.T) {
	for in, want := range map[string]string{
		"AA:BB:CC:DD:EE:FF": "aabbccddeeff",
		"aa-bb-cc-dd-ee-ff": "aabbccddeeff",
		"aabbccddeeff":      "aabbccddeeff",
		"":                  "",
	} {
		if got := NormalizeMAC(in); got != want {
			t.Errorf("NormalizeMAC(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestService(t *testing.T) {
	e := &zeroconf.ServiceEntry{
		ServiceRecord: zeroconf.ServiceRecord{Instance: "home-assistant-voice-0a1b2c"},
		Port:          6053,
		Text:          []string{"friendly_name=Kitchen", "mac=AABBCCDDEEFF", "api_encryption=Noise_NNpsk0_25519_ChaChaPoly_SHA256", "version"},
		AddrIPv4:      []net.IP{net.ParseIP("169.254.3.4"), net.ParseIP("192.168.1.20")},
	}
	got, ok := service(e)
	want := Service{Name: "home-assistant-voice-0a1b2c", FriendlyName: "Kitchen", MAC: "aabbccddeeff",
		Address: "192.168.1.20:6053", Addresses: []string{"169.254.3.4:6053", "192.168.1.20:6053"}, Encrypted: true}
	if !ok || !reflect.DeepEqual(got, want) {
		t.Errorf("service = %+v, %v; want %+v", got, ok, want)
	}

	if !got.Has("169.254.3.4:6053") || got.Has("192.168.1.21:6053") {
		t.Error("Has doesn't match the announced addresses")
	}

	// linux-voice-assistant: named lva-<mac>, no friendly name or
	// encryption in its TXT.
	e = &zeroconf.ServiceEntry{
		ServiceRecord: zeroconf.ServiceRecord{Instance: "lva-aabbccddeeff"},
		Port:          6053,
		Text:          []string{"version=2025.9.0", "mac=aa:bb:cc:dd:ee:ff", "platform=HOST"},
		AddrIPv4:      []net.IP{net.ParseIP("192.168.1.30")},
	}
	got, ok = service(e)
	want = Service{Name: "lva-aabbccddeeff", MAC: "aabbccddeeff", Address: "192.168.1.30:6053", Addresses: []string{"192.168.1.30:6053"}}
	if !ok || !reflect.DeepEqual(got, want) {
		t.Errorf("service = %+v, %v; want %+v", got, ok, want)
	}

	// Without an IPv4 address there's nothing to dial.
	e.AddrIPv4 = nil
	if _, ok := service(e); ok {
		t.Error("service without an IPv4 address: ok")
	}
}

// TestBrowse announces a device on the local network and finds it. It
// needs multicast on a real interface, so it runs only with
// ALFRED_TEST_MDNS=1.
func TestBrowse(t *testing.T) {
	if os.Getenv("ALFRED_TEST_MDNS") == "" {
		t.Skip("set ALFRED_TEST_MDNS=1 to test mDNS on the local network")
	}
	server, err := zeroconf.RegisterProxy("alfred-test-sat", ServiceType, "local.", 16053, "alfred-test-sat",
		[]string{"192.0.2.10"}, []string{"mac=02:00:00:00:00:99", "friendly_name=Test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Shutdown()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	foundc := make(chan Service, 16)
	go Browse(ctx, slog.New(slog.DiscardHandler), func(s Service) { foundc <- s })
	for {
		select {
		case s := <-foundc:
			if s.Name != "alfred-test-sat" {
				continue
			}
			want := Service{Name: "alfred-test-sat", FriendlyName: "Test", MAC: "020000000099",
				Address: "192.0.2.10:16053", Addresses: []string{"192.0.2.10:16053"}}
			if !reflect.DeepEqual(s, want) {
				t.Errorf("found %+v, want %+v", s, want)
			}
			return
		case <-ctx.Done():
			t.Fatal("the announced device wasn't found")
		}
	}
}

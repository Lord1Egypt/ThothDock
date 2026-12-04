package main

import (
	"context"
	"encoding/binary"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestNameserversKeepsIPv4IPv6AndScopedIPv6(t *testing.T) {
	path := filepath.Join(t.TempDir(), "resolv.conf")
	writeFile(t, path, "# Managed by ThothTerm from Android's active network.\n"+
		"nameserver fe80::1%wlan0\nnameserver 192.168.1.1\nnameserver 2001:db8::53\n"+
		"nameserver not-an-address\nsearch lan\n")
	want := []string{"fe80::1%wlan0", "192.168.1.1", "2001:db8::53"}
	if got := nameservers(path); !reflect.DeepEqual(got, want) {
		t.Fatalf("nameservers = %v, want %v", got, want)
	}
	if got := nameservers(filepath.Join(t.TempDir(), "missing")); got != nil {
		t.Fatalf("missing file: %v", got)
	}
}

// The daemon used to install its resolver only if the file already listed a
// nameserver at startup; started before Android's network was ready it
// queried [::1]:53 until restarted, while the guest resolved fine.
func TestResolverRecoversWhenNameserversAppearAfterStart(t *testing.T) {
	port := serveDNS(t, "127.0.0.1", true)
	setDNSPort(t, port)
	dir := t.TempDir()
	path := filepath.Join(dir, "resolv.conf")
	r := &net.Resolver{PreferGo: true, Dial: resolverDial(path)}

	if _, err := lookup(r); err == nil || strings.Contains(err.Error(), "[::1]:53") {
		t.Fatalf("missing file: err = %v, want no-nameserver error", err)
	}
	writeFile(t, path, "# Managed by ThothTerm from Android's active network.\n")
	if _, err := lookup(r); err == nil || !strings.Contains(err.Error(), "no nameservers") {
		t.Fatalf("empty file: err = %v", err)
	}
	// Android replaces the file atomically (rename over it).
	replaceFile(t, path, "nameserver 127.0.0.1\n")
	if addrs, err := lookup(r); err != nil || addrs[0] != "192.0.2.7" {
		t.Fatalf("after network came up: %v %v", addrs, err)
	}
	// Network lost, then back.
	replaceFile(t, path, "# no network\n")
	if _, err := lookup(r); err == nil {
		t.Fatal("lookup succeeded with no nameservers")
	}
	replaceFile(t, path, "nameserver 127.0.0.1\n")
	if _, err := lookup(r); err != nil {
		t.Fatalf("after reconnect: %v", err)
	}
}

func TestResolverFailsOverFromRefusingPrimary(t *testing.T) {
	port := serveDNS(t, "127.0.0.3", true)
	setDNSPort(t, port)
	path := filepath.Join(t.TempDir(), "resolv.conf")
	// 127.0.0.2 has no listener: the read gets "connection refused".
	writeFile(t, path, "nameserver 127.0.0.2\nnameserver 127.0.0.3\n")
	r := &net.Resolver{PreferGo: true, Dial: resolverDial(path)}
	for i := 0; i < 3; i++ {
		if _, err := lookup(r); err != nil {
			t.Fatalf("lookup %d: %v", i, err)
		}
	}
}

func TestResolverFailsOverFromSilentPrimaryAndRemembers(t *testing.T) {
	port := serveDNS(t, "127.0.0.5", true)
	serveDNSOn(t, "127.0.0.4", port, false)
	setDNSPort(t, port)
	path := filepath.Join(t.TempDir(), "resolv.conf")
	writeFile(t, path, "nameserver 127.0.0.4\nnameserver 127.0.0.5\n")
	r := &net.Resolver{PreferGo: true, Dial: resolverDial(path)}
	if _, err := lookup(r); err != nil {
		t.Fatalf("first lookup: %v", err)
	}
	start := time.Now()
	if _, err := lookup(r); err != nil {
		t.Fatalf("second lookup: %v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("second lookup took %v: the answering server was not remembered", d)
	}
}

func TestResolverUsesIPv6Nameserver(t *testing.T) {
	c, err := net.ListenPacket("udp", "[::1]:0")
	if err != nil {
		t.Skip("no IPv6 loopback:", err)
	}
	port := c.LocalAddr().(*net.UDPAddr).Port
	go answer(c, true)
	t.Cleanup(func() { c.Close() })
	setDNSPort(t, strconv.Itoa(port))
	path := filepath.Join(t.TempDir(), "resolv.conf")
	writeFile(t, path, "nameserver ::1\n")
	r := &net.Resolver{PreferGo: true, Dial: resolverDial(path)}
	if _, err := lookup(r); err != nil {
		t.Fatalf("IPv6-only: %v", err)
	}
	// Dual stack: an unusable scoped address first, then IPv6 loopback.
	writeFile(t, path, "nameserver fe80::1%thothdock-none0\nnameserver ::1\n")
	if _, err := lookup(r); err != nil {
		t.Fatalf("dual stack with unusable scoped address: %v", err)
	}
}

func lookup(r *net.Resolver) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return r.LookupHost(ctx, "registry.thothdock.test.")
}

func setDNSPort(t *testing.T, port string) {
	old := dnsPort
	dnsPort = port
	t.Cleanup(func() { dnsPort = old })
}

func serveDNS(t *testing.T, ip string, respond bool) string {
	return serveDNSOn(t, ip, "0", respond)
}

func serveDNSOn(t *testing.T, ip, port string, respond bool) string {
	c, err := net.ListenPacket("udp", net.JoinHostPort(ip, port))
	if err != nil {
		t.Skip("cannot listen on", ip, err)
	}
	t.Cleanup(func() { c.Close() })
	go answer(c, respond)
	return strconv.Itoa(c.LocalAddr().(*net.UDPAddr).Port)
}

// answer replies to A queries with 192.0.2.7 and to anything else with no
// records; a silent server reads and never answers.
func answer(c net.PacketConn, respond bool) {
	buf := make([]byte, 512)
	for {
		n, from, err := c.ReadFrom(buf)
		if err != nil {
			return
		}
		if !respond || n < 12 {
			continue
		}
		q := buf[:n]
		end := 12
		for end < n && q[end] != 0 {
			end += int(q[end]) + 1
		}
		end += 5 // root label, QTYPE, QCLASS
		if end > n {
			continue
		}
		resp := append([]byte(nil), q[:end]...)
		binary.BigEndian.PutUint16(resp[2:], 0x8180)
		binary.BigEndian.PutUint16(resp[6:], 0)
		binary.BigEndian.PutUint16(resp[8:], 0)
		binary.BigEndian.PutUint16(resp[10:], 0)
		if binary.BigEndian.Uint16(q[end-4:]) == 1 {
			binary.BigEndian.PutUint16(resp[6:], 1)
			resp = append(resp, 0xc0, 0x0c, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 192, 0, 2, 7)
		}
		c.WriteTo(resp, from)
	}
}

func writeFile(t *testing.T, path, text string) {
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func replaceFile(t *testing.T, path, text string) {
	tmp := path + ".tmp"
	writeFile(t, tmp, text)
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

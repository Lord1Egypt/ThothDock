package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Lord1Egypt/ThothDock/internal/image"
	"github.com/Lord1Egypt/ThothDock/internal/platform"
	"github.com/Lord1Egypt/ThothDock/internal/runtime"
)

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

// options shared by serve and doctor.
type options struct {
	root          string
	socket        string
	proot         string
	prootLoader   string
	prootLibDir   string
	link2symlink  string
	kernelRelease string
	resolvConf    string
	guestRoot     string
	allowBind     multiFlag
	allowPublish  bool
	devTCP        string
	debug         bool
	processCap    int
	limits        image.Limits
}

func (o *options) register(fs *flag.FlagSet) {
	def, _ := platform.DefaultRoot()
	fs.StringVar(&o.root, "root", def, "data root (env THOTHDOCK_ROOT)")
	fs.StringVar(&o.socket, "socket", "", "Unix socket path (default <root>/run/thothdock.sock); \"none\" only with --dev-tcp")
	fs.StringVar(&o.proot, "proot", os.Getenv("THOTHDOCK_PROOT"), "PRoot executable (env THOTHDOCK_PROOT; on Android the edition's libproot.so)")
	fs.StringVar(&o.prootLoader, "proot-loader", os.Getenv("PROOT_LOADER"), "PRoot loader (env PROOT_LOADER; on Android libproot_loader.so)")
	fs.StringVar(&o.prootLibDir, "proot-lib-dir", "", "directory with PRoot's shared libraries (libtalloc.so.2), prepended to LD_LIBRARY_PATH")
	fs.StringVar(&o.link2symlink, "link2symlink", "auto", "emulate hard links inside containers: auto (when the data root refuses hard links), on, off")
	fs.StringVar(&o.kernelRelease, "kernel-release", "", "kernel release reported inside containers (default: the real one)")
	fs.StringVar(&o.resolvConf, "resolv-conf", "/etc/resolv.conf", "resolver configuration for the daemon and containers")
	fs.StringVar(&o.guestRoot, "guest-root", "", "the guest's root file system; enables Flatpak sandboxes, whose paths resolve inside it (default: none)")
	fs.Var(&o.allowBind, "allow-bind", "host directory containers may bind-mount from (repeatable; default none)")
	fs.BoolVar(&o.allowPublish, "allow-publish-nonlocal", false, "let -p name a host address other than loopback (default: published ports are reachable from this device only)")
	fs.StringVar(&o.devTCP, "dev-tcp", "", "DEVELOPMENT ONLY: also listen on this loopback TCP address (127.0.0.1:PORT), unauthenticated")
	dl := image.DefaultLimits()
	fs.IntVar(&o.limits.MaxLayers, "max-layers", dl.MaxLayers, "refuse images with more layers than this (-1: no limit)")
	fs.Int64Var(&o.limits.MaxCompressedBytes, "max-compressed-bytes", dl.MaxCompressedBytes, "refuse images whose layers total more compressed bytes than this (-1: no limit)")
	fs.Int64Var(&o.limits.MaxLayerBytes, "max-layer-bytes", dl.MaxLayerBytes, "stop a layer that expands to more uncompressed bytes than this (-1: no limit)")
	fs.Int64Var(&o.limits.MaxExtractedBytes, "max-extracted-bytes", dl.MaxExtractedBytes, "stop an image that writes more than this many bytes when extracted (-1: no limit)")
	fs.Int64Var(&o.limits.MaxEntries, "max-entries", dl.MaxEntries, "stop an image with more tar entries than this (-1: no limit)")
	fs.Int64Var(&o.limits.MinFreeBytes, "min-free-bytes", dl.MinFreeBytes, "keep at least this much storage free while pulling (-1: do not check)")
	fs.IntVar(&o.processCap, "process-cap", -1, "reference limit for Android process pressure warnings (default 32, Android's own default, when running as an Android app; 0 turns the guard off)")
	fs.BoolVar(&o.debug, "debug", false, "log every request")
}

func (o *options) layout() (platform.Layout, error) {
	if o.root == "" {
		return platform.Layout{}, errors.New("no data root: pass --root or set THOTHDOCK_ROOT")
	}
	abs, err := filepath.Abs(o.root)
	if err != nil {
		return platform.Layout{}, err
	}
	return platform.Layout{Root: abs}, nil
}

func (o *options) socketPath(l platform.Layout) string {
	if o.socket != "" {
		return o.socket
	}
	return l.Socket()
}

func findPRoot(path string) (string, error) {
	if path == "" {
		p, err := exec.LookPath("proot")
		if err != nil {
			return "", errors.New("no PRoot: pass --proot or set THOTHDOCK_PROOT (on Android: the Garden edition's libproot.so)")
		}
		path = p
	}
	return filepath.Abs(path)
}

// hardlinksWork tests whether the data root's filesystem lets this process
// create hard links (Android's SELinux policy forbids it for app data).
func hardlinksWork(dir string) bool {
	f, err := os.CreateTemp(dir, "linktest-")
	if err != nil {
		return false
	}
	f.Close()
	defer os.Remove(f.Name())
	if err := os.Link(f.Name(), f.Name()+".l"); err != nil {
		return false
	}
	os.Remove(f.Name() + ".l")
	return true
}

func (o *options) runtimeConfig(l platform.Layout) (runtime.PRootConfig, error) {
	p, err := findPRoot(o.proot)
	if err != nil {
		return runtime.PRootConfig{}, err
	}
	cfg := runtime.PRootConfig{Path: p, Loader: o.prootLoader, LibDir: o.prootLibDir,
		TmpDir: filepath.Join(l.Tmp(), "proot"), KernelRelease: o.kernelRelease}
	switch o.link2symlink {
	case "on":
		cfg.LinkToSymlink = true
	case "off":
	case "auto":
		cfg.LinkToSymlink = !hardlinksWork(l.Tmp())
	default:
		return cfg, fmt.Errorf("--link2symlink must be auto, on or off")
	}
	return cfg, nil
}

// prootVersion asks proot for its version. "--version" prints an ASCII-art
// banner whose last art line ends with the version: "5.1.0" upstream, a
// git description such as "trixie-v0.2.0-71-g54a965fc" in Garden builds.
func prootVersion(rt *runtime.PRootRuntime) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, rt.Config().Path, "--version")
	cmd.Env = rt.Env(runtime.Spec{})
	out, _ := cmd.CombinedOutput()
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "|__|") {
			if f := strings.Fields(line); len(f) > 0 {
				return "PRoot " + f[len(f)-1]
			}
		}
	}
	return "unknown"
}

// nameservers reads "nameserver" lines. Scoped IPv6 addresses
// (fe80::1%wlan0), which Android reports for link-local routers, are kept.
func nameservers(path string) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 || fields[0] != "nameserver" {
			continue
		}
		if a, err := netip.ParseAddr(fields[1]); err == nil {
			out = append(out, a.String())
		}
	}
	return out
}

// useResolver points Go's resolver at path's nameservers when the system
// has no /etc/resolv.conf (Android), so the daemon can reach registries.
// It is installed even while path lists no nameservers: Android writes the
// file when a network comes up, and without this resolver Go would query
// [::1]:53 for the rest of the daemon's life.
func useResolver(path string) {
	if _, err := os.Stat("/etc/resolv.conf"); err == nil && path == "/etc/resolv.conf" {
		return
	}
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: resolverDial(path)}
}

// dnsPort is a variable so tests can serve DNS without privileges.
var dnsPort = "53"

// resolverDial reads path on every dial (Android rewrites it when the
// network changes) and starts at the nameserver that last answered. A
// failed or timed-out read moves on to the next one, so the retry Go makes
// after a timeout reaches a different server.
func resolverDial(path string) func(context.Context, string, string) (net.Conn, error) {
	var preferred atomic.Uint32
	return func(ctx context.Context, network, _ string) (net.Conn, error) {
		servers := nameservers(path)
		if len(servers) == 0 {
			return nil, errors.New("no nameservers in " + path)
		}
		start := int(preferred.Load())
		var lastErr error
		for i := range servers {
			idx := (start + i) % len(servers)
			var d net.Dialer
			c, err := d.DialContext(ctx, network, net.JoinHostPort(servers[idx], dnsPort))
			if err != nil {
				lastErr = err
				continue
			}
			nc := &nameserverConn{Conn: c, failed: func() {
				preferred.CompareAndSwap(uint32(start), uint32(idx+1))
			}, answered: func() { preferred.Store(uint32(idx)) }}
			// Go's resolver frames queries for UDP only on a net.PacketConn.
			if pc, ok := c.(net.PacketConn); ok {
				return &nameserverPacketConn{nc, pc}, nil
			}
			return nc, nil
		}
		return nil, lastErr
	}
}

// nameserverConn reports whether its nameserver answered. Go's resolver
// uses one connection from one goroutine.
type nameserverConn struct {
	net.Conn
	failed, answered func()
	ok               bool
}

func (c *nameserverConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 && !c.ok {
		c.ok = true
		c.answered()
	} else if err != nil && !c.ok {
		c.failed()
	}
	return n, err
}

type nameserverPacketConn struct {
	*nameserverConn
	pc net.PacketConn
}

func (c *nameserverPacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	n, err := c.Read(b)
	return n, c.RemoteAddr(), err
}

func (c *nameserverPacketConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	return c.pc.WriteTo(b, addr)
}

// lockRoot takes the data root's exclusive lock, so two daemons (or a
// daemon and gc) never share a store.
func lockRoot(l platform.Layout) (*os.File, error) {
	if err := os.MkdirAll(l.Run(), 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(l.Run(), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(l.LockFile(), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another thothdock process holds %s", l.LockFile())
	}
	return f, nil
}

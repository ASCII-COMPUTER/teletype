// Package lan finds other members of this node's network on the local network.
//
// Every node in a network multicasts a small beacon to 239.255.73.41:7342 on each
// LAN interface: a tag derived from the network ID, its node ID and its peer port.
// Members that hear it learn a fresh address for the sender without waiting for a
// profile to replicate, so nodes on the same LAN connect directly even when their
// advertised addresses are stale or they'd otherwise go through the relay.
//
// Beacons aren't authenticated. They don't need to be: a beacon only suggests an
// address, and the peer connection there is TLS pinned to the claimed node's key. The
// tag keeps the network ID itself off the wire, though anyone who knows the ID can
// compute it.
package lan

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/ascii-computer/teletype/apps/runtime/internal/identity"
)

// Group is the multicast group and default port beacons are sent to.
var Group = netip.MustParseAddrPort("239.255.73.41:7342")

const (
	magic      = "TTLAN1"
	tagLen     = 8
	nodeIDLen  = len(identity.NodeID{})
	beaconLen  = len(magic) + tagLen + nodeIDLen + 2
	interval   = 30 * time.Second
	replyEvery = 5 * time.Second // at most one early beacon per this interval
	// strangerAfter is how long a node can go unheard before hearing it again
	// triggers an early beacon in reply, so a node that just came up learns about
	// its neighbours in seconds rather than on their next periodic beacon.
	strangerAfter = 2 * interval
)

// Tag is the network tag carried in beacons.
func Tag(networkID string) [tagLen]byte {
	sum := sha256.Sum256([]byte("teletype-lan-v1\x00" + networkID))
	var t [tagLen]byte
	copy(t[:], sum[:])
	return t
}

// Beacon is one announcement.
type Beacon struct {
	Tag  [tagLen]byte
	Node identity.NodeID
	Port uint16
}

// Marshal encodes the beacon.
func (b Beacon) Marshal() []byte {
	out := make([]byte, 0, beaconLen)
	out = append(out, magic...)
	out = append(out, b.Tag[:]...)
	out = append(out, b.Node[:]...)
	return binary.BigEndian.AppendUint16(out, b.Port)
}

var errNotBeacon = errors.New("not a teletype beacon")

// ParseBeacon decodes a beacon.
func ParseBeacon(p []byte) (Beacon, error) {
	var b Beacon
	if len(p) != beaconLen || !bytes.HasPrefix(p, []byte(magic)) {
		return b, errNotBeacon
	}
	p = p[len(magic):]
	copy(b.Tag[:], p[:tagLen])
	p = p[tagLen:]
	copy(b.Node[:], p[:nodeIDLen])
	b.Port = binary.BigEndian.Uint16(p[nodeIDLen:])
	if b.Port == 0 {
		return b, errNotBeacon
	}
	return b, nil
}

// Config configures discovery.
type Config struct {
	Self identity.NodeID
	// NetworkID returns the current network ("" when not in one; nothing is sent).
	NetworkID func() string
	// PeerPort is the port of this node's peer listener.
	PeerPort uint16
	// OnSighting is called for each beacon from another node in the same network,
	// with the address its peer listener should be reachable at.
	OnSighting func(node identity.NodeID, addr string)
	// Group overrides the multicast group and port (tests).
	Group netip.AddrPort
	Log   *slog.Logger
}

// Discovery sends and receives beacons.
type Discovery struct {
	cfg Config

	mu        sync.Mutex
	lastHeard map[identity.NodeID]time.Time
	lastSent  time.Time
	replying  bool // an early beacon is scheduled
	kick      chan struct{}
}

// New creates a Discovery. Call Run to start it.
func New(cfg Config) *Discovery {
	if !cfg.Group.IsValid() {
		cfg.Group = Group
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	return &Discovery{cfg: cfg, lastHeard: map[identity.NodeID]time.Time{}, kick: make(chan struct{}, 1)}
}

// Announce sends a beacon soon, e.g. after joining a network.
func (d *Discovery) Announce() {
	select {
	case d.kick <- struct{}{}:
	default:
	}
}

// Run listens on every multicast-capable interface and beacons until ctx is done.
// Interfaces are rescanned periodically, so a laptop that changes networks keeps
// working.
func (d *Discovery) Run(ctx context.Context) {
	listeners := map[string]*net.UDPConn{} // by interface name
	defer func() {
		for _, c := range listeners {
			c.Close()
		}
	}()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		ifaces := lanInterfaces()
		d.refreshListeners(ctx, listeners, ifaces)
		d.send(ifaces)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-d.kick:
		}
	}
}

// refreshListeners joins the group on new interfaces and drops vanished ones.
func (d *Discovery) refreshListeners(ctx context.Context, listeners map[string]*net.UDPConn, ifaces []lanInterface) {
	present := map[string]bool{}
	for _, ifc := range ifaces {
		present[ifc.Name] = true
		if listeners[ifc.Name] != nil {
			continue
		}
		c, err := net.ListenMulticastUDP("udp4", ifc.Interface, net.UDPAddrFromAddrPort(d.cfg.Group))
		if err != nil {
			d.cfg.Log.Debug("lan discovery: join group", "iface", ifc.Name, "err", err)
			continue
		}
		listeners[ifc.Name] = c
		go d.receive(ctx, c)
	}
	for name, c := range listeners {
		if !present[name] {
			c.Close()
			delete(listeners, name)
		}
	}
}

func (d *Discovery) receive(ctx context.Context, c *net.UDPConn) {
	buf := make([]byte, 512)
	for {
		n, src, err := c.ReadFromUDPAddrPort(buf)
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, net.ErrClosed) {
				d.cfg.Log.Debug("lan discovery: read", "err", err)
			}
			return
		}
		d.handle(buf[:n], src.Addr().Unmap())
	}
}

// handle processes one packet from src.
func (d *Discovery) handle(p []byte, src netip.Addr) {
	b, err := ParseBeacon(p)
	if err != nil || b.Node == d.cfg.Self || !src.Is4() {
		return
	}
	id := d.cfg.NetworkID()
	if id == "" || b.Tag != Tag(id) {
		return
	}
	now := time.Now()
	d.mu.Lock()
	stranger := now.Sub(d.lastHeard[b.Node]) > strangerAfter
	d.lastHeard[b.Node] = now
	if stranger && !d.replying {
		// Reply with an early beacon, but no more often than replyEvery: if one went
		// out recently, send the reply once the interval has passed rather than
		// dropping it, or the stranger waits for the next periodic beacon.
		d.replying = true
		wait := max(0, replyEvery-now.Sub(d.lastSent))
		time.AfterFunc(wait, func() {
			d.mu.Lock()
			d.replying = false
			d.mu.Unlock()
			d.Announce()
		})
	}
	d.mu.Unlock()
	if d.cfg.OnSighting != nil {
		d.cfg.OnSighting(b.Node, netip.AddrPortFrom(src, b.Port).String())
	}
}

// send multicasts a beacon out of every LAN interface.
func (d *Discovery) send(ifaces []lanInterface) {
	id := d.cfg.NetworkID()
	if id == "" || d.cfg.PeerPort == 0 {
		return
	}
	msg := Beacon{Tag: Tag(id), Node: d.cfg.Self, Port: d.cfg.PeerPort}.Marshal()
	dst := net.UDPAddrFromAddrPort(d.cfg.Group)
	for _, ifc := range ifaces {
		// Binding to the interface's address makes the kernel send the multicast out
		// of that interface.
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ifc.Addr.AsSlice()})
		if err != nil {
			continue
		}
		if _, err := c.WriteToUDP(msg, dst); err != nil {
			d.cfg.Log.Debug("lan discovery: send", "iface", ifc.Name, "err", err)
		}
		c.Close()
	}
	d.mu.Lock()
	d.lastSent = time.Now()
	d.mu.Unlock()
}

type lanInterface struct {
	*net.Interface
	Addr netip.Addr
}

// lanInterfaces lists up, multicast-capable, non-loopback interfaces with an IPv4
// address, paired with that address.
func lanInterfaces() []lanInterface {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []lanInterface
	for i := range ifs {
		ifc := &ifs[i]
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagMulticast == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			pfx, err := netip.ParsePrefix(a.String())
			if err != nil {
				continue
			}
			if ip := pfx.Addr(); ip.Is4() && !ip.IsLinkLocalUnicast() {
				out = append(out, lanInterface{Interface: ifc, Addr: ip})
				break
			}
		}
	}
	return out
}

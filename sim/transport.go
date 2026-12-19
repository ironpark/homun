package sim

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"sync"
	"time"
)

const (
	defaultMaxRecvBuffer    = 4 << 20 // 4 MiB per connection
	defaultEphemeralPortMin = 10000
	ephemeralPortCount      = 65536 - defaultEphemeralPortMin // 55536 ports [10000..65535]
	defaultMaxRetransmits   = 16
)

// Sentinel errors returned by simulated transport connections and listeners.
var (
	// ErrConnReset indicates the peer or fault injector reset the connection (TCP RST).
	ErrConnReset = errors.New("sim: connection reset by peer")
	// ErrConnRefused indicates no listener is bound on the destination (node, port).
	ErrConnRefused = errors.New("sim: connection refused")
	// ErrNodeCrashed indicates the local node crashed while the handle was open.
	ErrNodeCrashed = errors.New("sim: local node crashed")
	// ErrPortInUse indicates a listener is already bound on (node, port) or ephemeral ports are exhausted.
	ErrPortInUse = errors.New("sim: address already in use")
)

// SegmentKind identifies the simulated TCP frame type carried on Network[Segment].
type SegmentKind uint8

const (
	SegSYN SegmentKind = iota + 1
	SegSYNACK
	SegData
	SegACK
	SegFIN
	SegRST
)

// String returns the uppercase wire label shown in Network traces and homun ui.
func (k SegmentKind) String() string {
	switch k {
	case SegSYN:
		return "SYN"
	case SegSYNACK:
		return "SYNACK"
	case SegData:
		return "DATA"
	case SegACK:
		return "ACK"
	case SegFIN:
		return "FIN"
	case SegRST:
		return "RST"
	default:
		return fmt.Sprintf("SEG(%d)", uint8(k))
	}
}

// Segment is a single simulated TCP frame routed over Network[Segment].
// Every Segment carries a human-readable String() summary so homun ui DST Sequence
// views display SYN/SYNACK/DATA/ACK/FIN/RST arcs directly.
type Segment struct {
	Kind       SegmentKind
	ConnID     uint64 // Canonical connection ID assigned by the dialer node.
	Dialer     NodeID
	DialerPort uint16
	Server     NodeID
	ServerPort uint16
	FromClient bool   // true when emitted by the dialing side; false when emitted by the server side.
	Seq        uint64 // Stream byte offset (for SegData and SegFIN).
	AckSeq     uint64 // Cumulative contiguous byte offset acknowledged (for SegACK).
	AckFIN     bool   // true when SegACK also acknowledges peer's SegFIN.
	Data       []byte // Payload bytes for SegData (cloned on Network boundaries).
}

// String formats a compact summary for sim.Network trace logs and homun ui.
func (s Segment) String() string {
	srcPort, dstPort := s.ServerPort, s.DialerPort
	if s.FromClient {
		srcPort, dstPort = s.DialerPort, s.ServerPort
	}
	switch s.Kind {
	case SegSYN, SegSYNACK, SegRST:
		return fmt.Sprintf("%s #%d :%d->:%d", s.Kind, s.ConnID, srcPort, dstPort)
	case SegData:
		return fmt.Sprintf("DATA #%d :%d->:%d seq=%d len=%d", s.ConnID, srcPort, dstPort, s.Seq, len(s.Data))
	case SegFIN:
		return fmt.Sprintf("FIN #%d :%d->:%d seq=%d", s.ConnID, srcPort, dstPort, s.Seq)
	case SegACK:
		if s.AckFIN {
			return fmt.Sprintf("ACK #%d :%d->:%d ack=%d+FIN", s.ConnID, srcPort, dstPort, s.AckSeq)
		}
		return fmt.Sprintf("ACK #%d :%d->:%d ack=%d", s.ConnID, srcPort, dstPort, s.AckSeq)
	default:
		return fmt.Sprintf("%s #%d", s.Kind, s.ConnID)
	}
}

func cloneSegment(s Segment) Segment {
	if len(s.Data) > 0 {
		cp := make([]byte, len(s.Data))
		copy(cp, s.Data)
		s.Data = cp
	}
	return s
}

// Addr implements net.Addr for a simulated node endpoint ("<node>:<port>").
type Addr struct {
	Node NodeID
	Port uint16
}

// Network returns "sim-tcp".
func (a Addr) Network() string { return "sim-tcp" }

// String formats Addr as "<node>:<port>".
func (a Addr) String() string {
	return net.JoinHostPort(string(a.Node), strconv.Itoa(int(a.Port)))
}

// ConnInfo summarizes an active Transport connection for inspection and fault injection.
type ConnInfo struct {
	ID         uint64
	Local      Addr
	Remote     Addr
	FromClient bool
	Closed     bool
}

// TransportConfig configures a deterministic simulated TCP Transport backed by Network[Segment].
type TransportConfig struct {
	// Nodes lists the participating cluster node IDs (required, non-empty).
	Nodes []NodeID

	// MaxSegmentSize optionally splits Conn.Write payloads into frames of at most
	// MaxSegmentSize bytes (0 = unchunked, one SegData per Write). Setting a small value
	// (e.g., 16-256) exercises partial-read and stream framing logic deterministically.
	MaxSegmentSize int

	// MaxRecvBuffer caps the receive window [readSeq, readSeq + MaxRecvBuffer) per connection
	// (default 4 MiB). Bytes beyond the receive window are dropped; when RetransmitInterval == 0,
	// ensure callers do not send unbounded bursts exceeding MaxRecvBuffer without reading.
	MaxRecvBuffer int

	// RetransmitInterval optionally enables deterministic ACK + timer retransmission for
	// dropped SYN/DATA/FIN segments when > 0. Default 0 disables background retransmit
	// timers (zero background goroutines; dropped packets stall until deadline or reset).
	RetransmitInterval time.Duration

	// MaxRetransmits caps per-segment retransmissions when RetransmitInterval > 0 (default 16).
	// Exhausting MaxRetransmits on an open connection fails the connection with os.ErrDeadlineExceeded.
	MaxRetransmits int

	// MaxPending caps queued in-flight segments on the underlying Network (default 4096).
	MaxPending int

	// MaxTraceEvents caps retained trace events on the underlying Network (default 512).
	MaxTraceEvents int

	// OnCrash is optionally called by Network.Crash(id) AFTER Transport tears down id's
	// local listeners/connections (unblocking blocked Accept/Read/Write calls so server
	// goroutines can exit and join cleanly inside OnCrash). Note that http.Server.Close()
	// does not wait for active handler goroutines; track and join handlers before running
	// sim.Disk.PowerLoss on the crashed node's disk.
	OnCrash func(id NodeID)

	// OnRestart is optionally called by Network.Restart(id) AFTER Transport refreshes id's
	// network endpoint incarnation so id can re-Listen and reboot.
	OnRestart func(id NodeID)
}

type connSideKey struct {
	connID     uint64
	fromClient bool
}

type transportNode struct {
	id        NodeID
	idx       int
	ep        *Endpoint[Segment]
	nextPort  uint16
	nextDial  uint64
	crashed   bool
	listeners map[uint16]*Listener
	conns     map[connSideKey]*Conn
	seenSYNs  map[uint64]struct{} // accepted ConnIDs since last boot; prevents zombie dup SYN resurrection
	retransWG sync.WaitGroup
}

// Transport provides deterministic, net.Listener / net.Conn compatible TCP-like stream
// communication layered directly over a sim.Network[Segment] inside a testing/synctest bubble.
//
// Real Go net/http servers, http.Clients (via Dialer), and custom TCP protocols run unmodified
// against Transport while benefiting from Network's quiescent sealing, asymmetric cuts/delays,
// packet drops/reordering/duplication, node crash/restart, sim.Actions, and homun ui traces.
type Transport struct {
	net                *Network[Segment]
	maxSegmentSize     int
	maxRecvBuffer      int
	retransmitInterval time.Duration
	maxRetransmits     int

	// nodes and order are populated once in NewTransport and never mutated afterwards.
	nodes map[NodeID]*transportNode
	order []NodeID

	mu     sync.Mutex
	closed bool
}

// NewTransport constructs a deterministic Transport inside an active testing/synctest bubble.
// Panics if called outside a synctest bubble or if cfg is invalid.
func NewTransport(cfg TransportConfig) *Transport {
	if len(cfg.Nodes) == 0 {
		panic("sim.NewTransport: Nodes must be non-empty")
	}
	if cfg.MaxSegmentSize < 0 {
		panic("sim.NewTransport: MaxSegmentSize must not be negative")
	}
	if cfg.MaxRecvBuffer < 0 {
		panic("sim.NewTransport: MaxRecvBuffer must not be negative")
	}
	if cfg.RetransmitInterval < 0 {
		panic("sim.NewTransport: RetransmitInterval must not be negative")
	}
	if cfg.MaxRetransmits < 0 {
		panic("sim.NewTransport: MaxRetransmits must not be negative")
	}

	nodes := canonicalNodes("sim.NewTransport: Nodes", cfg.Nodes)
	maxRecv := cfg.MaxRecvBuffer
	if maxRecv == 0 {
		maxRecv = defaultMaxRecvBuffer
	}
	maxRetrans := cfg.MaxRetransmits
	if maxRetrans == 0 {
		maxRetrans = defaultMaxRetransmits
	}

	tr := &Transport{
		maxSegmentSize:     cfg.MaxSegmentSize,
		maxRecvBuffer:      maxRecv,
		retransmitInterval: cfg.RetransmitInterval,
		maxRetransmits:     maxRetrans,
		nodes:              make(map[NodeID]*transportNode, len(nodes)),
		order:              nodes,
	}

	netCfg := Config[Segment]{
		Nodes:          nodes,
		Clone:          cloneSegment,
		MaxPending:     cfg.MaxPending,
		MaxTraceEvents: cfg.MaxTraceEvents,
		Deliver:        tr.deliverSegment,
		OnCrash: func(id NodeID) {
			tr.handleNodeCrash(id)
			if cfg.OnCrash != nil {
				cfg.OnCrash(id)
			}
		},
		OnRestart: func(id NodeID) {
			tr.handleNodeRestart(id)
			if cfg.OnRestart != nil {
				cfg.OnRestart(id)
			}
		},
	}
	tr.net = New[Segment](netCfg)

	for i, id := range nodes {
		tr.nodes[id] = &transportNode{
			id:        id,
			idx:       i,
			ep:        tr.net.Endpoint(id),
			nextPort:  defaultEphemeralPortMin,
			listeners: make(map[uint16]*Listener),
			conns:     make(map[connSideKey]*Conn),
			seenSYNs:  make(map[uint64]struct{}),
		}
	}
	return tr
}

// Network returns the underlying Network[Segment] for fault injection, sim.Actions,
// DeliverDue/Advance stepping, Stats, and AttachTrace.
func (tr *Transport) Network() *Network[Segment] {
	return tr.net
}

// mustNode validates id against the immutable tr.nodes map without holding tr.mu so a
// panic can never leak tr.mu and deadlock defer tr.Close().
func (tr *Transport) mustNode(op string, id NodeID) *transportNode {
	tn, ok := tr.nodes[id]
	if !ok {
		panic(fmt.Sprintf("sim.Transport.%s: unknown NodeID %q", op, id))
	}
	return tn
}

func (tr *Transport) allocPortLocked(tn *transportNode) (uint16, bool) {
	for range ephemeralPortCount {
		p := tn.nextPort
		if tn.nextPort == 65535 {
			tn.nextPort = defaultEphemeralPortMin
		} else {
			tn.nextPort++
		}
		if _, used := tn.listeners[p]; !used {
			return p, true
		}
	}
	return 0, false
}

// Listen binds a simulated TCP listener on (node, port). If port == 0, an ephemeral port
// in [10000, 65535] is allocated deterministically.
func (tr *Transport) Listen(node NodeID, port uint16) (*Listener, error) {
	tn := tr.mustNode("Listen", node)

	tr.mu.Lock()
	defer tr.mu.Unlock()

	if tr.closed {
		return nil, &net.OpError{Op: "listen", Net: "sim-tcp", Addr: Addr{Node: node, Port: port}, Err: net.ErrClosed}
	}
	if tn.crashed {
		return nil, &net.OpError{Op: "listen", Net: "sim-tcp", Addr: Addr{Node: node, Port: port}, Err: ErrNodeCrashed}
	}
	if port == 0 {
		allocated, ok := tr.allocPortLocked(tn)
		if !ok {
			return nil, &net.OpError{Op: "listen", Net: "sim-tcp", Addr: Addr{Node: node, Port: 0}, Err: ErrPortInUse}
		}
		port = allocated
	} else if _, exists := tn.listeners[port]; exists {
		return nil, &net.OpError{Op: "listen", Net: "sim-tcp", Addr: Addr{Node: node, Port: port}, Err: ErrPortInUse}
	}

	ln := &Listener{
		tr:         tr,
		node:       node,
		addr:       Addr{Node: node, Port: port},
		acceptWake: make(chan struct{}),
	}
	tn.listeners[port] = ln
	return ln, nil
}

// Dial initiates a simulated TCP handshake from node `from` to `(to, port)` without a context deadline.
func (tr *Transport) Dial(from, to NodeID, port uint16) (*Conn, error) {
	return tr.DialContext(context.Background(), from, to, port)
}

// DialContext initiates a simulated TCP handshake from node `from` to `(to, port)` honoring ctx.
// Because delivery is pull/step-driven via Network.DeliverDue / Advance, DialContext typically
// runs on a client/worker goroutine inside the synctest bubble while the driver steps Network.
func (tr *Transport) DialContext(ctx context.Context, from, to NodeID, port uint16) (*Conn, error) {
	src := tr.mustNode("DialContext", from)
	_ = tr.mustNode("DialContext", to)
	return tr.dialNodes(ctx, src, to, port)
}

func (tr *Transport) dialNodes(ctx context.Context, src *transportNode, to NodeID, port uint16) (*Conn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, &net.OpError{Op: "dial", Net: "sim-tcp", Addr: Addr{Node: to, Port: port}, Err: err}
	}

	tr.mu.Lock()
	if tr.closed {
		tr.mu.Unlock()
		return nil, &net.OpError{Op: "dial", Net: "sim-tcp", Addr: Addr{Node: to, Port: port}, Err: net.ErrClosed}
	}
	if src.crashed {
		tr.mu.Unlock()
		return nil, &net.OpError{Op: "dial", Net: "sim-tcp", Addr: Addr{Node: to, Port: port}, Err: ErrNodeCrashed}
	}

	localPort, ok := tr.allocPortLocked(src)
	if !ok {
		tr.mu.Unlock()
		return nil, &net.OpError{Op: "dial", Net: "sim-tcp", Addr: Addr{Node: to, Port: port}, Err: ErrPortInUse}
	}
	src.nextDial++
	// Encode (nodeIdx, nextDial) canonically into a unique deterministic ConnID.
	connID := (uint64(src.idx+1) << 40) | src.nextDial
	ep := src.ep

	c := newConn(tr, src, ep, connID, true, Addr{Node: src.id, Port: localPort}, Addr{Node: to, Port: port}, false)
	src.conns[connSideKey{connID: connID, fromClient: true}] = c

	synSeg := Segment{
		Kind:       SegSYN,
		ConnID:     connID,
		Dialer:     src.id,
		DialerPort: localPort,
		Server:     to,
		ServerPort: port,
		FromClient: true,
	}
	c.queueRetransmit(synSeg)
	tr.mu.Unlock()

	ep.Send(to, synSeg)

	select {
	case <-c.synDone:
		c.mu.Lock()
		err := c.synErr
		c.mu.Unlock()
		if err != nil {
			tr.removeConn(src.id, connSideKey{connID: connID, fromClient: true}, c)
			return nil, &net.OpError{
				Op:     "dial",
				Net:    "sim-tcp",
				Source: c.localAddr,
				Addr:   c.remoteAddr,
				Err:    err,
			}
		}
		return c, nil
	case <-ctx.Done():
		// If SYNACK raced with ctx cancellation and already established the connection,
		// emit SegRST so the server does not keep an orphaned accepted connection.
		c.mu.Lock()
		wasEst := c.established
		c.mu.Unlock()
		if wasEst {
			c.injectReset(true)
		}
		c.forceAbort(ctx.Err())
		return nil, &net.OpError{
			Op:     "dial",
			Net:    "sim-tcp",
			Source: c.localAddr,
			Addr:   c.remoteAddr,
			Err:    ctx.Err(),
		}
	}
}

// NodeTransport is a per-node handle to a simulated Transport, implementing stdlib-shaped
// Listen and DialContext semantics for NodeEnv and `homun test -inject=net` shims.
type NodeTransport struct {
	tr *Transport
	id NodeID
}

// Node returns a NodeTransport handle bound to node id. Panics if id is not in tr's node set.
func (tr *Transport) Node(id NodeID) *NodeTransport {
	_ = tr.mustNode("Node", id)
	return &NodeTransport{tr: tr, id: id}
}

// ID returns the local NodeID bound to this NodeTransport handle.
func (nt *NodeTransport) ID() NodeID {
	return nt.id
}

// Transport returns the underlying cluster Transport.
func (nt *NodeTransport) Transport() *Transport {
	return nt.tr
}

func isSimTCPNetwork(network string) bool {
	return network == "tcp" || network == "tcp4" || network == "tcp6"
}

func isSimLocalHost(host string) bool {
	switch host {
	case "", "0.0.0.0", "::", "localhost", "127.0.0.1", "::1":
		return true
	default:
		return false
	}
}

// Listen binds a simulated TCP listener on nt's node using stdlib net.Listen address rules.
//
// Only "tcp", "tcp4", and "tcp6" networks are supported; other networks return a *net.OpError
// wrapping net.UnknownNetworkError. Empty address defaults to ":0". The host component must
// be empty, a loopback/wildcard address ("0.0.0.0", "::", "localhost", "127.0.0.1", "::1"),
// or string(nt.ID()); cross-node hosts are rejected with *net.OpError.
func (nt *NodeTransport) Listen(network, address string) (net.Listener, error) {
	if nt == nil || nt.tr == nil {
		panic("sim.NodeTransport.Listen: nil transport")
	}
	if !isSimTCPNetwork(network) {
		return nil, &net.OpError{Op: "listen", Net: network, Err: net.UnknownNetworkError(network)}
	}
	if address == "" {
		address = ":0"
	}
	host, portStr, err := net.SplitHostPort(address)
	if err != nil {
		return nil, &net.OpError{Op: "listen", Net: network, Err: err}
	}
	if !isSimLocalHost(host) && host != string(nt.id) {
		return nil, &net.OpError{
			Op:  "listen",
			Net: network,
			Err: fmt.Errorf("sim: cannot listen on host %q from node %q", host, nt.id),
		}
	}
	portNum := 0
	if portStr != "" {
		portNum, err = strconv.Atoi(portStr)
		if err != nil || portNum < 0 || portNum > 65535 {
			return nil, &net.OpError{Op: "listen", Net: network, Err: fmt.Errorf("sim: invalid port %q", portStr)}
		}
	}
	ln, err := nt.tr.Listen(nt.id, uint16(portNum))
	if err != nil {
		return nil, err
	}
	return ln, nil
}

// DialContext dials a simulated TCP connection from nt's node using stdlib net.Dialer address
// rules. Only "tcp", "tcp4", and "tcp6" networks are supported. Empty or loopback hosts
// ("", "0.0.0.0", "::", "localhost", "127.0.0.1", "::1") dial nt.ID(); any other host is
// resolved as NodeID(host). Unknown target nodes return *net.OpError rather than panicking.
func (nt *NodeTransport) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if nt == nil || nt.tr == nil {
		panic("sim.NodeTransport.DialContext: nil transport")
	}
	if !isSimTCPNetwork(network) {
		return nil, &net.OpError{Op: "dial", Net: network, Err: net.UnknownNetworkError(network)}
	}
	host, portStr, err := net.SplitHostPort(address)
	if err != nil {
		return nil, &net.OpError{Op: "dial", Net: network, Err: err}
	}
	portNum, err := strconv.Atoi(portStr)
	if err != nil || portNum <= 0 || portNum > 65535 {
		return nil, &net.OpError{Op: "dial", Net: network, Err: fmt.Errorf("sim: invalid port %q", portStr)}
	}
	target := NodeID(host)
	if isSimLocalHost(host) {
		target = nt.id
	}
	if _, ok := nt.tr.nodes[target]; !ok {
		return nil, &net.OpError{
			Op:   "dial",
			Net:  network,
			Addr: Addr{Node: target, Port: uint16(portNum)},
			Err:  fmt.Errorf("sim: unknown host %q", host),
		}
	}
	src := nt.tr.nodes[nt.id]
	c, err := nt.tr.dialNodes(ctx, src, target, uint16(portNum))
	if err != nil {
		return nil, err
	}
	return c, nil
}

// Dialer returns a drop-in net.Dialer / http.Transport.DialContext function bound to node `from`.
// The target addr must be in "<node>:<port>" format (for example, "api:80"). Unknown target
// hosts return a *net.OpError rather than panicking so net/http clients handle bad hosts cleanly.
func (tr *Transport) Dialer(from NodeID) func(ctx context.Context, network, addr string) (net.Conn, error) {
	src := tr.mustNode("Dialer", from)

	return func(ctx context.Context, _ string, addr string) (net.Conn, error) {
		host, portStr, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, &net.OpError{Op: "dial", Net: "sim-tcp", Err: err}
		}
		portNum, err := strconv.Atoi(portStr)
		if err != nil || portNum <= 0 || portNum > 65535 {
			return nil, &net.OpError{Op: "dial", Net: "sim-tcp", Err: fmt.Errorf("sim: invalid port %q", portStr)}
		}
		target := NodeID(host)
		if _, ok := tr.nodes[target]; !ok {
			return nil, &net.OpError{
				Op:   "dial",
				Net:  "sim-tcp",
				Addr: Addr{Node: target, Port: uint16(portNum)},
				Err:  fmt.Errorf("sim: unknown host %q", host),
			}
		}
		return tr.dialNodes(ctx, src, target, uint16(portNum))
	}
}

// ResetConn injects TCP RST on all open local endpoints of connID (both client and server sides,
// unblocking blocked Read/Write/Dial immediately with ErrConnReset and emitting SegRST).
// Returns true if at least one connection endpoint matched connID.
func (tr *Transport) ResetConn(connID uint64) bool {
	tr.mu.Lock()
	var targets []*Conn
	for _, id := range tr.order {
		tn := tr.nodes[id]
		for _, fromClient := range []bool{true, false} {
			if c, ok := tn.conns[connSideKey{connID: connID, fromClient: fromClient}]; ok {
				targets = append(targets, c)
			}
		}
	}
	tr.mu.Unlock()

	if len(targets) == 0 {
		return false
	}
	for _, c := range targets {
		c.injectReset(true)
	}
	return true
}

// ResetNodeConns injects TCP RST on every active connection owned by node (in deterministic
// ConnID order), emitting SegRST through Network[Segment] to remote peers.
// Returns the number of connections reset.
func (tr *Transport) ResetNodeConns(node NodeID) int {
	tn := tr.mustNode("ResetNodeConns", node)

	tr.mu.Lock()
	targets := make([]*Conn, 0, len(tn.conns))
	for _, c := range tn.conns {
		targets = append(targets, c)
	}
	tr.mu.Unlock()

	slices.SortFunc(targets, func(a, b *Conn) int {
		if c := cmp.Compare(a.connID, b.connID); c != 0 {
			return c
		}
		if a.fromClient == b.fromClient {
			return 0
		}
		if a.fromClient {
			return -1
		}
		return 1
	})
	for _, c := range targets {
		c.injectReset(true)
	}
	return len(targets)
}

// ActiveConns returns a deterministically sorted snapshot of currently registered connections.
func (tr *Transport) ActiveConns() []ConnInfo {
	tr.mu.Lock()
	defer tr.mu.Unlock()

	var out []ConnInfo
	for _, id := range tr.order {
		tn := tr.nodes[id]
		for _, c := range tn.conns {
			c.mu.Lock()
			closed := c.closed
			c.mu.Unlock()
			out = append(out, ConnInfo{
				ID:         c.connID,
				Local:      c.localAddr,
				Remote:     c.remoteAddr,
				FromClient: c.fromClient,
				Closed:     closed,
			})
		}
	}
	slices.SortFunc(out, func(a, b ConnInfo) int {
		if c := cmp.Compare(a.ID, b.ID); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Local.Node, b.Local.Node); c != 0 {
			return c
		}
		if a.FromClient == b.FromClient {
			return 0
		}
		if a.FromClient {
			return -1
		}
		return 1
	})
	return out
}

// Close closes every listener and connection across all nodes and waits for any internal
// retransmit goroutines to exit cleanly. Safe to call multiple times (e.g., from t.Cleanup).
func (tr *Transport) Close() error {
	tr.mu.Lock()
	if tr.closed {
		tr.mu.Unlock()
		return nil
	}
	tr.closed = true
	var listeners []*Listener
	var conns []*Conn
	nodes := make([]*transportNode, 0, len(tr.order))
	for _, id := range tr.order {
		tn := tr.nodes[id]
		nodes = append(nodes, tn)
		for _, ln := range tn.listeners {
			listeners = append(listeners, ln)
		}
		clear(tn.listeners)
		for _, c := range tn.conns {
			conns = append(conns, c)
		}
		clear(tn.conns)
	}
	tr.mu.Unlock()

	for _, ln := range listeners {
		ln.forceClose(net.ErrClosed, false)
	}
	for _, c := range conns {
		c.forceAbort(net.ErrClosed)
	}
	for _, tn := range nodes {
		tn.retransWG.Wait()
	}
	return nil
}

func (tr *Transport) removeListener(node NodeID, port uint16, ln *Listener) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tn, ok := tr.nodes[node]; ok && tn.listeners[port] == ln {
		delete(tn.listeners, port)
	}
}

func (tr *Transport) removeConn(node NodeID, key connSideKey, c *Conn) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tn, ok := tr.nodes[node]; ok && tn.conns[key] == c {
		delete(tn.conns, key)
	}
}

func (tr *Transport) handleNodeCrash(id NodeID) {
	tr.mu.Lock()
	tn := tr.nodes[id]
	if tn == nil {
		tr.mu.Unlock()
		return
	}
	tn.crashed = true
	listeners := make([]*Listener, 0, len(tn.listeners))
	for _, ln := range tn.listeners {
		listeners = append(listeners, ln)
	}
	clear(tn.listeners)
	conns := make([]*Conn, 0, len(tn.conns))
	for _, c := range tn.conns {
		conns = append(conns, c)
	}
	clear(tn.conns)
	clear(tn.seenSYNs)
	tr.mu.Unlock()

	for _, ln := range listeners {
		ln.forceClose(ErrNodeCrashed, false)
	}
	for _, c := range conns {
		// Realistic sudden power loss: local handles fail immediately with ErrNodeCrashed
		// without sending a graceful FIN or RST to remote peers (peers experience a silent
		// blackhole until deadline or restart).
		c.forceAbort(ErrNodeCrashed)
	}
	tn.retransWG.Wait()
}

func (tr *Transport) handleNodeRestart(id NodeID) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tn := tr.nodes[id]
	if tn == nil {
		return
	}
	tn.crashed = false
	clear(tn.seenSYNs)
	tn.ep = tr.net.Endpoint(id)
}

func (tr *Transport) deliverSegment(env Envelope[Segment]) {
	seg := env.Payload
	dstNode := env.To

	tr.mu.Lock()
	tn := tr.nodes[dstNode]
	if tn == nil || tn.crashed || tr.closed {
		tr.mu.Unlock()
		return
	}
	ep := tn.ep

	switch seg.Kind {
	case SegSYN:
		ln := tn.listeners[seg.ServerPort]
		if ln == nil {
			tr.mu.Unlock()
			ep.Send(seg.Dialer, Segment{
				Kind:       SegRST,
				ConnID:     seg.ConnID,
				Dialer:     seg.Dialer,
				DialerPort: seg.DialerPort,
				Server:     seg.Server,
				ServerPort: seg.ServerPort,
				FromClient: false,
			})
			return
		}
		key := connSideKey{connID: seg.ConnID, fromClient: false}
		if existing, exists := tn.conns[key]; exists {
			tr.mu.Unlock()
			existing.mu.Lock()
			alive := !existing.closed && existing.resetErr == nil
			existing.mu.Unlock()
			replyKind := SegRST
			if alive {
				replyKind = SegSYNACK
			}
			ep.Send(seg.Dialer, Segment{
				Kind:       replyKind,
				ConnID:     seg.ConnID,
				Dialer:     seg.Dialer,
				DialerPort: seg.DialerPort,
				Server:     seg.Server,
				ServerPort: seg.ServerPort,
				FromClient: false,
			})
			return
		}
		if _, seen := tn.seenSYNs[seg.ConnID]; seen {
			// Delayed duplicate SYN for an already-closed connection: refuse instead of
			// resurrecting a zombie connection on Listener.Accept().
			tr.mu.Unlock()
			ep.Send(seg.Dialer, Segment{
				Kind:       SegRST,
				ConnID:     seg.ConnID,
				Dialer:     seg.Dialer,
				DialerPort: seg.DialerPort,
				Server:     seg.Server,
				ServerPort: seg.ServerPort,
				FromClient: false,
			})
			return
		}
		srvConn := newConn(
			tr,
			tn,
			ep,
			seg.ConnID,
			false,
			Addr{Node: seg.Server, Port: seg.ServerPort},
			Addr{Node: seg.Dialer, Port: seg.DialerPort},
			true,
		)
		tn.conns[key] = srvConn
		tn.seenSYNs[seg.ConnID] = struct{}{}
		tr.mu.Unlock()

		if !ln.enqueue(srvConn) {
			// Listener raced with Close.
			tr.removeConn(dstNode, key, srvConn)
			srvConn.forceAbort(net.ErrClosed)
			ep.Send(seg.Dialer, Segment{
				Kind:       SegRST,
				ConnID:     seg.ConnID,
				Dialer:     seg.Dialer,
				DialerPort: seg.DialerPort,
				Server:     seg.Server,
				ServerPort: seg.ServerPort,
				FromClient: false,
			})
			return
		}
		ep.Send(seg.Dialer, Segment{
			Kind:       SegSYNACK,
			ConnID:     seg.ConnID,
			Dialer:     seg.Dialer,
			DialerPort: seg.DialerPort,
			Server:     seg.Server,
			ServerPort: seg.ServerPort,
			FromClient: false,
		})
		return

	default:
		// Incoming segment targets the OPPOSITE side from seg.FromClient.
		targetSide := !seg.FromClient
		c := tn.conns[connSideKey{connID: seg.ConnID, fromClient: targetSide}]
		tr.mu.Unlock()
		if c == nil {
			// RFC 793 CLOSED state: reply with RST for DATA, SYNACK, or FIN (never for RST/ACK).
			if seg.Kind == SegData || seg.Kind == SegSYNACK || seg.Kind == SegFIN {
				peer := seg.Dialer
				if !seg.FromClient {
					peer = seg.Server
				}
				ep.Send(peer, Segment{
					Kind:       SegRST,
					ConnID:     seg.ConnID,
					Dialer:     seg.Dialer,
					DialerPort: seg.DialerPort,
					Server:     seg.Server,
					ServerPort: seg.ServerPort,
					FromClient: targetSide,
				})
			}
			return
		}
		c.deliver(seg)
	}
}

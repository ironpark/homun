package sim

import (
	"errors"
	"io"
	"net"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/ironpark/homun/internal/collections"
)

// Listener implements net.Listener on a simulated Transport node and port.
type Listener struct {
	tr   *Transport
	node NodeID
	addr Addr

	mu         sync.Mutex
	closed     bool
	closeErr   error
	queue      collections.Queue[*Conn]
	acceptWake chan struct{}
}

// Addr returns the listener's simulated network address ("<node>:<port>").
func (l *Listener) Addr() net.Addr { return l.addr }

// Accept waits for and returns the next incoming simulated TCP connection as a net.Conn.
func (l *Listener) Accept() (net.Conn, error) {
	c, err := l.AcceptConn()
	if err != nil {
		return nil, err
	}
	return c, nil
}

// AcceptConn waits for and returns the next incoming simulated TCP connection as *Conn.
func (l *Listener) AcceptConn() (*Conn, error) {
	for {
		l.mu.Lock()
		if c, ok := l.queue.Pop(); ok {
			l.mu.Unlock()
			return c, nil
		}
		if l.closed {
			err := l.closeErr
			if err == nil {
				err = net.ErrClosed
			}
			l.mu.Unlock()
			return nil, &net.OpError{Op: "accept", Net: "sim-tcp", Addr: l.addr, Err: err}
		}
		wake := l.acceptWake
		l.mu.Unlock()

		<-wake
	}
}

// Close closes the listener, unblocking any pending Accept calls with net.ErrClosed and
// sending SegRST for any queued connections that were never accepted.
func (l *Listener) Close() error {
	l.tr.removeListener(l.node, l.addr.Port, l)
	l.forceClose(net.ErrClosed, true)
	return nil
}

func (l *Listener) forceClose(err error, sendRST bool) {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.closed = true
	l.closeErr = err
	unaccepted := l.queue.Drain()
	close(l.acceptWake)
	l.mu.Unlock()

	for _, c := range unaccepted {
		if sendRST {
			c.injectReset(true)
		}
		c.forceAbort(err)
	}
}

func (l *Listener) enqueue(c *Conn) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return false
	}
	l.queue.Push(c)
	close(l.acceptWake)
	l.acceptWake = make(chan struct{})
	return true
}

const maxOOOEntries = 4096

type unackedSeg struct {
	seg           Segment
	endSeq        uint64 // For SegData: Seq + len(Data); for SegFIN: Seq; for SegSYN: 0
	attempts      int
	nextRetransAt time.Time
}

// Conn implements net.Conn (plus TCP half-close CloseRead / CloseWrite) over sim.Network[Segment].
type Conn struct {
	tr         *Transport
	tn         *transportNode
	ep         *Endpoint[Segment]
	connID     uint64
	fromClient bool
	localAddr  Addr
	remoteAddr Addr

	synDone chan struct{}
	synOnce sync.Once

	mu            sync.Mutex
	synErr        error
	established   bool
	closed        bool
	readClosed    bool
	writeClosed   bool
	finSent       bool
	resetErr      error
	writeSeq      uint64
	readSeq       uint64
	recvBuf       []byte
	readOff       int
	ooo           map[uint64][]byte
	oooBytes      int
	finReceived   bool
	finSeq        uint64
	readDeadline  time.Time
	writeDeadline time.Time
	readWake      chan struct{}
	writeWake     chan struct{}

	// Optional retransmit tracking (only active when tr.retransmitInterval > 0).
	retransStop    chan struct{}
	retransKick    chan struct{}
	retransStarted bool
	unacked        []unackedSeg
}

func newConn(
	tr *Transport,
	tn *transportNode,
	ep *Endpoint[Segment],
	connID uint64,
	fromClient bool,
	localAddr Addr,
	remoteAddr Addr,
	established bool,
) *Conn {
	c := &Conn{
		tr:          tr,
		tn:          tn,
		ep:          ep,
		connID:      connID,
		fromClient:  fromClient,
		localAddr:   localAddr,
		remoteAddr:  remoteAddr,
		synDone:     make(chan struct{}),
		established: established,
		readWake:    make(chan struct{}),
		writeWake:   make(chan struct{}),
	}
	if established {
		c.synOnce.Do(func() {
			close(c.synDone)
		})
	}
	return c
}

// ID returns the connection's canonical deterministic ConnID.
func (c *Conn) ID() uint64 { return c.connID }

// LocalAddr returns the local simulated node:port address.
func (c *Conn) LocalAddr() net.Addr { return c.localAddr }

// RemoteAddr returns the remote simulated node:port address.
func (c *Conn) RemoteAddr() net.Addr { return c.remoteAddr }

func (c *Conn) dialerAndServer() (dialer NodeID, dialerPort uint16, server NodeID, serverPort uint16) {
	if c.fromClient {
		return c.localAddr.Node, c.localAddr.Port, c.remoteAddr.Node, c.remoteAddr.Port
	}
	return c.remoteAddr.Node, c.remoteAddr.Port, c.localAddr.Node, c.localAddr.Port
}

func (c *Conn) notifyReadLocked() {
	close(c.readWake)
	c.readWake = make(chan struct{})
}

func (c *Conn) notifyWriteLocked() {
	close(c.writeWake)
	c.writeWake = make(chan struct{})
}

func (c *Conn) finishSynLocked(err error) {
	if !c.established && c.synErr == nil {
		if err != nil {
			c.synErr = err
		} else {
			c.established = true
		}
	}
	c.synOnce.Do(func() {
		close(c.synDone)
	})
}

// SetDeadline sets both read and write deadlines on the connection (honoring synctest virtual time).
func (c *Conn) SetDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return &net.OpError{Op: "set", Net: "sim-tcp", Source: c.localAddr, Addr: c.remoteAddr, Err: net.ErrClosed}
	}
	c.readDeadline = t
	c.writeDeadline = t
	c.notifyReadLocked()
	c.notifyWriteLocked()
	return nil
}

// SetReadDeadline sets the virtual-time read deadline on the connection.
// A zero time.Time clears the deadline; a past time causes pending/future Reads to time out immediately.
func (c *Conn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return &net.OpError{Op: "set", Net: "sim-tcp", Source: c.localAddr, Addr: c.remoteAddr, Err: net.ErrClosed}
	}
	c.readDeadline = t
	c.notifyReadLocked()
	return nil
}

// SetWriteDeadline sets the virtual-time write deadline on the connection.
// A zero time.Time clears the deadline; a past time causes Writes to time out immediately.
func (c *Conn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return &net.OpError{Op: "set", Net: "sim-tcp", Source: c.localAddr, Addr: c.remoteAddr, Err: net.ErrClosed}
	}
	c.writeDeadline = t
	c.notifyWriteLocked()
	return nil
}

func (c *Conn) bufferedLen() int {
	return len(c.recvBuf) - c.readOff
}

func (c *Conn) opErr(op string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, io.EOF) {
		return io.EOF
	}
	return &net.OpError{
		Op:     op,
		Net:    "sim-tcp",
		Source: c.localAddr,
		Addr:   c.remoteAddr,
		Err:    err,
	}
}

// Read reads contiguous in-order bytes from the simulated TCP receive stream.
func (c *Conn) Read(b []byte) (int, error) {
	for {
		c.mu.Lock()
		if c.closed {
			err := c.resetErr
			if err == nil {
				err = net.ErrClosed
			}
			c.mu.Unlock()
			return 0, c.opErr("read", err)
		}
		if c.readClosed {
			c.mu.Unlock()
			return 0, io.EOF
		}
		deadline := c.readDeadline
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			c.mu.Unlock()
			return 0, c.opErr("read", os.ErrDeadlineExceeded)
		}
		if c.bufferedLen() > 0 {
			if len(b) == 0 {
				c.mu.Unlock()
				return 0, nil
			}
			n := copy(b, c.recvBuf[c.readOff:])
			c.readSeq += uint64(n)
			c.readOff += n
			if c.readOff == len(c.recvBuf) {
				c.recvBuf = c.recvBuf[:0]
				c.readOff = 0
			} else if c.readOff >= 4096 && c.readOff*2 >= len(c.recvBuf) {
				rem := copy(c.recvBuf, c.recvBuf[c.readOff:])
				c.recvBuf = c.recvBuf[:rem]
				c.readOff = 0
			}
			c.mu.Unlock()
			return n, nil
		}
		if c.resetErr != nil {
			err := c.resetErr
			c.mu.Unlock()
			return 0, c.opErr("read", err)
		}
		if c.finReceived && c.readSeq >= c.finSeq {
			c.mu.Unlock()
			return 0, io.EOF
		}
		if len(b) == 0 {
			c.mu.Unlock()
			return 0, nil
		}
		wake := c.readWake
		c.mu.Unlock()

		if deadline.IsZero() {
			<-wake
			continue
		}
		wait := time.Until(deadline)
		if wait <= 0 {
			// Re-check under c.mu in case SetReadDeadline cleared the deadline concurrently.
			continue
		}
		timer := time.NewTimer(wait)
		select {
		case <-wake:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// Write splits b into deterministic SegData frames (bounded by TransportConfig.MaxSegmentSize
// when > 0) and sends them through Network[Segment].
func (c *Conn) Write(b []byte) (int, error) {
	c.mu.Lock()
	if c.closed || c.writeClosed {
		err := c.resetErr
		if err == nil {
			err = net.ErrClosed
		}
		c.mu.Unlock()
		return 0, c.opErr("write", err)
	}
	if c.resetErr != nil {
		err := c.resetErr
		c.mu.Unlock()
		return 0, c.opErr("write", err)
	}
	if !c.writeDeadline.IsZero() && !time.Now().Before(c.writeDeadline) {
		c.mu.Unlock()
		return 0, c.opErr("write", os.ErrDeadlineExceeded)
	}
	if len(b) == 0 {
		c.mu.Unlock()
		return 0, nil
	}

	dialer, dialerPort, server, serverPort := c.dialerAndServer()
	chunkSize := c.tr.maxSegmentSize
	if chunkSize <= 0 || chunkSize > len(b) {
		chunkSize = len(b)
	}
	segs := make([]Segment, 0, (len(b)-1)/chunkSize+1)
	for off := 0; off < len(b); off += chunkSize {
		end := min(off+chunkSize, len(b))
		payload := make([]byte, end-off)
		copy(payload, b[off:end])
		seg := Segment{
			Kind:       SegData,
			ConnID:     c.connID,
			Dialer:     dialer,
			DialerPort: dialerPort,
			Server:     server,
			ServerPort: serverPort,
			FromClient: c.fromClient,
			Seq:        c.writeSeq,
			Data:       payload,
		}
		c.writeSeq += uint64(len(payload))
		c.queueRetransmitLocked(seg)
		segs = append(segs, seg)
	}
	ep := c.ep
	peer := c.remoteAddr.Node
	c.mu.Unlock()

	for _, seg := range segs {
		ep.Send(peer, seg)
	}
	return len(b), nil
}

// CloseRead shuts down the reading side of the simulated TCP connection (subsequent Reads
// return io.EOF while the connection remains open).
func (c *Conn) CloseRead() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return c.opErr("close", net.ErrClosed)
	}
	c.readClosed = true
	c.recvBuf = nil
	c.readOff = 0
	c.ooo = nil
	c.oooBytes = 0
	c.notifyReadLocked()
	return nil
}

// CloseWrite shuts down the writing side of the simulated TCP connection, sending SegFIN
// to the peer so peer Read observes io.EOF after draining all preceding bytes.
func (c *Conn) CloseWrite() error {
	var (
		sendFIN bool
		finSeg  Segment
		ep      *Endpoint[Segment]
		peer    NodeID
	)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return c.opErr("close", net.ErrClosed)
	}
	if c.writeClosed {
		c.mu.Unlock()
		return nil
	}
	c.writeClosed = true
	if !c.finSent && c.resetErr == nil && c.established {
		c.finSent = true
		sendFIN = true
		dialer, dialerPort, server, serverPort := c.dialerAndServer()
		finSeg = Segment{
			Kind:       SegFIN,
			ConnID:     c.connID,
			Dialer:     dialer,
			DialerPort: dialerPort,
			Server:     server,
			ServerPort: serverPort,
			FromClient: c.fromClient,
			Seq:        c.writeSeq,
		}
		c.queueRetransmitLocked(finSeg)
		ep = c.ep
		peer = c.remoteAddr.Node
	}
	c.notifyWriteLocked()
	c.mu.Unlock()

	if sendFIN {
		ep.Send(peer, finSeg)
	}
	return nil
}

// Close closes the connection, sending SegFIN if the write half was still open, and unblocking
// any concurrent Read or Write with net.ErrClosed. When RetransmitInterval > 0 and unacked
// DATA/FIN segments remain, the connection lingers in FIN_WAIT_1 until ACKed, reset, or
// transport shutdown/node crash.
func (c *Conn) Close() error {
	return c.closeInternal(net.ErrClosed, true)
}

func (c *Conn) closeInternal(cause error, sendFIN bool) error {
	var (
		emitFIN bool
		finSeg  Segment
		ep      *Endpoint[Segment]
		peer    NodeID
	)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	if cause != nil && cause != net.ErrClosed && c.resetErr == nil {
		c.resetErr = cause
	}
	// Queue FIN BEFORE setting c.closed = true so FIN retransmission and FIN_WAIT_1 linger
	// work even when Close() is called directly without CloseWrite().
	if sendFIN && !c.finSent && c.resetErr == nil && c.established {
		c.finSent = true
		emitFIN = true
		dialer, dialerPort, server, serverPort := c.dialerAndServer()
		finSeg = Segment{
			Kind:       SegFIN,
			ConnID:     c.connID,
			Dialer:     dialer,
			DialerPort: dialerPort,
			Server:     server,
			ServerPort: serverPort,
			FromClient: c.fromClient,
			Seq:        c.writeSeq,
		}
		if c.tr.retransmitInterval > 0 {
			c.queueRetransmitLocked(finSeg)
		}
		ep = c.ep
		peer = c.remoteAddr.Node
	}
	c.closed = true
	c.readClosed = true
	c.writeClosed = true
	c.recvBuf = nil
	c.readOff = 0
	c.ooo = nil
	c.oooBytes = 0
	linger := sendFIN && c.tr.retransmitInterval > 0 && c.resetErr == nil && len(c.unacked) > 0
	if !linger {
		c.unacked = nil
		c.stopRetransmitLocked()
	}
	c.finishSynLocked(cause)
	c.notifyReadLocked()
	c.notifyWriteLocked()
	c.mu.Unlock()

	if !linger {
		c.tr.removeConn(c.localAddr.Node, connSideKey{connID: c.connID, fromClient: c.fromClient}, c)
	}
	if emitFIN {
		ep.Send(peer, finSeg)
	}
	return nil
}

// forceAbort immediately terminates any lingering retransmission on transport shutdown or node crash.
func (c *Conn) forceAbort(cause error) {
	c.mu.Lock()
	c.closed = true
	c.readClosed = true
	c.writeClosed = true
	if cause != nil && cause != net.ErrClosed && c.resetErr == nil {
		c.resetErr = cause
	}
	c.recvBuf = nil
	c.readOff = 0
	c.ooo = nil
	c.oooBytes = 0
	c.unacked = nil
	c.stopRetransmitLocked()
	c.finishSynLocked(cause)
	c.notifyReadLocked()
	c.notifyWriteLocked()
	c.mu.Unlock()
	c.tr.removeConn(c.localAddr.Node, connSideKey{connID: c.connID, fromClient: c.fromClient}, c)
}

func (c *Conn) injectReset(sendRST bool) {
	var (
		rstSeg  Segment
		ep      *Endpoint[Segment]
		peer    NodeID
		emit    bool
		removeC bool
	)
	c.mu.Lock()
	if c.resetErr == nil {
		c.resetErr = ErrConnReset
	}
	if sendRST {
		emit = true
		dialer, dialerPort, server, serverPort := c.dialerAndServer()
		rstSeg = Segment{
			Kind:       SegRST,
			ConnID:     c.connID,
			Dialer:     dialer,
			DialerPort: dialerPort,
			Server:     server,
			ServerPort: serverPort,
			FromClient: c.fromClient,
		}
		ep = c.ep
		peer = c.remoteAddr.Node
	}
	removeC = c.closed
	c.unacked = nil
	c.stopRetransmitLocked()
	c.finishSynLocked(ErrConnReset)
	c.notifyReadLocked()
	c.notifyWriteLocked()
	c.mu.Unlock()

	if removeC {
		c.tr.removeConn(c.localAddr.Node, connSideKey{connID: c.connID, fromClient: c.fromClient}, c)
	}
	if emit {
		ep.Send(peer, rstSeg)
	}
}

func (c *Conn) buildRstLocked() (Segment, *Endpoint[Segment], NodeID) {
	dialer, dialerPort, server, serverPort := c.dialerAndServer()
	return Segment{
		Kind:       SegRST,
		ConnID:     c.connID,
		Dialer:     dialer,
		DialerPort: dialerPort,
		Server:     server,
		ServerPort: serverPort,
		FromClient: c.fromClient,
	}, c.ep, c.remoteAddr.Node
}

func (c *Conn) deliver(seg Segment) {
	var (
		sendReply bool
		replySeg  Segment
		ep        *Endpoint[Segment]
		peer      NodeID
	)

	c.mu.Lock()
	if c.closed {
		// Lingering in FIN_WAIT_1: process ACKs, peer FINs (simultaneous close), RSTs, and
		// reject unexpected post-close DATA with RST to prevent retransmit storms.
		removeNow := false
		switch seg.Kind {
		case SegACK:
			c.applyAckLocked(seg.AckSeq, seg.AckFIN)
			if len(c.unacked) == 0 {
				c.stopRetransmitLocked()
				removeNow = true
			}
		case SegFIN:
			if seg.Seq > c.readSeq {
				sendReply = true
				replySeg, ep, peer = c.buildRstLocked()
				c.unacked = nil
				c.stopRetransmitLocked()
				removeNow = true
				break
			}
			if !c.finReceived || seg.Seq < c.finSeq {
				c.finReceived = true
				c.finSeq = seg.Seq
			}
			if c.tr.retransmitInterval > 0 {
				// Acknowledge peer's FIN cleanly during simultaneous close.
				dialer, dialerPort, server, serverPort := c.dialerAndServer()
				sendReply = true
				replySeg = Segment{
					Kind:       SegACK,
					ConnID:     c.connID,
					Dialer:     dialer,
					DialerPort: dialerPort,
					Server:     server,
					ServerPort: serverPort,
					FromClient: c.fromClient,
					AckSeq:     seg.Seq,
					AckFIN:     true,
				}
				ep = c.ep
				peer = c.remoteAddr.Node
			}
		case SegData:
			sendReply = true
			replySeg, ep, peer = c.buildRstLocked()
			c.unacked = nil
			c.stopRetransmitLocked()
			removeNow = true
		case SegRST:
			c.unacked = nil
			c.stopRetransmitLocked()
			removeNow = true
		}
		c.mu.Unlock()
		if removeNow {
			c.tr.removeConn(c.localAddr.Node, connSideKey{connID: c.connID, fromClient: c.fromClient}, c)
		}
		if sendReply {
			ep.Send(peer, replySeg)
		}
		return
	}

	switch seg.Kind {
	case SegSYNACK:
		c.ackSynLocked()
		c.finishSynLocked(nil)

	case SegRST:
		err := ErrConnReset
		if !c.established {
			err = ErrConnRefused
		}
		if c.resetErr == nil {
			c.resetErr = err
		}
		c.unacked = nil
		c.stopRetransmitLocked()
		c.finishSynLocked(err)
		c.notifyReadLocked()
		c.notifyWriteLocked()

	case SegData:
		if c.readClosed {
			if c.resetErr == nil {
				// Peer sent data after local CloseRead(): signal RST so sender stops retransmitting.
				sendReply = true
				replySeg, ep, peer = c.buildRstLocked()
			}
		} else if c.resetErr == nil {
			c.insertDataLocked(seg.Seq, seg.Data)
			c.notifyReadLocked()
			if c.tr.retransmitInterval > 0 {
				sendReply, replySeg, ep, peer = c.buildAckLocked()
			}
		}

	case SegFIN:
		if !c.finReceived || seg.Seq < c.finSeq {
			c.finReceived = true
			c.finSeq = seg.Seq
		}
		c.notifyReadLocked()
		if c.tr.retransmitInterval > 0 && c.resetErr == nil {
			sendReply, replySeg, ep, peer = c.buildAckLocked()
		}

	case SegACK:
		c.applyAckLocked(seg.AckSeq, seg.AckFIN)
	}
	c.mu.Unlock()

	if sendReply {
		ep.Send(peer, replySeg)
	}
}

// insertDataLocked enforces a TCP receive window [contiguousEnd, c.readSeq + maxRecvBuffer).
// By rejecting/clamping any bytes past windowEnd and bounding out-of-order storage, out-of-order
// segments can never exhaust capacity needed by missing earlier in-order bytes or trigger
// unbounded allocations or uint64 sequence wraparound.
func (c *Conn) insertDataLocked(seq uint64, data []byte) {
	if len(data) == 0 || c.tr.maxRecvBuffer <= 0 {
		return
	}
	if seq < c.readSeq {
		trim := c.readSeq - seq
		if uint64(len(data)) <= trim {
			return
		}
		data = data[trim:]
		seq = c.readSeq
	}
	off := seq - c.readSeq
	maxWin := uint64(c.tr.maxRecvBuffer)
	if off >= maxWin {
		// Entirely outside the receive window.
		return
	}
	bufLen := uint64(c.bufferedLen())
	if off < bufLen {
		trim := bufLen - off
		if uint64(len(data)) <= trim {
			// Pure duplicate of already buffered/read bytes.
			return
		}
		data = data[trim:]
		off = bufLen
		seq = c.readSeq + bufLen
	}
	maxAvail := maxWin - off
	if uint64(len(data)) > maxAvail {
		data = data[:maxAvail]
	}
	if len(data) == 0 {
		return
	}
	if off == bufLen {
		c.recvBuf = append(c.recvBuf, data...)
		c.drainOOOLocked()
		return
	}
	// Out-of-order segment strictly inside (contiguousEnd, windowEnd].
	if c.ooo == nil {
		c.ooo = make(map[uint64][]byte)
	}
	if existing, ok := c.ooo[seq]; ok {
		if len(existing) >= len(data) {
			return
		}
		delta := len(data) - len(existing)
		if delta > c.tr.maxRecvBuffer-c.oooBytes {
			return
		}
		c.oooBytes += delta
	} else {
		if len(c.ooo) >= maxOOOEntries || len(data) > c.tr.maxRecvBuffer-c.oooBytes {
			return
		}
		c.oooBytes += len(data)
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	c.ooo[seq] = cp
}

func (c *Conn) drainOOOLocked() {
	if len(c.ooo) == 0 {
		c.oooBytes = 0
		return
	}
	keys := make([]uint64, 0, len(c.ooo))
	for start := range c.ooo {
		keys = append(keys, start)
	}
	slices.Sort(keys)
	for _, start := range keys {
		if start < c.readSeq {
			chunk := c.ooo[start]
			delete(c.ooo, start)
			c.oooBytes -= len(chunk)
			continue
		}
		off := start - c.readSeq
		bufLen := uint64(c.bufferedLen())
		if off > bufLen {
			break
		}
		chunk := c.ooo[start]
		delete(c.ooo, start)
		c.oooBytes -= len(chunk)
		trim := bufLen - off
		if uint64(len(chunk)) > trim {
			c.recvBuf = append(c.recvBuf, chunk[trim:]...)
		}
	}
	if len(c.ooo) == 0 {
		c.oooBytes = 0
	}
}

func (c *Conn) buildAckLocked() (bool, Segment, *Endpoint[Segment], NodeID) {
	dialer, dialerPort, server, serverPort := c.dialerAndServer()
	contiguousEnd := c.readSeq + uint64(c.bufferedLen())
	ackFIN := c.finReceived && contiguousEnd >= c.finSeq
	seg := Segment{
		Kind:       SegACK,
		ConnID:     c.connID,
		Dialer:     dialer,
		DialerPort: dialerPort,
		Server:     server,
		ServerPort: serverPort,
		FromClient: c.fromClient,
		AckSeq:     contiguousEnd,
		AckFIN:     ackFIN,
	}
	return true, seg, c.ep, c.remoteAddr.Node
}

func (c *Conn) queueRetransmit(seg Segment) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.queueRetransmitLocked(seg)
}

func (c *Conn) queueRetransmitLocked(seg Segment) {
	if c.tr.retransmitInterval <= 0 || c.resetErr != nil {
		return
	}
	endSeq := seg.Seq
	if seg.Kind == SegData {
		endSeq = seg.Seq + uint64(len(seg.Data))
	}
	c.unacked = append(c.unacked, unackedSeg{
		seg:           cloneSegment(seg),
		endSeq:        endSeq,
		nextRetransAt: time.Now().Add(c.tr.retransmitInterval),
	})
	if !c.retransStarted {
		c.retransStarted = true
		c.retransStop = make(chan struct{})
		c.retransKick = make(chan struct{}, 1)
		c.tn.retransWG.Add(1)
		go c.retransmitLoop(c.tr.retransmitInterval, c.tr.maxRetransmits)
	}
	select {
	case c.retransKick <- struct{}{}:
	default:
	}
}

func (c *Conn) compactUnackedLocked(keep func(unackedSeg) bool) {
	if len(c.unacked) == 0 {
		return
	}
	dst := c.unacked[:0]
	for _, u := range c.unacked {
		if keep(u) {
			dst = append(dst, u)
		}
	}
	clear(c.unacked[len(dst):])
	c.unacked = dst
}

func (c *Conn) ackSynLocked() {
	c.compactUnackedLocked(func(u unackedSeg) bool {
		return u.seg.Kind != SegSYN
	})
}

func (c *Conn) applyAckLocked(ackSeq uint64, ackFIN bool) {
	c.compactUnackedLocked(func(u unackedSeg) bool {
		switch u.seg.Kind {
		case SegData:
			return u.endSeq > ackSeq
		case SegFIN:
			return !(ackFIN && u.endSeq <= ackSeq)
		default:
			return true
		}
	})
}

func (c *Conn) stopRetransmitLocked() {
	if c.retransStarted && c.retransStop != nil {
		select {
		case <-c.retransStop:
		default:
			close(c.retransStop)
		}
	}
}

func (c *Conn) retransmitLoop(interval time.Duration, maxAttempts int) {
	defer c.tn.retransWG.Done()
	for {
		c.mu.Lock()
		if c.resetErr != nil {
			wasClosed := c.closed
			c.mu.Unlock()
			if wasClosed {
				c.tr.removeConn(c.localAddr.Node, connSideKey{connID: c.connID, fromClient: c.fromClient}, c)
			}
			return
		}
		if c.closed && len(c.unacked) == 0 {
			c.mu.Unlock()
			c.tr.removeConn(c.localAddr.Node, connSideKey{connID: c.connID, fromClient: c.fromClient}, c)
			return
		}
		hasPending := len(c.unacked) > 0
		var earliest time.Time
		if hasPending {
			earliest = c.unacked[0].nextRetransAt
			for _, u := range c.unacked[1:] {
				if u.nextRetransAt.Before(earliest) {
					earliest = u.nextRetransAt
				}
			}
		}
		stopCh := c.retransStop
		kickCh := c.retransKick
		c.mu.Unlock()

		if !hasPending {
			select {
			case <-stopCh:
				c.mu.Lock()
				wasClosed := c.closed
				c.mu.Unlock()
				if wasClosed {
					c.tr.removeConn(c.localAddr.Node, connSideKey{connID: c.connID, fromClient: c.fromClient}, c)
				}
				return
			case <-kickCh:
				continue
			}
		}

		wait := time.Until(earliest)
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-stopCh:
				timer.Stop()
				c.mu.Lock()
				wasClosed := c.closed
				c.mu.Unlock()
				if wasClosed {
					c.tr.removeConn(c.localAddr.Node, connSideKey{connID: c.connID, fromClient: c.fromClient}, c)
				}
				return
			case <-kickCh:
				timer.Stop()
				continue
			case <-timer.C:
			}
		}

		now := time.Now()
		c.mu.Lock()
		if c.resetErr != nil {
			wasClosed := c.closed
			c.mu.Unlock()
			if wasClosed {
				c.tr.removeConn(c.localAddr.Node, connSideKey{connID: c.connID, fromClient: c.fromClient}, c)
			}
			return
		}
		var toSend []Segment
		exhausted := false
		dst := c.unacked[:0]
		for _, u := range c.unacked {
			if now.Before(u.nextRetransAt) {
				dst = append(dst, u)
				continue
			}
			if u.attempts >= maxAttempts {
				exhausted = true
				continue
			}
			u.attempts++
			u.nextRetransAt = now.Add(interval)
			toSend = append(toSend, cloneSegment(u.seg))
			dst = append(dst, u)
		}
		clear(c.unacked[len(dst):])
		c.unacked = dst
		if exhausted && !c.closed {
			// Fail open connections visibly on retransmit exhaustion instead of hanging forever.
			c.resetErr = os.ErrDeadlineExceeded
			c.unacked = nil
			c.finishSynLocked(os.ErrDeadlineExceeded)
			c.notifyReadLocked()
			c.notifyWriteLocked()
			c.mu.Unlock()
			return
		}
		doneLinger := c.closed && len(c.unacked) == 0
		ep := c.ep
		peer := c.remoteAddr.Node
		c.mu.Unlock()

		for _, seg := range toSend {
			ep.Send(peer, seg)
		}
		if doneLinger {
			c.tr.removeConn(c.localAddr.Node, connSideKey{connID: c.connID, fromClient: c.fromClient}, c)
			return
		}
	}
}

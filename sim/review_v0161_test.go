package sim

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestNodeClockSleepConcurrentClose(t *testing.T) {
	for range 20 {
		synctest.Test(t, func(t *testing.T) {
			clk := NewClock(ClockConfig{Nodes: []NodeID{"n1"}})
			nc := clk.Node("n1")
			var wg sync.WaitGroup
			wg.Add(1)
			var panicVal any
			go func() {
				defer wg.Done()
				defer func() {
					panicVal = recover()
				}()
				nc.Sleep(10 * time.Millisecond)
			}()
			clk.Close()
			synctest.Wait()
			wg.Wait()
			if panicVal != nil {
				if !strings.Contains(panicVal.(string), "clock is closed") {
					t.Fatalf("unexpected Sleep panic on concurrent Close: %v", panicVal)
				}
			}
		})
	}
}

func TestTimerNilAndZeroValueGuards(t *testing.T) {
	var nilTimer *Timer
	if nilTimer.Stop() {
		t.Fatal("nil Timer.Stop() must return false")
	}
	if nilTimer.Reset(time.Second) {
		t.Fatal("nil Timer.Reset() must return false")
	}
	var zeroTimer Timer
	if zeroTimer.Stop() {
		t.Fatal("zero Timer.Stop() must return false")
	}
	if zeroTimer.Reset(time.Second) {
		t.Fatal("zero Timer.Reset() must return false")
	}
}

func TestTransportResetNodeConns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := NewTransport(TransportConfig{Nodes: []NodeID{"a", "b"}})
		defer tr.Close()

		ntA := tr.Node("a")
		ntB := tr.Node("b")
		ln, err := ntB.Listen("tcp", "b:8080")
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		defer ln.Close()

		var srvConn *Conn
		var cliConn net.Conn
		acceptDone := make(chan error, 1)
		dialDone := make(chan error, 1)
		go func() {
			c, err := ln.(*Listener).AcceptConn()
			srvConn = c
			acceptDone <- err
		}()
		go func() {
			c, err := ntA.DialContext(context.Background(), "tcp", "b:8080")
			cliConn = c
			dialDone <- err
		}()
		tr.Network().Pump(100, time.Millisecond, nil)
		if err := <-dialDone; err != nil {
			t.Fatalf("DialContext: %v", err)
		}
		defer cliConn.Close()
		if err := <-acceptDone; err != nil {
			t.Fatalf("AcceptConn: %v", err)
		}
		defer srvConn.Close()

		if n := tr.ResetNodeConns("a"); n != 1 {
			t.Fatalf("ResetNodeConns(a) = %d, want 1", n)
		}
		tr.Network().Pump(100, time.Millisecond, nil)

		buf := make([]byte, 8)
		if _, err := cliConn.Read(buf); !errors.Is(err, ErrConnReset) {
			t.Fatalf("cliConn.Read err = %v, want ErrConnReset", err)
		}
		if _, err := srvConn.Read(buf); !errors.Is(err, ErrConnReset) {
			t.Fatalf("srvConn.Read err = %v, want ErrConnReset", err)
		}
	})
}

func TestConnCloseReadTriggersRSTOnIncomingData(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := NewTransport(TransportConfig{Nodes: []NodeID{"a", "b"}})
		defer tr.Close()

		ntA := tr.Node("a")
		ntB := tr.Node("b")
		ln, err := ntB.Listen("tcp", "b:9090")
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		defer ln.Close()

		var srvConn *Conn
		var cliConn net.Conn
		acceptDone := make(chan error, 1)
		dialDone := make(chan error, 1)
		go func() {
			c, err := ln.(*Listener).AcceptConn()
			srvConn = c
			acceptDone <- err
		}()
		go func() {
			c, err := ntA.DialContext(context.Background(), "tcp", "b:9090")
			cliConn = c
			dialDone <- err
		}()
		tr.Network().Pump(100, time.Millisecond, nil)
		if err := <-dialDone; err != nil {
			t.Fatalf("DialContext: %v", err)
		}
		defer cliConn.Close()
		if err := <-acceptDone; err != nil {
			t.Fatalf("AcceptConn: %v", err)
		}
		defer srvConn.Close()

		if err := srvConn.CloseRead(); err != nil {
			t.Fatalf("CloseRead: %v", err)
		}
		buf := make([]byte, 8)
		if _, err := srvConn.Read(buf); !errors.Is(err, io.EOF) {
			t.Fatalf("Read after CloseRead err = %v, want io.EOF", err)
		}
		if _, err := cliConn.Write([]byte("late-data")); err != nil {
			t.Fatalf("cliConn.Write: %v", err)
		}
		tr.Network().Pump(100, time.Millisecond, nil)
		if _, err := cliConn.Read(buf); !errors.Is(err, ErrConnReset) {
			t.Fatalf("expected peer RST after writing to CloseRead conn, got %v", err)
		}
	})
}

func TestConnOOOBoundsHighSeqAndReadCompaction(t *testing.T) {
	tr := &Transport{maxRecvBuffer: 64}
	c := &Conn{tr: tr}

	// 1. Overlapping OOO segments bounded by maxRecvBuffer.
	for i := uint64(1); i < 64; i++ {
		c.insertDataLocked(i, bytes.Repeat([]byte{'x'}, 16))
	}
	if c.oooBytes > tr.maxRecvBuffer {
		t.Fatalf("oooBytes = %d exceeds maxRecvBuffer = %d", c.oooBytes, tr.maxRecvBuffer)
	}
	// Supply missing byte 0; drainOOOLocked must stay bounded and drain cleanly.
	c.insertDataLocked(0, []byte{'a'})
	if c.oooBytes < 0 || c.bufferedLen() == 0 {
		t.Fatalf("unexpected state after drain: oooBytes=%d buffered=%d", c.oooBytes, c.bufferedLen())
	}

	// 2. maxOOOEntries cap with a large receive buffer.
	tr2 := &Transport{maxRecvBuffer: maxOOOEntries * 4}
	c2 := &Conn{tr: tr2}
	for i := uint64(1); i <= maxOOOEntries+100; i++ {
		c2.insertDataLocked(i*2, []byte{'z'})
	}
	if len(c2.ooo) > maxOOOEntries {
		t.Fatalf("len(ooo) = %d exceeds maxOOOEntries = %d", len(c2.ooo), maxOOOEntries)
	}

	// 3. uint64 high-sequence boundary clamp must not wrap around.
	c3 := &Conn{tr: &Transport{maxRecvBuffer: 16}, readSeq: math.MaxUint64 - 4}
	c3.insertDataLocked(math.MaxUint64-4, []byte("0123456789"))
	if c3.bufferedLen() != 10 {
		t.Fatalf("high-seq bufferedLen = %d, want 10", c3.bufferedLen())
	}
	c3.insertDataLocked(math.MaxUint64-4, []byte("dup"))
	if c3.bufferedLen() != 10 {
		t.Fatalf("dup should not grow buffer, got %d", c3.bufferedLen())
	}

	// 4. Multi-chunk Read cursor compaction preserves exact byte stream.
	c4 := &Conn{tr: &Transport{maxRecvBuffer: 32 * 1024}}
	want := bytes.Repeat([]byte("abcdefgh"), 2048) // 16384 bytes
	c4.insertDataLocked(0, want)
	var got []byte
	chunk := make([]byte, 1024)
	for c4.bufferedLen() > 0 {
		n, err := c4.Read(chunk)
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
		got = append(got, chunk[:n]...)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("read mismatch: got %d bytes, want %d bytes", len(got), len(want))
	}
	if c4.readOff != 0 || len(c4.recvBuf) != 0 {
		t.Fatalf("expected reset cursor after full drain, got readOff=%d len=%d", c4.readOff, len(c4.recvBuf))
	}
}

func TestDiskActionTornBytesHugeUnits(t *testing.T) {
	for _, units := range []int{0, -5, 1, 2, 11, 12, 1 << 30, math.MaxInt} {
		got := diskActionTornBytes(units, 4096)
		if units <= 0 && got != 0 {
			t.Fatalf("units=%d got=%d, want 0", units, got)
		}
		if units > 0 && (got <= 0 || got > 4096) {
			t.Fatalf("units=%d got=%d out of range (0, 4096]", units, got)
		}
	}
}

func TestStripWindowsDevicePrefix(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{`\\?\C:\data\file`, `C:\data\file`},
		{`\\.\C:\data\file`, `C:\data\file`},
		{`\\?\UNC\server\share\file`, `\\server\share\file`},
		{`\\?\unc\server\share\file`, `\\server\share\file`},
		{`/unix/path`, `/unix/path`},
		{`C:\normal\path`, `C:\normal\path`},
	}
	for _, tc := range cases {
		if got := stripWindowsDevicePrefix(tc.in); got != tc.want {
			t.Errorf("stripWindowsDevicePrefix(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

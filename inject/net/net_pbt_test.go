package net_test

import (
	"bytes"
	"encoding/binary"
	"io"
	stdnet "net"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	injectnet "github.com/ironpark/homun/inject/net"
	"github.com/ironpark/homun/sim"
)

func TestInjectNet_PBT_VirtualTCPEchoRoundtrip(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		payloads := ht.Draw("payloads", gen.SliceOf(gen.Bytes(0, 256), 1, 5))

		homun.SyncTest(ht, func(st *homun.T) {
			tr := sim.NewTransport(sim.TransportConfig{Nodes: []sim.NodeID{"srv", "cli"}})
			defer tr.Close()

			srvEnv := &sim.NodeEnv{ID: "srv", Transport: tr.Node("srv")}
			cliEnv := &sim.NodeEnv{ID: "cli", Transport: tr.Node("cli")}

			var ln stdnet.Listener
			var listenErr error
			sim.WithNode(srvEnv, func() {
				ln, listenErr = injectnet.Listen("tcp", ":8080")
			})
			if listenErr != nil {
				st.Fatalf("Listen: %v", listenErr)
			}
			defer ln.Close()

			var srvWG sync.WaitGroup
			srvWG.Add(1)
			sim.WithNode(srvEnv, func() {
				sim.Go(func() {
					defer srvWG.Done()
					for range len(payloads) {
						conn, err := ln.Accept()
						if err != nil {
							return
						}
						var hdr [2]byte
						if _, err := io.ReadFull(conn, hdr[:]); err == nil {
							n := binary.BigEndian.Uint16(hdr[:])
							buf := make([]byte, n)
							if _, err := io.ReadFull(conn, buf); err == nil {
								_, _ = conn.Write(hdr[:])
								if n > 0 {
									_, _ = conn.Write(buf)
								}
							}
						}
						_ = conn.Close()
					}
				})
			})

			cliDone := make(chan error, 1)
			var echoedAll [][]byte
			sim.WithNode(cliEnv, func() {
				sim.Go(func() {
					for _, msg := range payloads {
						conn, err := injectnet.Dial("tcp", "srv:8080")
						if err != nil {
							cliDone <- err
							return
						}
						var hdr [2]byte
						binary.BigEndian.PutUint16(hdr[:], uint16(len(msg)))
						if _, err := conn.Write(hdr[:]); err != nil {
							_ = conn.Close()
							cliDone <- err
							return
						}
						if len(msg) > 0 {
							if _, err := conn.Write(msg); err != nil {
								_ = conn.Close()
								cliDone <- err
								return
							}
						}
						var echoHdr [2]byte
						if _, err := io.ReadFull(conn, echoHdr[:]); err != nil {
							_ = conn.Close()
							cliDone <- err
							return
						}
						n := binary.BigEndian.Uint16(echoHdr[:])
						echoed := make([]byte, n)
						if n > 0 {
							if _, err := io.ReadFull(conn, echoed); err != nil {
								_ = conn.Close()
								cliDone <- err
								return
							}
						}
						_ = conn.Close()
						echoedAll = append(echoedAll, echoed)
					}
					cliDone <- nil
				})
			})

			// Drive deterministic virtual network delivery until client completes.
			for range 128 {
				synctest.Wait()
				select {
				case err := <-cliDone:
					if err != nil {
						st.Fatalf("client roundtrip failed: %v", err)
					}
					goto verify
				default:
				}
				tr.Network().DeliverDue(64)
			}
			st.Fatalf("timed out driving sim.Transport delivery")

		verify:
			srvWG.Wait()
			st.Always("tcp_echo_count", len(echoedAll) == len(payloads))
			for i := range min(len(echoedAll), len(payloads)) {
				st.Always("tcp_echo_exact_bytes", bytes.Equal(echoedAll[i], payloads[i]))
			}
		})
	}, homun.WithChecks(30), homun.WithWorkers(1))
}

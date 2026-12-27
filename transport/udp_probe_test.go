/*
 * Licensed to the Apache Software Foundation (ASF) under one or more
 * contributor license agreements.  See the NOTICE file distributed with
 * this work for additional information regarding copyright ownership.
 * The ASF licenses this file to You under the Apache License, Version 2.0
 * (the "License"); you may not use this file except in compliance with
 * the License.  You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package getty

import (
	"fmt"
	"net"
	"testing"
	"time"
)

func configureProbeSession(s Session) error {
	s.SetReader(wholeFrameReader{})
	s.SetWriter(timeoutTestWriter{})
	s.SetEventListener(&recordingEventListener{})
	return nil
}

// A probe must be recognizable even with a tiny application limit. An empty
// datagram cannot be confused with another ping or a business message.
func TestUDPProbeAcknowledgement(t *testing.T) {
	for _, limit := range []int{1, 6, 4096} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			srv := newServer(UDP_ENDPOINT, WithLocalAddress("127.0.0.1:0"))
			defer srv.Close()
			probe := &udpAdmissionProbe{delivered: make(chan any, 3)}
			srv.RunEventLoop(func(s Session) error {
				s.SetMaxMsgLen(limit)
				s.SetReader(probe)
				s.SetWriter(timeoutTestWriter{})
				s.SetEventListener(probe)
				return nil
			})
			c, err := net.DialUDP("udp4", nil, srv.PacketConn().LocalAddr().(*net.UDPAddr))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			if err := c.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
				t.Fatal(err)
			}
			// A previous write may have left a deadline in the past.
			if err := srv.PacketConn().SetWriteDeadline(time.Now().Add(-time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Write(connectPingPackage); err != nil {
				t.Fatal(err)
			}
			if n, err := c.Read(make([]byte, 64)); err != nil || n != 0 {
				t.Fatalf("ack length=%d error=%v", n, err)
			}
			// With a limit of six the old buffer held exactly the ping prefix.
			// An oversized lookalike must not generate a second acknowledgement.
			if limit == 6 {
				if _, err := c.Write([]byte("connect-ping!")); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := c.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
			select {
			case got := <-probe.delivered:
				if string(got.([]byte)) != "x" {
					t.Fatalf("unexpected message %v", got)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("missing business datagram")
			}
			if limit == 6 {
				if _, err := srv.PacketConn().WriteTo([]byte("y"), c.LocalAddr()); err != nil {
					t.Fatal(err)
				}
				if n, err := c.Read(make([]byte, 64)); err != nil || n != 1 {
					t.Fatalf("unexpected probe reply: length=%d err=%v", n, err)
				}
			}
		})
	}
}

func TestUDPProbeSilentPeer(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		t.Run(fmt.Sprintf("close=%t", cancel), func(t *testing.T) {
			peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = peer.Close() }()
			c := newClient(UDP_CLIENT, WithServerAddress(peer.LocalAddr().String()), WithConnectionNumber(1), WithReconnectAttempts(1))
			defer c.Close()
			done := make(chan struct{})
			go func() { defer close(done); c.RunEventLoop(configureProbeSession) }()
			if err := peer.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, _, err := peer.ReadFromUDP(make([]byte, 64)); err != nil {
				t.Fatal(err)
			}
			wait, want := 3*time.Second, 1
			if cancel {
				c.Close()
				wait, want = 500*time.Millisecond, 0
			}
			select {
			case <-done:
				if got := c.sessionNum(); got != want {
					t.Fatalf("pool size %d, want %d", got, want)
				}
			case <-time.After(wait):
				t.Fatal("UDP probe did not finish")
			}
		})
	}
}

func BenchmarkUDPProbePool(b *testing.B) {
	srv := newServer(UDP_ENDPOINT, WithLocalAddress("127.0.0.1:0"))
	defer srv.Close()
	srv.RunEventLoop(configureProbeSession)
	addr := srv.PacketConn().LocalAddr().String()
	for _, count := range []int{1, 3} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				c := newClient(UDP_CLIENT, WithServerAddress(addr), WithConnectionNumber(count), WithReconnectAttempts(1))
				c.RunEventLoop(configureProbeSession)
				n := c.sessionNum()
				b.StopTimer()
				c.Close()
				if n != count {
					b.Fatalf("got %d sessions, want %d", n, count)
				}
				b.StartTimer()
			}
		})
	}
}

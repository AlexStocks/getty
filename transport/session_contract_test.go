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
	"errors"
	"net"
	"sync"
	"testing"
	"time"
)

func TestClientCandidateLifecycle(t *testing.T) {
	for _, mode := range []string{"reset", "reset-error", "reject", "close-client", "close-session"} {
		t.Run(mode, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := ln.Close(); err != nil {
					t.Error(err)
				}
			}()
			c := newClient(TCP_CLIENT, WithServerAddress(ln.Addr().String()), WithConnectionNumber(1))
			defer c.Close()
			var reset <-chan error
			closed := make(chan struct{})
			opened := make(chan struct{}, 1)
			c.newSession = func(ss Session) error {
				ss.SetPkgHandler(resetContractCodec{})
				ss.SetEventListener(&resetContractListener{target: "open", hook: func(Session) { opened <- struct{}{} }})
				ss.AddCloseCallback("test", "candidate", func() { close(closed) })
				switch mode {
				case "reset", "reset-error":
					ss.Reset()
					reset = ss.(AsyncResetter).ResetAsync()
				case "close-client":
					c.Close()
				case "close-session":
					ss.Close()
				}
				if mode == "reject" || mode == "reset-error" {
					return errors.New("rejected")
				}
				return nil
			}
			if c.connect() {
				t.Fatal("inactive session admitted")
			}
			if reset != nil {
				waitForReset(t, reset)
			}
			waitForReset(t, closed)
			if len(opened) > 0 {
				t.Fatal("OnOpen after rejection")
			}
		})
	}
}

func TestSessionConcurrentReplacement(t *testing.T) {
	s := newTCPSession(&eofDataNetConn{}, nil).(*session)
	s.SetReader(wholeFrameReader{})
	s.SetEventListener(&resetContractListener{})
	s.grNum.Add(1)
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 512 {
			s.SetReader(wholeFrameReader{})
			s.SetEventListener(&resetContractListener{})
		}
	})
	for range 512 {
		if _, _, err := s.readPackage([]byte("a")); err != nil {
			t.Error(err)
		}
	}
	s.shutdown(nil)
	wg.Wait()
	s.lifecycle.Wait()
}

func TestCloseStopsBufferedDecoding(t *testing.T) {
	s := newTCPSession(&eofDataNetConn{data: []byte("ab")}, nil).(*session)
	r := &invalidLengthReader{length: 1}
	s.SetReader(r)
	s.SetEventListener(&resetContractListener{target: "message", hook: func(s Session) { s.Close() }})
	if err := s.handleTCPPackage(); err != nil || r.calls != 1 {
		t.Fatalf("calls=%d err=%v", r.calls, err)
	}
}

func TestAttributePanicUnlocks(t *testing.T) {
	for _, op := range []func(Session){
		func(s Session) { s.GetAttribute([]byte{}) },
		func(s Session) { s.SetAttribute([]byte{}, 1) },
		func(s Session) { s.RemoveAttribute([]byte{}) },
	} {
		s := newTCPSession(&eofDataNetConn{}, nil).(*session)
		func() {
			defer func() {
				if recover() == nil {
					t.Fatal("invalid key did not trigger the panic path")
				}
			}()
			op(s)
		}()
		if !s.lock.TryLock() {
			t.Fatal("attribute panic leaked session lock")
		}
		s.lock.Unlock()
	}
}

func TestStoppedPingCannotStartCron(t *testing.T) {
	s, gate, _ := newGatedWSPair(t)
	s.endPoint = newServer(WS_SERVER, WithWebsocketServerPath("/ws"))
	called := false
	s.SetEventListener(&resetContractListener{target: "cron", hook: func(Session) { called = true }})
	gate.arm()
	release := sync.OnceFunc(gate.releaseFirst)
	defer release()
	if err := heartbeat(0, time.Time{}, &heartbeatContext{session: s, lifecycle: s.lifecycle}); err != nil {
		t.Fatal(err)
	}
	gate.waitEntered(t)
	s.grNum.Add(1)
	s.shutdown(nil)
	release()
	s.lifecycle.Wait()
	if called {
		t.Fatal("started OnCron after shutdown")
	}
}

func TestCloseAdmissionPrecedesDone(t *testing.T) {
	s := newTCPSession(&eofDataNetConn{}, nil).(*session)
	if !s.lifecycle.BeginOpen() || !s.lifecycle.Activate() || !clientSessionActive(s) {
		t.Fatal("active candidate rejected")
	}
	s.lifecycle.BeginClose()
	if clientSessionActive(s) {
		t.Fatal("closing candidate still eligible for pool")
	}
	b := []byte{1}
	if _, err := s.Send(b); !errors.Is(err, ErrSessionClosed) {
		t.Fatal(err)
	}
	if _, err := s.WriteBytes(b); !errors.Is(err, ErrSessionClosed) {
		t.Fatal(err)
	}
	if _, err := s.WriteBytesArray(b, b); !errors.Is(err, ErrSessionClosed) {
		t.Fatal(err)
	}
}

func TestResetDuringOpenSkipsActivation(t *testing.T) {
	c := newClient(TCP_CLIENT, WithServerAddress("127.0.0.1:1"), WithConnectionNumber(1))
	defer c.Close()
	raw := &eofDataNetConn{}
	s := newTCPSession(raw, c).(*session)
	s.SetPkgHandler(resetContractCodec{})
	var reset <-chan error
	s.SetEventListener(&resetContractListener{target: "open", hook: func(Session) { reset = s.ResetAsync() }})
	if err := s.run(); err != nil {
		t.Fatal(err)
	}
	if clientSessionActive(s) {
		t.Fatal("resetting session is active")
	}
	waitForReset(t, reset)
	if raw.reads != 0 {
		t.Fatal("read loop started after reset request")
	}
}

type closeEndpointOnOpen struct{ countingEventListener }

func (l *closeEndpointOnOpen) OnOpen(s Session) error { s.EndPoint().Close(); return nil }

func TestWSServerCloseDuringOpenSkipsActivation(t *testing.T) {
	ws, _ := newWSTestConnPair(t)
	srv := newServer(WS_SERVER, WithWebsocketServerPath("/ws"))
	s := newWSSession(ws, srv).(*session)
	listener := &closeEndpointOnOpen{}
	wheel := &stubTimerWheel{refuse: -1, err: errors.New("unexpected heartbeat")}
	s.timerWheel = wheel
	s.SetEventListener(listener)
	s.SetWriter(timeoutTestWriter{})
	if err := s.run(); err != nil {
		t.Fatal(err)
	}
	s.grWG.Wait()
	s.lifecycle.Wait()
	if wheel.attempts.Load() != 0 || listener.closes.Load() != 1 {
		t.Fatalf("heartbeat attempts=%d closes=%d", wheel.attempts.Load(), listener.closes.Load())
	}
}

func TestWritePkgRechecksAfterWriterClose(t *testing.T) {
	s := newTCPSession(&eofDataNetConn{}, nil).(*session)
	s.SetWriter(resetContractCodec{hook: func(ss Session) { ss.Close() }})
	if _, n, err := s.WritePkg("x", 0); n != 0 || !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("wrote %d after Close, err=%v", n, err)
	}
}

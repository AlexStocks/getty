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
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

import (
	gxtime "github.com/dubbogo/gost/time"
)

// countingEventListener counts lifecycle events from any goroutine.
type countingEventListener struct {
	opens, errs, closes, crons atomic.Int32
}

func (l *countingEventListener) OnOpen(Session) error   { l.opens.Add(1); return nil }
func (l *countingEventListener) OnError(Session, error) { l.errs.Add(1) }
func (l *countingEventListener) OnClose(Session)        { l.closes.Add(1) }
func (l *countingEventListener) OnMessage(Session, any) {}
func (l *countingEventListener) OnCron(Session)         { l.crons.Add(1) }

// waitUntil polls cond until it holds or the timeout expires.
func waitUntil(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestHeartbeatStopsAfterClose checks that a heartbeat of a closed lifecycle
// reports ErrSessionClosed even though Close (unlike Reset) leaves endPoint set.
// The timer wheel drops a TimerLoop node only when its callback returns an
// error, so this is what removes a heartbeat whose Timer.Stop was refused by a
// full timer queue (#189).
func TestHeartbeatStopsAfterClose(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	ss := newTCPSession(a, newServer(TCP_SERVER)).(*session)
	listener := &countingEventListener{}
	ss.SetEventListener(listener)
	ctx := &heartbeatContext{session: ss, lifecycle: ss.lifecycle}

	if err := heartbeat(0, time.Time{}, ctx); err != nil {
		t.Fatalf("heartbeat of an open session = %v, want nil", err)
	}
	ss.Close()
	if ss.endPoint == nil {
		t.Fatal("Close cleared endPoint; the test no longer covers the Close-only path")
	}
	crons := int(listener.crons.Load())
	if err := heartbeat(0, time.Time{}, ctx); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("heartbeat after Close = %v, want %v", err, ErrSessionClosed)
	}
	if got := int(listener.crons.Load()); got != crons {
		t.Fatalf("OnCron ran %d times after Close", got-crons)
	}
}

// TestSessionRunCloseConcurrentlyOnDefaultWheel starts and closes many sessions
// at once against the shared timer wheel. Bursts like this fill the wheel's
// non-blocking action queue, so some AddTimer and Timer.Stop calls are refused
// (#189). run() must not panic, and every heartbeat must leave the wheel.
func TestSessionRunCloseConcurrentlyOnDefaultWheel(t *testing.T) {
	const sessions = 2000
	// Let timers left by earlier tests settle before taking the baseline.
	waitUntil(time.Second, func() bool {
		n := defaultTimerWheel.TimerNumber()
		time.Sleep(50 * time.Millisecond)
		return defaultTimerWheel.TimerNumber() == n
	})
	before := defaultTimerWheel.TimerNumber()

	clt := newClient(TCP_CLIENT, WithServerAddress("127.0.0.1:1"), WithConnectionNumber(1))
	listener := &countingEventListener{}
	peers := make([]net.Conn, 0, sessions)
	ready := make([]*session, 0, sessions)
	for i := 0; i < sessions; i++ {
		a, b := net.Pipe()
		peers = append(peers, b)
		ss := newTCPSession(a, clt).(*session)
		ss.SetEventListener(listener)
		ss.SetReader(wholeFrameReader{})
		ss.SetWriter(wholeBufferReadWriter{})
		// A short period lets a heartbeat whose delete was dropped notice the
		// closed lifecycle and leave the wheel within the test.
		ss.SetCronPeriod(50)
		ready = append(ready, ss)
	}
	defer func() {
		for _, peer := range peers {
			_ = peer.Close()
		}
	}()

	var (
		panics     atomic.Int32
		firstPanic atomic.Value
		wg         sync.WaitGroup
	)
	start := make(chan struct{})
	for _, ss := range ready {
		wg.Add(1)
		go func(ss *session) {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					panics.Add(1)
					firstPanic.CompareAndSwap(nil, fmt.Sprint(r))
				}
			}()
			<-start
			ss.run()
			ss.Close()
		}(ss)
	}
	close(start)
	wg.Wait()
	for _, peer := range peers {
		_ = peer.Close()
	}

	if n := panics.Load(); n != 0 {
		t.Fatalf("run() panicked in %d of %d sessions, first: %v", n, sessions, firstPanic.Load())
	}
	if !waitUntil(3*time.Second, func() bool { return defaultTimerWheel.TimerNumber() == before }) {
		t.Fatalf("default timer wheel holds %d timers after all sessions closed, want %d",
			defaultTimerWheel.TimerNumber(), before)
	}
	if !waitUntil(3*time.Second, func() bool { return int(listener.closes.Load()) == sessions }) {
		t.Fatalf("OnClose delivered %d times, want %d", int(listener.closes.Load()), sessions)
	}
	t.Logf("%d of %d sessions closed as failed starts after AddTimer retries", listener.errs.Load(), sessions)
}

// TestSessionRunClosesWhenHeartbeatTimerRefused checks the path where the wheel
// never accepts the heartbeat timer: run() must not panic, and the session must
// end as a failed start with OnError and OnClose after the successful OnOpen.
func TestSessionRunClosesWhenHeartbeatTimerRefused(t *testing.T) {
	wheel := gxtime.NewTimerWheel()
	wheel.Stop() // AddTimer now fails with ErrTimeChannelClosed.

	a, b := net.Pipe()
	defer b.Close()
	ss := newTCPSession(a, newServer(TCP_SERVER)).(*session)
	listener := &countingEventListener{}
	ss.SetEventListener(listener)
	ss.SetReader(wholeFrameReader{})
	ss.SetWriter(wholeBufferReadWriter{})

	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("run panicked: %v", r)
			}
		}()
		ss.runWithTimerWheel(wheel)
	}()

	if !ss.IsClosed() {
		t.Fatal("session still open after its heartbeat timer was refused")
	}
	if ss.heartbeatTimer != nil {
		t.Fatal("heartbeatTimer set although AddTimer failed")
	}
	if got := ss.grNum.Load(); got != 0 {
		t.Fatalf("read loop started: grNum = %d, want 0", got)
	}
	if opens, errs, closes := listener.opens.Load(), listener.errs.Load(), listener.closes.Load(); opens != 1 || errs != 1 || closes != 1 {
		t.Fatalf("OnOpen/OnError/OnClose = %d/%d/%d, want 1/1/1", opens, errs, closes)
	}
	// gc runs in the background; the peer sees the connection close.
	_ = b.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := b.Read(make([]byte, 1)); err == nil {
		t.Fatal("connection still open after the failed start")
	}
}

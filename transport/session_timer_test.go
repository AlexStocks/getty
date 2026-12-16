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
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

import (
	gxtime "github.com/dubbogo/gost/time"
)

// countingEventListener counts lifecycle events from any goroutine. onError and
// onClose, when set, run inside the matching callback.
type countingEventListener struct {
	opens, errs, closes, crons, msgs atomic.Int32

	onError, onClose func()
}

func (l *countingEventListener) OnOpen(Session) error { l.opens.Add(1); return nil }
func (l *countingEventListener) OnError(Session, error) {
	l.errs.Add(1)
	if l.onError != nil {
		l.onError()
	}
}

func (l *countingEventListener) OnClose(Session) {
	l.closes.Add(1)
	if l.onClose != nil {
		l.onClose()
	}
}
func (l *countingEventListener) OnMessage(Session, any) { l.msgs.Add(1) }
func (l *countingEventListener) OnCron(Session)         { l.crons.Add(1) }

// counts returns OnOpen/OnError/OnClose counts.
func (l *countingEventListener) counts() (int32, int32, int32) {
	return l.opens.Load(), l.errs.Load(), l.closes.Load()
}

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

// stoppedTimerWheel returns a wheel whose AddTimer always fails with
// gxtime.ErrTimeChannelClosed. run() does not retry that error, so it covers
// only the stopped-wheel branch; a busy wheel refuses with errQueueFull.
func stoppedTimerWheel() *gxtime.TimerWheel {
	wheel := gxtime.NewTimerWheel()
	wheel.Stop()
	return wheel
}

// privateTimerWheel returns a running wheel that is stopped at test cleanup.
// (TimerWheel.Close hangs after Stop, so it is never called.)
func privateTimerWheel(t *testing.T) *gxtime.TimerWheel {
	wheel := gxtime.NewTimerWheel()
	t.Cleanup(wheel.Stop)
	return wheel
}

// errQueueFull mirrors gost v1.15.1's error for a full timer action queue,
// which it creates anew on every refusal.
var errQueueFull = errors.New("timer queue is full, cannot enqueue action without blocking")

// stubTimerWheel stands in for the heartbeat's timer wheel. The first refuse
// calls of AddTimer (every call if refuse < 0) fail with err; the others go to
// wheel, with the callback wrapped to count its firings. refusals counts every
// failed call, including failures reported by wheel itself.
type stubTimerWheel struct {
	wheel  *gxtime.TimerWheel
	refuse int32
	err    error

	attempts, refusals, fired atomic.Int32
}

func (w *stubTimerWheel) AddTimer(f gxtime.TimerFunc, typ gxtime.TimerType, period time.Duration, arg any) (*gxtime.Timer, error) {
	if n := w.attempts.Add(1); w.refuse < 0 || n <= w.refuse {
		w.refusals.Add(1)
		return nil, w.err
	}
	timer, err := w.wheel.AddTimer(func(id gxtime.TimerID, now time.Time, arg any) error {
		w.fired.Add(1)
		return f(id, now, arg)
	}, typ, period, arg)
	if err != nil {
		w.refusals.Add(1)
	}
	return timer, err
}

// alwaysQueueFull refuses every heartbeat the way a saturated wheel does, so
// run() retries until heartbeatRetryDelays is exhausted.
func alwaysQueueFull() *stubTimerWheel {
	return &stubTimerWheel{refuse: -1, err: errQueueFull}
}

// drainTimerWheel returns once w has applied every action enqueued before the
// call. The wheel's action queue is FIFO, so a one-shot timer added now can
// fire only after all earlier Add and Delete actions were processed.
func drainTimerWheel(t *testing.T, w *gxtime.TimerWheel) {
	t.Helper()
	fired := make(chan struct{})
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, err := w.AddTimer(func(gxtime.TimerID, time.Time, any) error {
			close(fired)
			return nil
		}, gxtime.TimerOnce, time.Millisecond, nil)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timer wheel kept refusing the barrier timer: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case <-fired:
	case <-time.After(3 * time.Second):
		t.Fatal("timer wheel barrier did not fire")
	}
}

// waitSessionGoroutines waits for every goroutine counted in ss.grWG.
func waitSessionGoroutines(t *testing.T, ss *session) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		ss.grWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("session goroutines did not finish")
	}
}

// requirePeerEOF checks that the session side of a net.Pipe has been closed.
// An idle open pipe times out instead, which fails the check.
func requirePeerEOF(t *testing.T, peer net.Conn) {
	t.Helper()
	_ = peer.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("peer read = %v, want io.EOF (session connection not closed)", err)
	}
}

// TestHeartbeatStopsAfterClose checks that a heartbeat of a closed lifecycle
// reports ErrSessionClosed even though Close (unlike Reset) leaves endPoint set.
// The timer wheel drops a TimerLoop node only when its callback returns an
// error, so this is what removes a heartbeat whose Timer.Stop was refused by a
// full timer queue (#189).
func TestHeartbeatStopsAfterClose(t *testing.T) {
	a, b := net.Pipe()
	defer func() { _ = b.Close() }()
	ss := newTCPSession(a, newServer(TCP_SERVER)).(*session)
	listener := &countingEventListener{}
	ss.SetEventListener(listener)
	ctx := &heartbeatContext{session: ss, lifecycle: ss.lifecycle}

	if err := heartbeat(0, time.Time{}, ctx); err != nil {
		t.Fatalf("heartbeat of an open session = %v, want nil", err)
	}
	if !waitUntil(time.Second, func() bool { return listener.crons.Load() == 1 }) {
		t.Fatal("first heartbeat did not reach OnCron")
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

// TestSessionRunCloseConcurrently starts and closes many sessions at once on a
// private timer wheel. Bursts like this fill the wheel's non-blocking action
// queue, so some AddTimer and Timer.Stop calls are refused (#189). run() must
// not panic, every session must get OnClose, and no heartbeat may keep firing
// once its session is closed, even when its delete was dropped.
func TestSessionRunCloseConcurrently(t *testing.T) {
	const (
		sessions = 2000
		period   = 50 * time.Millisecond
	)
	wheel := &stubTimerWheel{wheel: privateTimerWheel(t)}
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
		ss.SetCronPeriod(int(period / time.Millisecond))
		ss.timerWheel = wheel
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
			_ = ss.run()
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
	if !waitUntil(3*time.Second, func() bool { return int(listener.closes.Load()) == sessions }) {
		t.Fatalf("OnClose delivered %d times, want %d", int(listener.closes.Load()), sessions)
	}
	if wheel.refusals.Load() == 0 {
		t.Skip("the burst never filled the timer wheel's action queue on this machine; nothing to check")
	}

	// Every AddTimer and Stop was enqueued before wg.Wait returned. Once the
	// wheel has applied them, a heartbeat whose delete was dropped fires once
	// more within a period, sees its lifecycle closed and leaves the wheel.
	// The gxtime.TimerNumber count is not used: gost decrements it twice when
	// such a node's late delete arrives, so it can read low.
	drainTimerWheel(t, wheel.wheel)
	time.Sleep(2 * period)
	fired := wheel.fired.Load()
	time.Sleep(4 * period)
	if n := wheel.fired.Load() - fired; n != 0 {
		t.Fatalf("heartbeats of closed sessions fired %d times after the wheel settled", n)
	}
	t.Logf("%d AddTimer refusals; %d of %d sessions closed as failed starts after retries",
		wheel.refusals.Load(), listener.errs.Load(), sessions)
}

// startRefusedSession runs ss with wheel as its heartbeat wheel on a goroutine
// registered in srv.wg, as the server registers its event-loop goroutines, and
// fails the test if run does not return. A peer write is left pending: only a
// read loop could consume it.
func startRefusedSession(t *testing.T, srv *server, ss *session, peer net.Conn, wheel heartbeatTimerWheel) (writeErr <-chan error, runErr error) {
	t.Helper()
	ss.timerWheel = wheel
	written := make(chan error, 1)
	go func() {
		_, err := peer.Write([]byte("frame"))
		written <- err
	}()

	srv.wg.Add(1)
	runDone := make(chan error, 1)
	go func() {
		defer srv.wg.Done()
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("run panicked: %v", r)
				runDone <- nil
			}
		}()
		runDone <- ss.run()
	}()
	select {
	case runErr = <-runDone:
	case <-time.After(2 * time.Second):
		t.Fatal("run() did not return: a failure callback is blocked on the goroutine running run()")
	}
	return written, runErr
}

// requireFailedStart checks the end state of a session whose heartbeat was
// refused: closed, each event delivered once, no read loop, connection closed.
func requireFailedStart(t *testing.T, ss *session, listener *countingEventListener, peer net.Conn, writeErr <-chan error) {
	t.Helper()
	if !ss.IsClosed() {
		t.Fatal("session still open after its heartbeat timer was refused")
	}
	if !waitUntil(2*time.Second, func() bool { return listener.closes.Load() > 0 }) {
		t.Fatal("OnClose not delivered")
	}
	waitSessionGoroutines(t, ss)
	if opens, errs, closes := listener.counts(); opens != 1 || errs != 1 || closes != 1 {
		t.Fatalf("OnOpen/OnError/OnClose = %d/%d/%d, want 1/1/1", opens, errs, closes)
	}
	if ss.heartbeatTimer != nil {
		t.Fatal("heartbeatTimer set although AddTimer failed")
	}
	if got := ss.grNum.Load(); got != 0 {
		t.Fatalf("grNum = %d after teardown, want 0", got)
	}
	select {
	case err := <-writeErr:
		if err == nil {
			t.Fatal("a read loop consumed the peer's write")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("peer write still pending: connection not closed")
	}
	if n := listener.msgs.Load(); n != 0 {
		t.Fatalf("OnMessage delivered %d times, want 0", n)
	}
	requirePeerEOF(t, peer)
}

// newRefusalTestSession returns a TCP server session over a net.Pipe and the
// peer end, which is closed at test cleanup.
func newRefusalTestSession(t *testing.T, srv *server, listener *countingEventListener) (*session, net.Conn) {
	a, b := net.Pipe()
	t.Cleanup(func() { _ = b.Close() })
	ss := newTCPSession(a, srv).(*session)
	ss.SetEventListener(listener)
	ss.SetReader(wholeFrameReader{})
	ss.SetWriter(wholeBufferReadWriter{})
	return ss, b
}

// TestHeartbeatRetriesQueueFull covers the production failure mode: the wheel
// refuses the heartbeat a few times because its queue is full, then accepts.
// The session must start normally, with no failure events.
func TestHeartbeatRetriesQueueFull(t *testing.T) {
	for _, refuse := range []int32{1, int32(len(heartbeatRetryDelays))} {
		t.Run(fmt.Sprintf("refused%d", refuse), func(t *testing.T) {
			srv := newServer(TCP_SERVER)
			listener := &countingEventListener{}
			ss, peer := newRefusalTestSession(t, srv, listener)
			ss.SetCronPeriod(20)
			wheel := &stubTimerWheel{wheel: privateTimerWheel(t), refuse: refuse, err: errQueueFull}

			writeErr, runErr := startRefusedSession(t, srv, ss, peer, wheel)
			defer func() {
				ss.Close()
				_ = peer.Close()
				waitSessionGoroutines(t, ss)
			}()
			if runErr != nil {
				t.Fatalf("run() = %v, want nil", runErr)
			}
			if got, want := wheel.attempts.Load(), refuse+1; got != want {
				t.Fatalf("AddTimer attempts = %d, want %d", got, want)
			}
			if ss.IsClosed() || ss.heartbeatTimer == nil {
				t.Fatalf("session closed=%v heartbeatTimer=%v, want an open session with a heartbeat", ss.IsClosed(), ss.heartbeatTimer)
			}
			select {
			case err := <-writeErr:
				if err != nil {
					t.Fatalf("peer write = %v, want it consumed by the read loop", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("read loop did not consume the peer write")
			}
			if !waitUntil(2*time.Second, func() bool { return listener.msgs.Load() == 1 && wheel.fired.Load() > 0 }) {
				t.Fatalf("OnMessage=%d heartbeat firings=%d, want 1 and > 0", listener.msgs.Load(), wheel.fired.Load())
			}
			if opens, errs, closes := listener.counts(); opens != 1 || errs != 0 || closes != 0 {
				t.Fatalf("OnOpen/OnError/OnClose = %d/%d/%d, want 1/0/0", opens, errs, closes)
			}
		})
	}
}

// TestHeartbeatRetryExhaustedFailsStart covers a wheel that stays full through
// every retry: the session must end as a failed start and run() must say so.
func TestHeartbeatRetryExhaustedFailsStart(t *testing.T) {
	srv := newServer(TCP_SERVER)
	listener := &countingEventListener{}
	ss, peer := newRefusalTestSession(t, srv, listener)
	wheel := alwaysQueueFull()

	writeErr, runErr := startRefusedSession(t, srv, ss, peer, wheel)
	if !errors.Is(runErr, errQueueFull) {
		t.Fatalf("run() = %v, want the queue-full error", runErr)
	}
	if got, want := wheel.attempts.Load(), int32(1+len(heartbeatRetryDelays)); got != want {
		t.Fatalf("AddTimer attempts = %d, want %d", got, want)
	}
	requireFailedStart(t, ss, listener, peer, writeErr)
}

// TestHeartbeatStoppedWheelFailsWithoutRetry covers a stopped wheel, which can
// never accept the heartbeat: no retry, and the session ends as a failed start.
func TestHeartbeatStoppedWheelFailsWithoutRetry(t *testing.T) {
	srv := newServer(TCP_SERVER)
	listener := &countingEventListener{}
	ss, peer := newRefusalTestSession(t, srv, listener)
	wheel := &stubTimerWheel{wheel: stoppedTimerWheel()}

	writeErr, runErr := startRefusedSession(t, srv, ss, peer, wheel)
	if !errors.Is(runErr, gxtime.ErrTimeChannelClosed) {
		t.Fatalf("run() = %v, want %v", runErr, gxtime.ErrTimeChannelClosed)
	}
	if got := wheel.attempts.Load(); got != 1 {
		t.Fatalf("AddTimer attempts = %d, want 1", got)
	}
	requireFailedStart(t, ss, listener, peer, writeErr)
}

// TestHeartbeatRefusedCallbacksCanCloseServer covers failure callbacks that
// close the server. On a TCP server run() executes on a goroutine that srv.wg
// counts, and Server.Close waits for srv.wg. If OnError or OnClose ran on that
// goroutine, Close would wait for itself forever (PR #206 review).
func TestHeartbeatRefusedCallbacksCanCloseServer(t *testing.T) {
	cases := []struct {
		name                  string
		closeOnError, onClose bool
	}{
		{name: "OnError", closeOnError: true},
		{name: "OnClose", onClose: true},
		{name: "OnErrorThenOnClose", closeOnError: true, onClose: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newServer(TCP_SERVER)
			listener := &countingEventListener{}
			if tc.closeOnError {
				listener.onError = srv.Close
			}
			if tc.onClose {
				listener.onClose = srv.Close
			}
			ss, peer := newRefusalTestSession(t, srv, listener)

			writeErr, runErr := startRefusedSession(t, srv, ss, peer, alwaysQueueFull())
			if runErr == nil {
				t.Fatal("run() = nil after the heartbeat was refused")
			}
			requireFailedStart(t, ss, listener, peer, writeErr)
			if !srv.IsClosed() {
				t.Fatal("server not closed by the failure callback")
			}
		})
	}
}

// TestUDPEndpointClosesWhenHeartbeatTimerRefused checks that a refused
// heartbeat on the UDP endpoint's only session shuts the endpoint down. The
// session's gc closes the shared packet listener, so the server must also
// report itself closed instead of staying silently dead.
func TestUDPEndpointClosesWhenHeartbeatTimerRefused(t *testing.T) {
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	srv := newServer(UDP_ENDPOINT)
	if err = srv.publishPacketListener(conn); err != nil {
		t.Fatalf("publish listener: %v", err)
	}
	t.Cleanup(srv.Close)

	wheel := alwaysQueueFull()
	listener := &countingEventListener{}
	srv.runUDPEventLoop(func(s Session) error {
		s.(*session).timerWheel = wheel
		s.SetEventListener(listener)
		s.SetReader(wholeFrameReader{})
		s.SetWriter(wholeBufferReadWriter{})
		return nil
	})

	if !waitUntil(2*time.Second, srv.IsClosed) {
		t.Fatal("UDP endpoint still reports open after its only session failed to start")
	}
	if !waitUntil(2*time.Second, func() bool { return listener.closes.Load() > 0 }) {
		t.Fatal("OnClose not delivered")
	}
	time.Sleep(20 * time.Millisecond) // let a duplicate delivery show up
	if opens, errs, closes := listener.counts(); opens != 1 || errs != 1 || closes != 1 {
		t.Fatalf("OnOpen/OnError/OnClose = %d/%d/%d, want 1/1/1", opens, errs, closes)
	}
	if got, want := wheel.attempts.Load(), int32(1+len(heartbeatRetryDelays)); got != want {
		t.Fatalf("AddTimer attempts = %d, want %d", got, want)
	}
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	if _, _, err = conn.ReadFrom(make([]byte, 1)); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("packet listener read = %v, want net.ErrClosed", err)
	}
}

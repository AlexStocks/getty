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
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

import (
	gxtime "github.com/dubbogo/gost/time"

	"github.com/gorilla/websocket"
)

// TestIssue39HeartbeatOnCronDoesNotBlockWheel verifies that a slow OnCron
// without a task pool does not stall other sessions sharing the timer wheel,
// and that ticks for the busy session do not overlap.
func TestIssue39HeartbeatOnCronDoesNotBlockWheel(t *testing.T) {
	wheel := privateTimerWheel(t)
	entered, release, fast := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	newContext := func(hook func(Session)) *heartbeatContext {
		s := newTCPSession(&eofDataNetConn{}, newServer(TCP_SERVER)).(*session)
		s.SetEventListener(&resetContractListener{target: "cron", hook: hook})
		t.Cleanup(func() { waitForReset(t, s.ResetAsync()) })
		return &heartbeatContext{session: s, lifecycle: s.lifecycle}
	}
	slowCtx := newContext(func(Session) {
		if calls.Add(1) == 1 {
			close(entered)
		}
		<-release
	})
	fastCtx := newContext(func(Session) { close(fast) })
	defer close(release)

	schedule := func(ctx *heartbeatContext) {
		t.Helper()
		if _, err := wheel.AddTimer(heartbeat, gxtime.TimerOnce, time.Millisecond, ctx); err != nil {
			t.Fatal(err)
		}
	}
	schedule(slowCtx)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("slow callback did not start")
	}
	schedule(slowCtx)
	schedule(fastCtx)
	select {
	case <-fast:
	case <-time.After(time.Second):
		t.Fatal("slow session blocked another session on the wheel")
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("overlapping slow callbacks: %d", n)
	}
}

// TestIssue39HeartbeatWSWritePingDoesNotBlockWheel verifies that a blocked
// WebSocket writePing without a task pool does not stall the shared timer wheel
// and skips overlapping ticks until the in-flight ping completes.
func TestIssue39HeartbeatWSWritePingDoesNotBlockWheel(t *testing.T) {
	wheel := privateTimerWheel(t)

	upgrader := websocket.Upgrader{}
	srvConnCh := make(chan *websocket.Conn, 1)
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		srvConnCh <- c
	}))
	defer httpSrv.Close()

	wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http")
	clientConn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("websocket dial failed: %v", err)
	}
	defer func() { _ = clientConn.Close() }()
	srvConn := <-srvConnCh
	defer func() { _ = srvConn.Close() }()

	wsSess := newWSSession(srvConn, newServer(WS_SERVER, WithWebsocketServerPath("/ws"))).(*session)
	var wsCronCalls atomic.Int32
	wsCronDone := make(chan struct{})
	wsSess.SetEventListener(&resetContractListener{target: "cron", hook: func(Session) {
		if wsCronCalls.Add(1) == 1 {
			close(wsCronDone)
		}
	}})
	t.Cleanup(func() { waitForReset(t, wsSess.ResetAsync()) })

	// Hold writeLock so wsConn.writePing() blocks before reaching OnCron.
	wsConn := wsSess.Connection.(*gettyWSConn)
	wsConn.writeLock.Lock()
	unlocked := false
	defer func() {
		if !unlocked {
			wsConn.writeLock.Unlock()
		}
	}()

	slowWSCtx := &heartbeatContext{session: wsSess, lifecycle: wsSess.lifecycle}
	fast := make(chan struct{})
	fastSess := newTCPSession(&eofDataNetConn{}, newServer(TCP_SERVER)).(*session)
	fastSess.SetEventListener(&resetContractListener{target: "cron", hook: func(Session) { close(fast) }})
	t.Cleanup(func() { waitForReset(t, fastSess.ResetAsync()) })
	fastCtx := &heartbeatContext{session: fastSess, lifecycle: fastSess.lifecycle}

	wsTicksDone := make(chan struct{}, 2)
	wsHeartbeat := func(id gxtime.TimerID, now time.Time, arg any) error {
		err := heartbeat(id, now, arg)
		wsTicksDone <- struct{}{}
		return err
	}
	schedule := func(fn gxtime.TimerFunc, ctx *heartbeatContext) {
		t.Helper()
		if _, err := wheel.AddTimer(fn, gxtime.TimerOnce, time.Millisecond, ctx); err != nil {
			t.Fatal(err)
		}
	}
	schedule(wsHeartbeat, slowWSCtx)
	schedule(wsHeartbeat, slowWSCtx)
	schedule(heartbeat, fastCtx)

	select {
	case <-fast:
	case <-time.After(time.Second):
		t.Fatal("blocked WebSocket writePing stalled another session on the wheel")
	}

	// Confirm both slow WS ticks have returned from heartbeat() before
	// waiting on slowWSCtx.lifecycle, so no concurrent Add can race with Wait.
	for i := range 2 {
		select {
		case <-wsTicksDone:
		case <-time.After(time.Second):
			t.Fatalf("slow WebSocket tick %d did not finish scheduling", i+1)
		}
	}

	wsConn.writeLock.Unlock()
	unlocked = true

	select {
	case <-wsCronDone:
	case <-time.After(time.Second):
		t.Fatal("WebSocket OnCron did not run after writePing unblocked")
	}

	// Wait for all acquired heartbeat goroutines to finish before asserting
	// the call count so a re-entered tick waiting on writeLock cannot slip past.
	drained := make(chan struct{})
	go func() {
		slowWSCtx.lifecycle.wait()
		close(drained)
	}()
	select {
	case <-drained:
	case <-time.After(time.Second):
		t.Fatal("in-flight WebSocket heartbeat goroutines did not finish")
	}

	if n := wsCronCalls.Load(); n != 1 {
		t.Fatalf("overlapping WebSocket heartbeats: %d, want 1", n)
	}
}

func TestIssue39HeartbeatResumesAfterSlowTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTCPSession(&eofDataNetConn{}, newServer(TCP_SERVER)).(*session)
		hold := make(chan struct{})
		var calls atomic.Int32
		s.SetEventListener(&resetContractListener{target: "cron", hook: func(Session) {
			calls.Add(1)
			<-hold
		}})
		ctx := &heartbeatContext{session: s, lifecycle: s.lifecycle}
		tick := func() {
			t.Helper()
			if err := heartbeat(0, time.Time{}, ctx); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		tick()
		tick()
		close(hold)
		synctest.Wait()
		if got := calls.Load(); got != 1 {
			t.Fatalf("calls during first tick = %d, want 1", got)
		}
		tick()
		if got := calls.Load(); got != 2 {
			t.Fatalf("calls after next tick = %d, want 2", got)
		}
		waitForReset(t, s.ResetAsync())
	})
}

func TestIssue39HeartbeatPanicRecoveryAndSessionClose(t *testing.T) {
	wheel := privateTimerWheel(t)
	s := newTCPSession(&eofDataNetConn{}, newServer(TCP_SERVER)).(*session)
	s.SetEventListener(&resetContractListener{target: "cron", hook: func(Session) {
		panic("issue39 cron panic")
	}})
	t.Cleanup(func() { waitForReset(t, s.ResetAsync()) })
	ctx := &heartbeatContext{session: s, lifecycle: s.lifecycle}

	if _, err := wheel.AddTimer(heartbeat, gxtime.TimerOnce, time.Millisecond, ctx); err != nil {
		t.Fatal(err)
	}
	if !waitUntil(time.Second, s.IsClosed) {
		t.Fatal("panicking OnCron did not close session")
	}
	if err := heartbeat(0, time.Time{}, ctx); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("heartbeat after panic close = %v, want %v", err, ErrSessionClosed)
	}
}

// TestIssue39HeartbeatResetFencesSpawnedGoroutine verifies that ResetAsync
// fences any goroutine spawned by heartbeat even if ResetAsync is requested
// immediately, and that ctx.running is cleared before ResetAsync completes.
func TestIssue39HeartbeatResetFencesSpawnedGoroutine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTCPSession(&eofDataNetConn{}, newServer(TCP_SERVER)).(*session)
		s.SetEventListener(&resetContractListener{target: "cron", hook: func(Session) {}})
		ctx := &heartbeatContext{session: s, lifecycle: s.lifecycle}

		if err := heartbeat(0, time.Time{}, ctx); err != nil {
			t.Fatalf("heartbeat = %v, want nil", err)
		}
		waitForReset(t, s.ResetAsync())
		if ctx.running.Load() {
			t.Fatal("ctx.running remained true after ResetAsync completed")
		}
		if err := heartbeat(0, time.Time{}, ctx); !errors.Is(err, ErrSessionClosed) {
			t.Fatalf("heartbeat after ResetAsync = %v, want %v", err, ErrSessionClosed)
		}
	})
}

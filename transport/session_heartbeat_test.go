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
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

import (
	gxtime "github.com/dubbogo/gost/time"
)

// A tick returns when the wheel has dispatched (or skipped) the work.
// The actual ping and OnCron may still be blocked on another goroutine.
func dispatchHeartbeatTick(t *testing.T, wheel *gxtime.TimerWheel, ctx *heartbeatContext) {
	t.Helper()
	done := make(chan error, 1)
	tick := func(id gxtime.TimerID, now time.Time, arg any) error {
		err := heartbeat(id, now, arg)
		done <- err
		return err
	}
	if _, err := wheel.AddTimer(tick, gxtime.TimerOnce, time.Millisecond, ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("heartbeat dispatch: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timer wheel blocked dispatching heartbeat")
	}
}

func newTCPHeartbeat(t *testing.T, hook func(Session)) *heartbeatContext {
	t.Helper()
	s := newTCPSession(&eofDataNetConn{}, newServer(TCP_SERVER)).(*session)
	s.SetEventListener(&resetContractListener{target: "cron", hook: hook})
	t.Cleanup(func() { waitForReset(t, s.ResetAsync()) })
	return &heartbeatContext{session: s, lifecycle: s.lifecycle}
}

// Repeat a busy session's tick, then prove a different session can run
// before releasing the first one. No more work is scheduled after this.
func checkBusyHeartbeat(t *testing.T, wheel *gxtime.TimerWheel, slow *heartbeatContext, release func()) {
	t.Helper()
	ran := make(chan struct{})
	fast := newTCPHeartbeat(t, func(Session) { close(ran) })
	dispatchHeartbeatTick(t, wheel, slow)
	dispatchHeartbeatTick(t, wheel, fast)
	select {
	case <-ran:
	case <-time.After(time.Second):
		t.Fatal("busy heartbeat stalled another session")
	}
	release()
	// All ticks returned, so Wait cannot race with new admissions. Join
	// even a wrongly admitted second worker before checking call counts.
	drained := make(chan struct{})
	go func() { slow.lifecycle.Wait(); close(drained) }()
	select {
	case <-drained:
	case <-time.After(time.Second):
		t.Fatal("heartbeat did not finish after release")
	}
}

func TestHeartbeatOnCronDoesNotBlockWheel(t *testing.T) {
	wheel := privateTimerWheel(t)
	entered, hold := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(hold) })
	defer release()
	var calls atomic.Int32
	slow := newTCPHeartbeat(t, func(Session) {
		if calls.Add(1) == 1 {
			close(entered)
		}
		<-hold
	})
	dispatchHeartbeatTick(t, wheel, slow)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("slow OnCron did not start")
	}
	checkBusyHeartbeat(t, wheel, slow, release)
	if got := calls.Load(); got != 1 {
		t.Fatalf("OnCron calls = %d, want 1", got)
	}
}

func TestHeartbeatWSWritePingDoesNotBlockWheel(t *testing.T) {
	wheel := privateTimerWheel(t)
	srvConn, _ := newWSTestConnPair(t)
	s := newWSSession(srvConn, newServer(WS_SERVER, WithWebsocketServerPath("/ws"))).(*session)
	t.Cleanup(func() { waitForReset(t, s.ResetAsync()) })
	var calls atomic.Int32
	s.SetEventListener(&resetContractListener{target: "cron", hook: func(Session) { calls.Add(1) }})
	slow := &heartbeatContext{session: s, lifecycle: s.lifecycle}

	// Block the ping before OnCron. The second tick must be skipped while
	// the first owns the heartbeat, even if its goroutine has not run yet.
	conn := s.Connection.(*gettyWSConn)
	conn.writeLock.Lock()
	release := sync.OnceFunc(conn.writeLock.Unlock)
	defer release()
	dispatchHeartbeatTick(t, wheel, slow)
	checkBusyHeartbeat(t, wheel, slow, release)
	if got := calls.Load(); got != 1 {
		t.Fatalf("OnCron calls after ping unblocked = %d, want 1", got)
	}
}

func TestHeartbeatResumesAfterSlowTick(t *testing.T) {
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

func TestHeartbeatClosesSessionOnCronPanic(t *testing.T) {
	wheel := privateTimerWheel(t)
	ctx := newTCPHeartbeat(t, func(Session) { panic("cron panic") })
	dispatchHeartbeatTick(t, wheel, ctx)
	if !waitUntil(time.Second, ctx.session.IsClosed) {
		t.Fatal("panicking OnCron did not close session")
	}
	if err := heartbeat(0, time.Time{}, ctx); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("heartbeat after panic close = %v, want %v", err, ErrSessionClosed)
	}
}

// TestHeartbeatResetFencesSpawnedGoroutine verifies that ResetAsync
// fences any goroutine spawned by heartbeat even if ResetAsync is requested
// immediately, and that ctx.running is cleared before ResetAsync completes.
func TestHeartbeatResetFencesSpawnedGoroutine(t *testing.T) {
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

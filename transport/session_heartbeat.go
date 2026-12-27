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
	"time"
)

import (
	gxtime "github.com/dubbogo/gost/time"

	perrors "github.com/pkg/errors"

	uatomic "go.uber.org/atomic"
)

import (
	lc "github.com/AlexStocks/getty/transport/internal/lifecycle"
	log "github.com/AlexStocks/getty/util"
)

// heartbeatTimerWheel is the part of *gxtime.TimerWheel the heartbeat uses.
type heartbeatTimerWheel interface {
	AddTimer(f gxtime.TimerFunc, typ gxtime.TimerType, period time.Duration, arg any) (*gxtime.Timer, error)
}

type heartbeatContext struct {
	session   *session
	lifecycle *lc.Lifecycle
	running   uatomic.Bool
}

// heartbeat schedules OnCron only while the captured session lifecycle is open.
func heartbeat(_ gxtime.TimerID, _ time.Time, arg any) error {
	ctx, _ := arg.(*heartbeatContext)
	if ctx == nil || ctx.session == nil || ctx.lifecycle == nil {
		return ErrSessionClosed
	}
	// #189: the wheel re-arms a TimerLoop node for as long as this returns nil,
	// and since gost v1.15.1 Timer.Stop silently drops its delete when the
	// wheel's action queue is full. Report a closed lifecycle here, on the
	// wheel goroutine, so the wheel removes the node itself within one period.
	// The check inside run cannot do this: run executes off the timer wheel.
	if !ctx.lifecycle.Accepting() {
		return ErrSessionClosed
	}
	ss := ctx.session

	ss.lock.RLock()
	endPoint := ss.endPoint
	ss.lock.RUnlock()
	if endPoint == nil {
		return ErrSessionClosed
	}
	if taskPool := endPoint.GetTaskPool(); taskPool != nil {
		taskPool.AddTaskAlways(func() {
			if !ctx.lifecycle.TryAcquire() {
				return
			}
			defer ctx.lifecycle.Release()
			ctx.run()
		})
		return nil
	}
	// Never run a potentially blocking ping or OnCron on the shared wheel.
	// Skip ticks while this timer's previous callback is still in flight,
	// and acquire the lifecycle before spawning so Reset/ResetAsync fences
	// the goroutine even if it has not started running yet.
	if !ctx.running.CompareAndSwap(false, true) {
		return nil
	}
	if !ctx.lifecycle.TryAcquire() {
		ctx.running.Store(false)
		return ErrSessionClosed
	}
	go func() {
		defer ctx.lifecycle.Release()
		defer ctx.running.Store(false)
		ctx.run()
	}()
	return nil
}

func (ctx *heartbeatContext) run() {
	ss := ctx.session
	if !ctx.lifecycle.Accepting() {
		return
	}
	ss.lock.RLock()
	conn := ss.Connection
	listener := ss.listener
	ss.lock.RUnlock()
	if conn == nil || listener == nil {
		return
	}

	wsConn, wsFlag := conn.(*gettyWSConn)
	if wsFlag {
		err := wsConn.writePing()
		if err != nil {
			log.Warnf("wsConn.writePing() = error:%+v", perrors.WithStack(err))
		}
	}

	// A WS ping can block behind a writer across the entire shutdown.
	// Recheck the captured generation before admitting the cron callback.
	if !ctx.lifecycle.Accepting() {
		return
	}
	if ss.invokeEventCallback("OnCron", func() { listener.OnCron(ss) }) {
		// A faulty cron closes only its session, on both the timer-wheel
		// and task-pool paths. Do not wait for this lifecycle task or
		// detach resources that the read loop still owns. Close the raw
		// transport to unblock reads regardless of their configured timeout;
		// handlePackage will deliver shutdown events and perform gc.
		ss.Close()
		if rawConn := netConnOf(conn); rawConn != nil {
			_ = rawConn.Close()
		}
	}
}

// heartbeatRetryDelays bounds how long run waits for room in the timer wheel's
// action queue. Since gost v1.15.1, AddTimer refuses instead of blocking while
// that queue is momentarily full (#189). The queue drains continuously, so a
// short backoff normally gets through without stalling the accept or connect
// goroutine that calls run for long (about 21ms at most).
var heartbeatRetryDelays = [...]time.Duration{time.Millisecond, 4 * time.Millisecond, 16 * time.Millisecond}

// startHeartbeat installs the heartbeat timer unless the session is already
// closed. It retries a refused AddTimer a few times and returns the last error
// if the wheel still has no room or has been stopped.
func (s *session) startHeartbeat() error {
	for attempt := 0; ; attempt++ {
		s.lock.Lock()
		var wheel heartbeatTimerWheel = defaultTimerWheel
		if s.timerWheel != nil {
			wheel = s.timerWheel
		}
		// #129: OnOpen may have closed the session (directly, or from a goroutine
		// it handed the session to), in which case stop() already ran
		// stopHeartbeat() while heartbeatTimer was still nil. A TimerLoop
		// installed afterwards would never be stopped, so the wheel would keep
		// a heartbeatContext (and the whole session) alive. Testing s.done under
		// the same lock stopHeartbeat() takes makes the test and the install
		// atomic with respect to stop(). The lock is dropped between attempts.
		if s.lifecycle.Stopped() || s.closedLocked() {
			s.lock.Unlock()
			return nil
		}
		timer, err := wheel.AddTimer(
			heartbeat,
			gxtime.TimerLoop,
			s.period,
			&heartbeatContext{session: s, lifecycle: s.lifecycle},
		)
		if err == nil {
			s.heartbeatTimer = timer
		}
		s.lock.Unlock()

		if err == nil || perrors.Is(err, gxtime.ErrTimeChannelClosed) || attempt == len(heartbeatRetryDelays) {
			return err
		}
		time.Sleep(heartbeatRetryDelays[attempt])
	}
}

func (s *session) stopHeartbeat() *lc.Lifecycle {
	s.lock.Lock()
	timer := s.heartbeatTimer
	s.heartbeatTimer = nil
	lifecycle := s.lifecycle
	s.lock.Unlock()

	if timer != nil {
		// Stop drops its delete when the wheel's action queue is full and does
		// not report it (#189). That is fine: heartbeat sees the lifecycle
		// closed below and the wheel removes the node at its next firing.
		timer.Stop()
	}
	if lifecycle != nil {
		lifecycle.BeginClose()
	}
	return lifecycle
}

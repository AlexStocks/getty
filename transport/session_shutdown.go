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
	"math"
	"runtime"
	"sync"
	"time"
)

import (
	perrors "github.com/pkg/errors"
)

import (
	lc "github.com/AlexStocks/getty/transport/internal/lifecycle"
	log "github.com/AlexStocks/getty/util"
)

// shutdown ends a session goroutine counted in grNum: it stops the session,
// delivers OnError (when err is set) and OnClose, then detaches resources. It
// runs on that goroutine, which is where OnError and OnClose are delivered.
func (s *session) shutdown(err error) {
	defer s.gc()
	grNum := s.grNum.Add(-1)
	log.Infof("%s, [session.shutdown] gr will exit now, left gr num %d", s.sessionToken(), grNum)
	s.stop()
	err = s.shutdownError(err)
	if err != nil {
		log.Errorf("%s, [session.shutdown] error:%+v", s.sessionToken(), perrors.WithStack(err))
		if listener := s.listenerSnapshot(); listener != nil {
			s.invokeEventCallback("OnError", func() { listener.OnError(s, err) })
		}
	}
	if listener := s.listenerSnapshot(); listener != nil {
		s.invokeEventCallback("OnClose", func() { listener.OnClose(s) })
	}
}

func (s *session) shutdownError(err error) error {
	s.lock.RLock()
	conn := s.Connection
	s.lock.RUnlock()
	if tcp, ok := conn.(*gettyTCPConn); ok && tcp.streamErr.Load() == nil {
		if !tcp.rawWriteMu.TryLock() {
			if err != nil {
				closeTransport(tcp.conn)
			}
			tcp.rawWriteMu.Lock()
		}
		tcp.rawWriteMu.Unlock()
	}
	if base := gettyConnOf(conn); base != nil {
		if cause := base.streamErr.Load(); cause != nil {
			return cause
		}
	}
	return err
}

// stop closes the current lifecycle once and schedules its close callbacks.
func (s *session) stop() {
	// #129: a repeat stop() used to return as soon as s.done was closed, while
	// the first caller was still inside the once body. handlePackage's
	// `s.stop(); s.gc()` defer could then run gc() — which clears s.attrs —
	// before the body read sessionClientKey/ignoreReconnectKey, silently
	// dropping the reconnect. Always going through once.Do makes repeat callers
	// wait for the body, so the attributes are still readable when it finishes.
	s.lock.RLock()
	once, generation := s.once, s.lifecycle
	s.lock.RUnlock()
	s.stopGeneration(once, generation)
}

// Reset cannot replace these fields until the captured Once has completed.
// A delayed caller can therefore join that stop without closing a new session.
func (s *session) stopGeneration(once *sync.Once, generation *lc.Lifecycle) {
	once.Do(func() {
		s.lock.RLock()
		pending := s.pendingAdmission
		conn := s.Connection
		if generation != nil {
			generation.BeginClose()
		}
		s.lock.RUnlock()
		// let read/Write timeout asap
		now := time.Now()
		if raw := netConnOf(conn); raw != nil {
			if err := raw.SetReadDeadline(now.Add(s.ReadTimeout())); err != nil {
				log.Warnf("failed to set read deadline: %+v", err)
			}
			deadline := now.Add(s.stopWriteTimeout())
			if base := gettyConnOf(conn); base != nil {
				base.stopWriteDeadline.Store(deadline.UnixNano())
			}
			if err := raw.SetWriteDeadline(deadline); err != nil {
				log.Warnf("failed to set write deadline: %+v", err)
			}
		}
		close(s.done)
		s.stopHeartbeat()

		s.closeCallbackMutex.RLock()
		closeCallbacks := s.closeCallback
		s.closeCallbackMutex.RUnlock()
		if closeCallbacks.Len() != 0 {
			if generation != nil {
				generation.AddCleanup()
			}

			go func(sessionToken string, closeCallbacks callbacks, lifecycle *lc.Lifecycle) {
				if lifecycle != nil {
					defer lifecycle.Release()
				}
				defer func() {
					if r := recover(); r != nil {
						const size = 64 << 10
						rBuf := make([]byte, size)
						rBuf = rBuf[:runtime.Stack(rBuf, false)]
						err := perrors.WithStack(fmt.Errorf("[session.closeCallbacks] panic session %s: err=%v\n%s",
							sessionToken, r, rBuf))
						log.Error(err)
					}
				}()

				s.invokeCallback(closeCallbacks.Invoke)
			}(s.sessionToken(), closeCallbacks, generation)

		}
		// A rejected candidate already consumes one attempt in reConnect.
		// Requeueing here would give that same failure a fresh budget.
		if pending {
			return
		}
		clt, cltFound := s.GetAttribute(sessionClientKey).(*client)
		ignoreReconnect, flagFound := s.GetAttribute(ignoreReconnectKey).(bool)
		if cltFound && flagFound && !ignoreReconnect {
			clt.runReconnectAfterDisconnect()
		}
	})
}

func lingerSeconds(wait time.Duration) int {
	seconds := int64(wait / time.Second)
	if wait%time.Second > 0 {
		seconds++
	}
	// SO_LINGER uses a signed 32-bit field on Unix and an unsigned 16-bit
	// field on Windows. Clamp before any narrowing conversion.
	limit := int64(math.MaxInt32)
	if runtime.GOOS == "windows" {
		limit = math.MaxUint16
	}
	return int(min(max(seconds, 1), limit))
}

// gc detaches session resources and registers asynchronous connection cleanup
// before making the detached state visible to a reset waiter.
func (s *session) gc() {
	var conn Connection
	var wait time.Duration
	var lifecycle *lc.Lifecycle
	var endPoint EndPoint

	s.lock.Lock()
	if s.attrs != nil {
		s.attrs = nil
		conn = s.Connection
		s.Connection = nil
		wait = s.wait
		lifecycle = s.lifecycle
		endPoint = s.endPoint
		if lifecycle != nil {
			lifecycle.FinishClose()
		}
		if conn != nil && lifecycle != nil {
			// Register cleanup before another gc/reset can see the detached
			// connection and begin waiting for lifecycle completion.
			lifecycle.AddCleanup()
		}
	}
	s.lock.Unlock()

	if conn != nil {
		if srv, ok := endPoint.(*server); ok && srv.endPointType == UDP_ENDPOINT {
			// #207: a UDP endpoint serves all peers over this single session's
			// shared packet listener. Once the session tears down and closes
			// that socket, mark the endpoint closed as well so IsClosed() and
			// Close() callers observe the shutdown instead of seeing a live
			// server on a closed socket.
			srv.stop()
		}
	}

	if conn == nil {
		return
	}
	go func(conn Connection, wait time.Duration, lifecycle *lc.Lifecycle) {
		if lifecycle != nil {
			defer lifecycle.Release()
		}
		// A zero linger resets the TCP socket used by TCP and WS sessions.
		conn.CloseConn(lingerSeconds(wait))
	}(conn, wait, lifecycle)
}

// Close will be invoked by NewSessionCallback(if return error is not nil)
// or (session)handleLoop automatically. It's thread safe.
func (s *session) Close() {
	token := s.sessionToken()
	s.stop()
	if token != "session-closed" {
		log.Infof("%s closed now. its current gr num is %d", token, s.grNum.Load())
	}
}

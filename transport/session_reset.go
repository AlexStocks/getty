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
	"context"
	"sync"
)

import (
	gxcontext "github.com/dubbogo/gost/context"

	perrors "github.com/pkg/errors"
)

import (
	lc "github.com/AlexStocks/getty/transport/internal/lifecycle"
	log "github.com/AlexStocks/getty/util"
)

// sessionResetRun groups pending requests into one cleanup operation. Each
// caller receives its own buffered result, so later resets cannot overwrite it.
type sessionResetRun struct {
	results []chan error // guarded by resetLock
}

// Reset requests cleanup and waits only if no callback of this session is
// active at entry. The count covers all goroutines, not just the caller.
// Later count changes do not change this call's decision to wait. Reset does
// not return failures; the worker logs them. Use TryReset or ResetAsync when
// the caller needs the result before reusing the session. On a UDP_ENDPOINT,
// reset closes the shared packet listener and terminates the endpoint
// (PacketConn reads return net.ErrClosed), so the endpoint cannot be reused.
func (s *session) Reset() {
	async := s.callbackDepth.Load() > 0
	result := s.ResetAsync()
	if !async {
		<-result // The worker logs failures for both synchronous and async callers.
	}
}

// TryReset waits for cleanup unless a callback of this session is active at
// entry, in which case it returns ErrResetDuringCallback without requesting reset.
func (s *session) TryReset() error {
	if s.callbackDepth.Load() > 0 {
		return ErrResetDuringCallback
	}
	return <-s.ResetAsync()
}

// ResetAsync requests cleanup without waiting. Pending requests share one
// worker, but each gets a channel containing its own result (nil on success),
// followed by closure. Callbacks must return without waiting for that result.
// Stop starting new operations before awaiting completion and reusing a session;
// on a UDP_ENDPOINT, reset also stops the endpoint and closes its shared PacketConn.
func (s *session) ResetAsync() <-chan error {
	s.resetLock.Lock()
	defer s.resetLock.Unlock()
	result := make(chan error, 1)
	if s.resetRun != nil {
		s.resetRun.results = append(s.resetRun.results, result)
		return result
	}
	run := &sessionResetRun{results: []chan error{result}}
	s.resetRun = run
	// Close admission before returning to a reentrant callback. The worker
	// still owns blocking cleanup and waits for that callback to return.
	s.lock.RLock()
	generation := s.lifecycle
	s.lock.RUnlock()
	if generation != nil {
		generation.BeginClose()
	}
	go func() {
		var resetErr error
		defer func() {
			if r := recover(); r != nil {
				resetErr = perrors.Errorf("session reset panic: %v", r)
				log.Error(resetErr)
			}
			s.resetLock.Lock()
			for _, result := range run.results {
				result <- resetErr
				close(result)
			}
			s.resetRun = nil
			s.resetLock.Unlock()
		}()
		s.reset()
	}()
	return result
}

var (
	_ AsyncResetter = (*session)(nil)
	_ TryResetter   = (*session)(nil)
)

// reset runs only in the reset worker, never on a callback's goroutine.
func (s *session) reset() {
	s.stop()
	// Close the transport to release blocked reads, including idle codecs and
	// WebSockets whose read loop cannot recover from deadline errors.
	if conn := s.Conn(); conn != nil {
		_ = conn.Close()
	}
	generation := s.stopHeartbeat()
	s.grWG.Wait()
	s.gc()
	if generation != nil {
		// Startup and the read loop have exited and gc has registered its cleanup.
		generation.FinishClose()
		generation.Seal()
		generation.Wait()
	}
	s.packetLock.Lock()
	defer s.packetLock.Unlock()
	// #105: Reset() previously did `*s = session{...}` without holding s.lock,
	// racing with concurrent readers. Reset the fields individually under the
	// lock instead; replacing the whole struct would also copy the mutexes
	// (flagged by `go vet`).
	s.closeCallbackMutex.Lock()
	defer s.closeCallbackMutex.Unlock()
	s.lock.Lock()
	defer s.lock.Unlock()
	s.name = defaultSessionName
	s.endPoint = nil
	s.Connection = nil
	s.listener = nil
	s.reader.Store(nil)
	s.writer = nil
	s.maxMsgLen = 0
	s.maxWriteMsgLen = 0
	s.once = &sync.Once{}
	s.done = make(chan struct{})
	s.period = period
	s.heartbeatTimer = nil
	s.lifecycle = new(lc.Lifecycle)
	s.wait = pendingDuration
	s.attrs = gxcontext.NewValuesContext(context.Background())
	s.grNum.Store(0)
	s.pendingAdmission = false
	s.closeCallback = callbacks{}
}

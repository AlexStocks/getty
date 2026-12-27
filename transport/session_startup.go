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
	"runtime"
)

import (
	perrors "github.com/pkg/errors"
)

import (
	log "github.com/AlexStocks/getty/util"
)

// applyWSReadLimit snapshots the configured limit before the first read.
func applyWSReadLimit(ss Session) {
	s := ss.(*session)
	s.lock.RLock()
	ws, ok := s.Connection.(*gettyWSConn)
	limit := s.maxMsgLen
	s.lock.RUnlock()
	if ok && limit > 0 {
		ws.conn.SetReadLimit(int64(limit))
	}
}

// Client.Close and startup agree on the admission point. Never call a user
// hook or stop the session while holding the client pool lock.
func (s *session) admitStartup(transition func() bool) bool {
	if c, ok := s.endPoint.(*client); ok {
		c.Lock()
		defer c.Unlock()
	}
	if s.endPoint != nil && s.endPoint.IsClosed() {
		s.lifecycle.BeginClose()
		return false
	}
	return transition()
}

// callOnOpen invokes the event listener's OnOpen and turns a panic from the user
// callback into an error. run() executes on the goroutine that accepted (or
// dialed) the session - for a tcp/udp server that is a goroutine this library
// started, where nothing can recover a panic - so an application bug would
// otherwise take the whole process down. handlePackage contains a panic from the
// user's OnMessage the same way.
func (s *session) callOnOpen(listener EventListener) (err error) {
	defer func() {
		if r := recover(); r != nil {
			const size = 64 << 10
			rBuf := make([]byte, size)
			rBuf = rBuf[:runtime.Stack(rBuf, false)]
			err = perrors.Errorf("[OnOpen] panic: err=%v\n%s", r, rBuf)
		}
	}()

	invoke := func() error {
		s.invokeCallback(func() { err = listener.OnOpen(s) })
		return err
	}
	if srv, ok := s.endPoint.(*server); ok && (srv.endPointType == TCP_SERVER || srv.endPointType == UDP_ENDPOINT) {
		err = srv.invokeInitCallback(invoke)
		// Startup still holds grWG here, so Reset cannot replace this lifecycle.
		// Let the read loop own gc; detaching after run would race with its start.
		if srv.IsClosed() {
			s.Close()
		}
		return err
	}
	return invoke()
}

// beginStartup protects initialization from Reset replacing its lifecycle.
// The caller must release grWG when startup (including failure cleanup) ends.
func (s *session) beginStartup() bool {
	s.resetLock.Lock()
	defer s.resetLock.Unlock()
	if s.resetRun != nil {
		return false
	}
	s.grWG.Add(1)
	return true
}

// run opens the session and starts its heartbeat and read loop. Startup itself
// is tracked so reset requests from OnOpen wait for initialization to unwind.
//
// A configuration error rejects the session before OnOpen. A heartbeat
// startup error after OnOpen schedules OnError and OnClose. Both return
// errors to the endpoint. An OnOpen rejection is handled here and returns nil.
func (s *session) run() error {
	if !s.beginStartup() {
		return nil
	}
	defer s.grWG.Done()
	if !s.admitStartup(s.lifecycle.BeginOpen) {
		if s.lifecycle.Stopped() {
			s.stop()
			s.gc()
		}
		return nil
	}
	s.lock.RLock()
	conn, listener, writer, name := s.Connection, s.listener, s.writer, s.name
	s.lock.RUnlock()
	if conn == nil || listener == nil || writer == nil {
		// This may run on a library goroutine. Reject only this session,
		// without formatting user objects or starting a read loop.
		err := fmt.Errorf("session %q: incomplete configuration (connection=%t, listener=%t, writer=%t)", name, conn != nil, listener != nil, writer != nil)
		log.Error(err)
		s.Close()
		s.gc()
		return err
	}

	// call session opened
	s.UpdateActive()
	if err := s.callOnOpen(listener); err != nil {
		log.Errorf("[OnOpen] session %s, error: %#v", s.Stat(), err)
		// An OnOpen error closes the session, but the socket close lives in
		// gc(), which normally runs from the read goroutine's deferred
		// stop/gc pair - and run() returns before that goroutine starts. The
		// accepted connection therefore stayed open for the life of the
		// process. Tear it down the way handlePackage does.
		s.Close()
		s.gc()
		return nil
	}

	if !s.admitStartup(s.lifecycle.Activate) {
		// OnOpen succeeded but closed the session. Pair it with OnClose without
		// starting a timer or reader on a stopped connection.
		s.finishStartup(nil)
		return nil
	}
	if err := s.startHeartbeat(); err != nil {
		// #189: this runs on the accept or connect goroutine, where a panic
		// kills the process. OnOpen has already succeeded, so the session ends
		// the way a started one does: stop, OnError, OnClose, gc, without a
		// read loop. Close now, so the caller sees an inactive session.
		err = perrors.WithMessage(err, "failed to add heartbeat timer")
		log.Errorf("[session.run] session %s: %v, closing it", s.Stat(), err)
		s.Close()
		// PR #206 review: the callbacks must not run on the caller's goroutine.
		// A TCP/UDP server counts that goroutine in server.wg, so a callback
		// calling Server.Close() would wait for itself. Run the teardown on a
		// session goroutine instead, tracked like the read loop, so Reset waits
		// for it. Startup still holds grWG here, so the count never drops to 0.
		s.finishStartup(err)
		return err
	}

	if s.lifecycle.Stopped() {
		s.finishStartup(nil)
		return nil
	}
	s.grNum.Add(1)
	s.grWG.Add(1)
	// start read gr
	go func() {
		defer s.grWG.Done()
		s.handlePackage()
	}()
	return nil
}

// finishStartup hands off teardown before the startup registration is released.
// A terminal callback may call Server.Close and cannot run on the accept worker.
func (s *session) finishStartup(err error) {
	s.grNum.Add(1)
	s.grWG.Add(1)
	go func() { defer s.grWG.Done(); s.shutdown(err) }()
}

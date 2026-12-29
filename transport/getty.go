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
	gxsync "github.com/dubbogo/gost/sync"

	perrors "github.com/pkg/errors"
)

var (
	// ErrResetDuringCallback is returned by TryResetter.TryReset when it is
	// called while any managed callback of the target session is active. Use ResetAsync and
	// observe completion outside the callback instead.
	ErrResetDuringCallback = perrors.New("cannot synchronously reset a session while a callback is active")
	ErrSessionClosed       = perrors.New("session Already Closed")
	ErrSessionBlocked      = perrors.New("session Full Blocked")
	ErrNullPeerAddr        = perrors.New("peer address is nil")
)

// NewSessionCallback will be invoked when server accepts a new client connection or client connects to server successfully.
// If there are too many client connections or u do not want to connect a server again, u can return non-nil error. And
// then getty will close the new session. On a server it runs on a per-connection goroutine, so callbacks for different
// connections may run concurrently; a TLS connection has already completed its handshake when the callback runs.
// Before returning nil, install an event listener and a writer. Missing either rejects the session before OnOpen.
type NewSessionCallback func(Session) error

// Reader is used to unmarshal a complete pkg from buffer
type Reader interface {
	// Read Parse tcp/udp/websocket pkg from buffer and if possible return a complete pkg.
	// When receiving a tcp network streaming segment, there are 4 cases as following:
	// case 1: a error found in the streaming segment;
	// case 2: can not unmarshal a pkg header from the streaming segment;
	// case 3: unmarshal a pkg header but can not unmarshal a pkg from the streaming segment;
	// case 4: just unmarshal a pkg from the streaming segment;
	// case 5: unmarshal more than one pkg from the streaming segment;
	//
	// The return value is (nil, 0, error) as case 1.
	// The return value is (nil, 0, nil) as case 2.
	// The return value is (nil, pkgLen, nil) as case 3.
	// The return value is (pkg, pkgLen, nil) as case 4.
	// The handleTcpPackage may invoke func Read many times as case 5.
	//
	// The input slice is only valid until Read returns. TCP and UDP both reuse
	// the underlying buffer for the next frame, and a task pool can run the
	// OnMessage callback after that reuse. Copy any part of the input, including
	// nested fields, that the returned value still points at. A decoder that
	// already owns its data does not need another copy.
	Read(Session, []byte) (any, int, error)
}

// Writer is used to marshal pkg and write to session
type Writer interface {
	// Write if @Session is udpGettySession, the second parameter is UDPContext.
	Write(Session, any) ([]byte, error)
}

// ReadWriter interface use for handle application packages
type ReadWriter interface {
	Reader
	Writer
}

// EventListener processes session events. Inside a callback, Session.Reset
// schedules the reset and returns; it must not wait for the callback to finish.
// Use an AsyncResetter to observe completion, or a TryResetter to get
// ErrResetDuringCallback while any callback of this session is active.
type EventListener interface {
	// OnOpen invoked when session opened
	// If the return error is not nil, @Session will be closed.
	OnOpen(Session) error

	// OnClose invoked when session closed.
	// Getty recovers and logs panics, then continues resource cleanup.
	OnClose(Session)

	// OnError invoked when got error.
	// Getty recovers and logs panics, then continues OnClose and cleanup.
	OnError(Session, error)

	// OnCron is invoked periodically; its period can be set by
	// (Session).SetCronPeriod. Without a task pool, a heartbeat runs off the
	// timer wheel and skips ticks while its previous run is still active.
	// Callbacks for different sessions may run concurrently, so a shared
	// EventListener must synchronize access to mutable state. Getty recovers
	// and logs panics and closes the faulty session, including when a task
	// pool is configured. A client session may then follow the normal reconnect
	// behavior. Other sessions and timers keep running.
	OnCron(Session)

	// OnMessage invoked when getty received a package. Pls attention that do not handle long time
	// logic processing in this func. You'd better set the package's maximum length.
	// If the message's length is greater than it, u should should return err in
	// Reader{Read} and getty will close this connection soon.
	//
	// If ur logic processing in this func will take a long time, u should start a goroutine
	// pool(like working thread pool in cpp) to handle the processing asynchronously. Or u
	// can do the logic processing in other asynchronous way.
	// !!!In short, ur OnMessage callback func should return asap.
	//
	// If this is a udp event listener, the second parameter type is UDPContext.
	OnMessage(Session, any)
}

// AsyncResetter requests reset without blocking. Each call returns a separate
// buffered channel that receives one error (nil on success) and then closes.
// Concurrent pending requests share cleanup work, but retain their own result.
// Success means managed work, connection cleanup, and field reset have finished.
// Never wait for the result inside a callback of the session being reset.
// On a UDP_ENDPOINT session, reset also stops the endpoint and closes its
// shared PacketConn (subsequent reads return net.ErrClosed).
type AsyncResetter interface {
	ResetAsync() <-chan error
}

// TryResetter reports ErrResetDuringCallback without requesting reset if any
// managed callback of this session is active at entry, regardless of the caller's
// goroutine. Otherwise it waits for reset and returns that operation's result.
// On a UDP_ENDPOINT session, a completed reset also stops the endpoint and
// closes its shared PacketConn (subsequent reads return net.ErrClosed).
type TryResetter interface {
	TryReset() error
}

// EndPoint represents the identity of the client/server
type EndPoint interface {
	// ID get EndPoint ID
	ID() EndPointID
	// EndPointType get endpoint type
	EndPointType() EndPointType
	// RunEventLoop run event loop and serves client request.
	RunEventLoop(newSession NewSessionCallback)
	// IsClosed check the endpoint has been closed
	IsClosed() bool
	// Close closes the endpoint. For servers, see Server for the initialization
	// callback exception to waiting for registered event loops to exit.
	Close()
	// GetTaskPool returns the configured task pool. OnMessage and OnCron dispatch
	// uses AddTaskAlways; a pool does not guarantee a strict concurrency limit.
	// OnOpen, OnError and OnClose are invoked directly.
	GetTaskPool() gxsync.GenericTaskPool
}

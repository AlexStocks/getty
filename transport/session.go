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
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net"
	"runtime"
	"sync"
	"time"
)

import (
	gxbytes "github.com/dubbogo/gost/bytes"
	gxcontext "github.com/dubbogo/gost/context"
	gxtime "github.com/dubbogo/gost/time"

	"github.com/gorilla/websocket"

	perrors "github.com/pkg/errors"

	uatomic "go.uber.org/atomic"
)

import (
	lc "github.com/AlexStocks/getty/transport/internal/lifecycle"
	log "github.com/AlexStocks/getty/util"
)

const (
	maxReadBufLen        = 4 * 1024
	maxUDPReadBufferSize = 64 * 1024
	netIOTimeout         = 1e9      // 1s
	period               = 60 * 1e9 // 1 minute
	pendingDuration      = 3e9
	// MaxWheelTimeSpan 900s, 15 minute
	MaxWheelTimeSpan = 900e9
	maxPacketLen     = 16 * 1024

	defaultTLSHandshakeTimeout = time.Second * 3

	defaultSessionName    = "session"
	defaultTCPSessionName = "tcp-session"
	defaultUDPSessionName = "udp-session"
	defaultWSSessionName  = "ws-session"
	defaultWSSSessionName = "wss-session"
	outputFormat          = "session %s, Read Bytes: %d, Write Bytes: %d, Read Pkgs: %d, Write Pkgs: %d"
)

func udpReadBufferSize(maxMsgLen int32) int {
	if maxMsgLen <= 0 {
		return maxUDPReadBufferSize
	}

	bufferSize := int64(maxMsgLen) + int64(maxReadBufLen)
	if doubledMaxMsgLen := int64(maxMsgLen) * 2; doubledMaxMsgLen < bufferSize {
		bufferSize = doubledMaxMsgLen
	}
	if bufferSize > maxUDPReadBufferSize {
		return maxUDPReadBufferSize
	}
	return int(bufferSize)
}

var defaultTimerWheel *gxtime.TimerWheel

func init() {
	gxtime.InitDefaultTimerWheel()
	defaultTimerWheel = gxtime.GetDefaultTimerWheel()
}

// Session wrap connection between the server and the client
type Session interface {
	Connection
	// Reset closes and clears the session after its managed work finishes.
	// If this session has any active callback when called, Reset schedules
	// cleanup and returns, including calls from other goroutines. Otherwise
	// it waits for completion. Use AsyncResetter to observe completion; never
	// wait for reset inside a callback of the session being reset.
	// For a UDP_ENDPOINT session, Reset also closes the shared PacketConn and
	// stops the endpoint: EndPoint.IsClosed reports true, subsequent PacketConn
	// reads return net.ErrClosed, and the session cannot continue serving that
	// endpoint.
	Reset()
	Conn() net.Conn
	Stat() string
	IsClosed() bool
	// EndPoint get endpoint type
	EndPoint() EndPoint
	SetMaxMsgLen(int)
	SetMaxWriteMsgLen(int)
	SetName(string)
	SetEventListener(EventListener)
	SetPkgHandler(ReadWriter)
	SetReader(Reader)
	SetWriter(Writer)
	SetCronPeriod(int)
	SetWaitTime(time.Duration)
	GetAttribute(any) any
	SetAttribute(any, any)
	RemoveAttribute(any)

	// WritePkg the Writer will invoke this function. Pls attention that if timeout is less than 0, WritePkg will send @pkg asap.
	// for udp session, the first parameter should be UDPContext.
	// totalBytesLength: @pkg stream bytes length after encoding @pkg.
	// sendBytesLength: stream bytes length that sent out successfully.
	// err: maybe it has illegal data, encoding error, or write out system error.
	WritePkg(pkg any, timeout time.Duration) (totalBytesLength int, sendBytesLength int, err error)
	WriteBytes([]byte) (int, error)
	WriteBytesArray(...[]byte) (int, error)
	// Close stops the session. For a UDP_ENDPOINT session, closing the
	// session also closes the shared PacketConn and stops the endpoint so
	// EndPoint.IsClosed reports true and PacketConn reads return net.ErrClosed.
	Close()

	AddCloseCallback(handler, key any, callback CallBackFunc)
	RemoveCloseCallback(handler, key any)
}

// getty base session
type session struct {
	name     string
	endPoint EndPoint

	// net read Write
	Connection

	listener EventListener

	// codec
	reader Reader // @reader should be nil when @conn is a gettyWSConn object.
	writer Writer

	// handle logic
	maxMsgLen      int32 // receive limit enforced by the read path
	maxWriteMsgLen int32 // ws-only limit for one outbound message; 0 means unlimited

	// heartbeat
	period         time.Duration
	heartbeatTimer *gxtime.Timer
	lifecycle      *lc.Lifecycle
	// timerWheel, when set, replaces defaultTimerWheel for the heartbeat.
	// Tests use it to refuse or observe heartbeat timers.
	timerWheel heartbeatTimerWheel

	// done
	wait time.Duration
	once *sync.Once
	done chan struct{}

	// attribute
	attrs *gxcontext.ValuesContext

	// goroutines sync
	grNum      uatomic.Int32
	grWG       sync.WaitGroup
	lock       sync.RWMutex
	packetLock sync.RWMutex
	resetLock  sync.Mutex
	resetRun   *sessionResetRun

	// callbacks
	closeCallback      callbacks
	closeCallbackMutex sync.RWMutex
	callbackDepth      uatomic.Int32
}

// heartbeatTimerWheel is the part of *gxtime.TimerWheel the heartbeat uses.
type heartbeatTimerWheel interface {
	AddTimer(f gxtime.TimerFunc, typ gxtime.TimerType, period time.Duration, arg any) (*gxtime.Timer, error)
}

type heartbeatContext struct {
	session   *session
	lifecycle *lc.Lifecycle
	running   uatomic.Bool
}

func newSession(endPoint EndPoint, conn Connection) *session {
	ss := &session{
		name:     defaultSessionName,
		endPoint: endPoint,

		Connection: conn,

		maxMsgLen: maxReadBufLen,

		period:    period,
		lifecycle: lc.New(),

		once:  &sync.Once{},
		done:  make(chan struct{}),
		wait:  pendingDuration,
		attrs: gxcontext.NewValuesContext(context.Background()),
	}

	ss.Connection.SetSession(ss)
	ss.SetWriteTimeout(netIOTimeout)
	ss.SetReadTimeout(netIOTimeout)

	return ss
}

func newTCPSession(conn net.Conn, endPoint EndPoint) Session {
	c := newGettyTCPConn(conn)
	session := newSession(endPoint, c)
	session.name = defaultTCPSessionName

	return session
}

func newUDPSession(conn *net.UDPConn, endPoint EndPoint) Session {
	c := newGettyUDPConn(conn)
	session := newSession(endPoint, c)
	session.name = defaultUDPSessionName

	return session
}

func newWSSession(conn *websocket.Conn, endPoint EndPoint) Session {
	c := newGettyWSConn(conn)
	session := newSession(endPoint, c)
	session.name = defaultWSSessionName

	return session
}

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
	s.reader = nil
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
	s.closeCallback = callbacks{}
}

// invokeCallback counts active user callbacks across this session. The defer
// restores the count on panic and supports nested and concurrent callbacks.
func (s *session) invokeCallback(f func()) {
	s.callbackDepth.Add(1)
	defer s.callbackDepth.Add(-1)
	f()
}

func (s *session) readerSnapshot() Reader {
	s.lock.RLock()
	reader := s.reader
	s.lock.RUnlock()
	return reader
}

func (s *session) listenerSnapshot() EventListener {
	s.lock.RLock()
	listener := s.listener
	s.lock.RUnlock()
	return listener
}

func (s *session) readPackage(data []byte) (any, int, error) {
	return s.decode(s.readerSnapshot(), data)
}

// decode runs outside the configuration lock so a codec may replace itself.
func (s *session) decode(reader Reader, data []byte) (pkg any, n int, err error) {
	if reader == nil {
		return nil, 0, perrors.New("session reader is nil")
	}
	s.invokeCallback(func() { pkg, n, err = reader.Read(s, data) })
	return
}

func (s *session) Conn() net.Conn {
	// #112: gc()/Reset() nil s.Connection under s.lock, so read it under s.lock
	// too. Only the field access is guarded; the returned net.Conn is immutable
	// after construction (closed via closeOnce), so it stays usable.
	s.lock.RLock()
	conn := s.Connection
	s.lock.RUnlock()
	return netConnOf(conn)
}

// netConnOf unwraps the net.Conn behind a Connection snapshot. The caller is
// responsible for having read the snapshot under s.lock.
func netConnOf(conn Connection) net.Conn {
	if tc, ok := conn.(*gettyTCPConn); ok {
		return tc.conn
	}

	if uc, ok := conn.(*gettyUDPConn); ok {
		return uc.conn
	}

	if wc, ok := conn.(*gettyWSConn); ok {
		return wc.conn.UnderlyingConn()
	}

	return nil
}

func (s *session) EndPoint() EndPoint {
	s.lock.RLock()
	defer s.lock.RUnlock()
	return s.endPoint
}

func (s *session) gettyConn() *gettyConn {
	// #112: same field-snapshot rule as Conn(): gc()/Reset() write s.Connection
	// under s.lock.
	s.lock.RLock()
	conn := s.Connection
	s.lock.RUnlock()
	return gettyConnOf(conn)
}

// gettyConnOf unwraps the *gettyConn behind a Connection snapshot. The caller
// is responsible for having read the snapshot under s.lock; callers that
// already hold a snapshot (WritePkg) must use this instead of gettyConn() to
// avoid a recursive RLock.
func gettyConnOf(conn Connection) *gettyConn {
	if tc, ok := conn.(*gettyTCPConn); ok {
		return &(tc.gettyConn)
	}

	if uc, ok := conn.(*gettyUDPConn); ok {
		return &(uc.gettyConn)
	}

	if wc, ok := conn.(*gettyWSConn); ok {
		return &(wc.gettyConn)
	}

	return nil
}

// Stat get the connect statistic data
func (s *session) Stat() string {
	var conn *gettyConn
	if conn = s.gettyConn(); conn == nil {
		return ""
	}
	return fmt.Sprintf(
		outputFormat,
		s.sessionToken(),
		conn.readBytes.Load(),
		conn.writeBytes.Load(),
		conn.readPkgNum.Load(),
		conn.writePkgNum.Load(),
	)
}

// IsClosed check whether the session has been closed.
func (s *session) IsClosed() bool {
	s.lock.RLock()
	defer s.lock.RUnlock()
	return s.closedLocked()
}

// closedLocked reports whether s.done has been closed. The caller must hold
// s.lock; run() uses it to test-and-install the heartbeat timer atomically
// against stopHeartbeat().
func (s *session) closedLocked() bool {
	select {
	case <-s.done:
		return true

	default:
		return false
	}
}

// SetMaxMsgLen sets the maximum package length accepted by the receive side and
// passed to (EventListener)OnMessage. It does not limit outgoing websocket
// messages; use SetMaxWriteMsgLen for that.
func (s *session) SetMaxMsgLen(length int) {
	s.lock.Lock()
	defer s.lock.Unlock()

	s.maxMsgLen = normalizeMsgLen(length)
}

// SetMaxWriteMsgLen sets the maximum payload length of one outgoing websocket
// message. WebSocket writes are one message per call and gorilla enforces the
// read limit per message, so a caller that knows the peer's limit can reject an
// oversized write locally instead of having the peer fail the connection.
//
// The default is 0 (unlimited), which preserves the behaviour of sessions that
// only configured SetMaxMsgLen. This limit has no effect on tcp or udp
// connections.
func (s *session) SetMaxWriteMsgLen(length int) {
	s.lock.Lock()
	defer s.lock.Unlock()

	s.maxWriteMsgLen = normalizeMsgLen(length)
}

func normalizeMsgLen(length int) int32 {
	switch {
	case length <= 0:
		return 0
	case int64(length) > int64(math.MaxInt32):
		return math.MaxInt32
	default:
		return int32(length)
	}
}

// SetName set session name
func (s *session) SetName(name string) {
	s.lock.Lock()
	defer s.lock.Unlock()

	s.name = name
}

// SetEventListener set event listener
func (s *session) SetEventListener(listener EventListener) {
	s.lock.Lock()
	defer s.lock.Unlock()

	s.listener = listener
}

// SetPkgHandler set package handler
func (s *session) SetPkgHandler(handler ReadWriter) {
	s.lock.Lock()
	defer s.lock.Unlock()

	s.reader = handler
	s.writer = handler
}

func (s *session) SetReader(reader Reader) {
	s.lock.Lock()
	defer s.lock.Unlock()

	s.reader = reader
}

func (s *session) SetWriter(writer Writer) {
	s.lock.Lock()
	defer s.lock.Unlock()

	s.writer = writer
}

// SetCronPeriod period is in millisecond. Websocket session will send ping frame automatically every peroid.
func (s *session) SetCronPeriod(period int) {
	if period < 1 {
		panic("@period < 1")
	}

	s.lock.Lock()
	defer s.lock.Unlock()
	s.period = time.Duration(period) * time.Millisecond
}

// SetWaitTime set maximum wait time when session got error or got exit signal
func (s *session) SetWaitTime(waitTime time.Duration) {
	if waitTime < 1 {
		panic("@wait < 1")
	}

	s.lock.Lock()
	defer s.lock.Unlock()
	s.wait = waitTime
}

// GetAttribute get attribute of key @session:key
func (s *session) GetAttribute(key any) any {
	s.lock.RLock()
	defer s.lock.RUnlock()
	if s.attrs == nil {

		return nil
	}
	ret, flag := s.attrs.Get(key)

	if !flag {
		return nil
	}

	return ret
}

// SetAttribute set attribute of key @session:key
func (s *session) SetAttribute(key any, value any) {
	s.lock.Lock()
	defer s.lock.Unlock()
	if s.attrs != nil {
		s.attrs.Set(key, value)
	}

}

// RemoveAttribute remove attribute of key @session:key
func (s *session) RemoveAttribute(key any) {
	s.lock.Lock()
	defer s.lock.Unlock()
	if s.attrs != nil {
		s.attrs.Delete(key)
	}

}

func (s *session) sessionToken() string {
	s.lock.RLock()
	done := s.done
	conn := s.Connection
	name := s.name
	endPoint := s.endPoint
	s.lock.RUnlock()

	select {
	case <-done:
		return "session-closed"
	default:
	}
	if conn == nil || endPoint == nil {
		return "session-closed"
	}

	return fmt.Sprintf("{%s:%s:%d:%s<->%s}",
		name, endPoint.EndPointType(), conn.ID(), conn.LocalAddr(), conn.RemoteAddr())
}

// WritePkg encodes and sends a package, keeping the encoder and write operation
// in the current lifecycle until both finish so reset cannot clear their state.
func (s *session) WritePkg(pkg any, timeout time.Duration) (pkgBytesLenth int, successCount int, err error) {
	if pkg == nil {
		return 0, 0, fmt.Errorf("@pkg is nil")
	}
	if s.IsClosed() {
		return 0, 0, ErrSessionClosed
	}
	s.lock.RLock()
	lifecycle, writer := s.lifecycle, s.writer
	s.lock.RUnlock()
	if lifecycle == nil || !lifecycle.TryAcquire() {
		return 0, 0, ErrSessionClosed
	}
	defer lifecycle.Release()

	defer func() {
		if r := recover(); r != nil {
			const size = 64 << 10
			rBuf := make([]byte, size)
			rBuf = rBuf[:runtime.Stack(rBuf, false)]
			err = perrors.WithStack(fmt.Errorf("[session.WritePkg] panic session %s: err=%v\n%s", s.sessionToken(), r, rBuf))
			log.Error(err)
		}
	}()

	var pkgBytes []byte
	s.invokeCallback(func() { pkgBytes, err = writer.Write(s, pkg) })
	if err != nil {
		log.Warnf("%s, [session.WritePkg] session.writer.Write(@pkg:%#v) = error:%+v", s.Stat(), pkg, err)
		return len(pkgBytes), 0, perrors.WithStack(err)
	}
	var udpCtxPtr *UDPContext
	if udpCtx, ok := pkg.(UDPContext); ok {
		udpCtxPtr = &udpCtx
	} else if udpCtxP, ok := pkg.(*UDPContext); ok {
		udpCtxPtr = udpCtxP
	}
	if udpCtxPtr != nil {
		udpCtxPtr.Pkg = pkgBytes
		pkg = *udpCtxPtr
	} else {
		pkg = pkgBytes
	}
	if 0 < timeout {
		s.packetLock.Lock()
		defer s.packetLock.Unlock()
	} else {
		s.packetLock.RLock()
		defer s.packetLock.RUnlock()
	}
	// #103: read s.Connection under s.lock to guard against concurrent gc()
	// which sets s.Connection = nil; a bare s.Connection.Send below could
	// otherwise nil-deref. The obtained conn/gc pointers stay valid even if
	// gc() later nils the field, because they reference the underlying obj.
	s.lock.RLock()
	conn := s.Connection
	s.lock.RUnlock()
	// #112: unwrap from the snapshot taken above; calling s.gettyConn() here
	// would take s.lock again.
	gc := gettyConnOf(conn)
	if conn == nil || gc == nil {
		return 0, 0, ErrSessionClosed
	}
	if 0 < timeout {
		// #103: save & restore so a per-call timeout does not permanently
		// rewrite the connection's write deadline for subsequent writes.
		origWriteTimeout := gc.WriteTimeout()
		gc.SetWriteTimeout(timeout)
		defer gc.SetWriteTimeout(origWriteTimeout)
	}
	if _, ok := conn.(*gettyWSConn); ok {
		if err := s.checkWebsocketPayload(len(pkgBytes)); err != nil {
			return len(pkgBytes), 0, perrors.WithStack(err)
		}
	}
	successCount, err = conn.Send(pkg)
	if err != nil {
		log.Warnf("%s, [session.WritePkg] @s.Connection.Write(pkg:%#v) = err:%+v", s.Stat(), pkg, err)
		return len(pkgBytes), successCount, perrors.WithStack(err)
	}
	return len(pkgBytes), successCount, nil
}

// websocketPayloadTooLarge reports whether one websocket write carries more than
// the explicit outbound limit. On ws a write is one message and the peer enforces
// its read limit per message: gorilla answers a message above the limit with
// CloseMessageTooBig and fails the connection, so an oversized payload does not
// arrive truncated, it takes the connection down.
//
// The write limit is deliberately separate from maxMsgLen. maxMsgLen is the
// session's own receive limit and defaults to 4 KiB; reusing it here would make
// a peer that accepts 16 KiB start rejecting 4 KiB+ writes unless the application
// changed an unrelated read setting.
func (s *session) websocketPayloadTooLarge(n int) bool {
	s.lock.RLock()
	limit := s.maxWriteMsgLen
	s.lock.RUnlock()

	return limit > 0 && n > int(limit)
}

// checkWebsocketPayload refuses a websocket payload above the configured
// outbound limit before it is written. The sender is the only side that can stop
// this cheaply: writing it anyway upgrades a size mistake into a connection the
// peer drops, and the error then surfaces far away from the call that caused it.
func (s *session) checkWebsocketPayload(n int) error {
	s.lock.RLock()
	limit := s.maxWriteMsgLen
	s.lock.RUnlock()
	if limit <= 0 || n <= int(limit) {
		return nil
	}

	return perrors.Errorf("websocket payload of %d bytes is above maxWriteMsgLen(%d), and the peer's read limit applies per message, so it would fail the connection",
		n, limit)
}

// WriteBytes writes an encoded package and reports the input bytes confirmed by
// Connection.Send, including a partial write returned with an error. Compressed
// connections retain their codec's count semantics on write or flush failure.
func (s *session) WriteBytes(pkg []byte) (int, error) {
	if s.IsClosed() {
		return 0, ErrSessionClosed
	}

	leftPackageSize, totalSize, writeSize := len(pkg), len(pkg), 0
	if leftPackageSize > maxPacketLen {
		s.packetLock.Lock()
		defer s.packetLock.Unlock()
	} else {
		s.packetLock.RLock()
		defer s.packetLock.RUnlock()
	}

	// #103: guard s.Connection against concurrent gc() nil-ing it.
	s.lock.RLock()
	conn := s.Connection
	s.lock.RUnlock()
	if conn == nil {
		return 0, ErrSessionClosed
	}

	// #128: one gettyWSConn.Send is one whole WS message, so a package bigger
	// than maxPacketLen has to leave in a single Send. Fragmenting it would
	// produce several independent messages, and the peer's reader - which has
	// no cross-message buffering - can never reassemble them. WS itself has no
	// 16 KiB message limit, so the payload goes out as one message.
	if _, ok := conn.(*gettyWSConn); ok {
		if err := s.checkWebsocketPayload(len(pkg)); err != nil {
			return 0, perrors.WithStack(err)
		}
		lg, err := conn.Send(pkg)
		if err != nil {
			return lg, perrors.Wrapf(err, "s.Connection.Write(pkg len:%d)", len(pkg))
		}
		return totalSize, nil
	}

	chunkedTCP := false
	var tcpConn *gettyTCPConn
	if leftPackageSize > maxPacketLen {
		if tc, ok := conn.(*gettyTCPConn); ok {
			tcpConn = tc
			chunkedTCP = true
		}
	}

	sendChunk := func(chunk []byte) (int, error) {
		if chunkedTCP {
			return tcpConn.send(chunk, false)
		}
		return conn.Send(chunk)
	}

	for leftPackageSize > maxPacketLen {
		n, err := sendChunk(pkg[writeSize:(writeSize + maxPacketLen)])
		if err != nil {
			return writeSize + n, perrors.Wrapf(err, "s.Connection.Write(pkg len:%d)", len(pkg))
		}
		leftPackageSize -= maxPacketLen
		writeSize += maxPacketLen
	}

	if leftPackageSize == 0 {
		return writeSize, nil
	}

	n, err := sendChunk(pkg[writeSize:])
	if err != nil {
		return writeSize + n, perrors.Wrapf(err, "s.Connection.Write(pkg len:%d)", len(pkg))
	}
	// Count one logical package only after all chunks succeed. On a mid-loop
	// error, writeBytes already reflects the bytes sent by earlier chunks while
	// writePkgNum intentionally remains unchanged for the incomplete package.
	if chunkedTCP {
		tcpConn.IncWritePkgNum()
	}

	return totalSize, nil
}

// WriteBytesArray writes the given buffers as a batch. On TCP sessions, the
// batch stays contiguous relative to other session writes.
func (s *session) WriteBytesArray(pkgs ...[]byte) (int, error) {
	if s.IsClosed() {
		return 0, ErrSessionClosed
	}
	if len(pkgs) == 1 {
		return s.WriteBytes(pkgs[0])
	}

	// #103: guard s.Connection against concurrent gc() nil-ing it.
	s.lock.RLock()
	conn := s.Connection
	s.lock.RUnlock()
	if conn == nil {
		return 0, ErrSessionClosed
	}
	if _, ok := conn.(*gettyTCPConn); ok {
		s.packetLock.RLock()
		defer s.packetLock.RUnlock()
		// The connection keeps the batch contiguous, using a vector write
		// where available or serializing the writes itself.
		lg, err := conn.Send(pkgs)
		if err != nil {
			// Keep the reported prefix so callers can account for bytes
			// written before the failure.
			return lg, perrors.Wrapf(err, "s.Connection.Write(pkgs num:%d)", len(pkgs))
		}
		return lg, nil
	}

	// #128: on WS every Send is one message, so merging the batch would let the
	// peer's reader decode only the first package and silently drop the rest.
	// Send each package on its own and report the bytes accepted so far when
	// one of the sends fails.
	if _, ok := conn.(*gettyWSConn); ok {
		// #128: the batch must hold the write lock, not the read lock. A ws
		// connection serialises one WriteMessage at a time, not the whole loop,
		// so with a read lock a concurrent Send/WriteBytes could land between
		// two of this batch's messages (A1, B1, A2) and the peer would see a
		// batch it cannot recognise. The TCP connection serializes a full batch
		// with its other writes.
		s.packetLock.Lock()
		defer s.packetLock.Unlock()
		total := 0
		for i := range pkgs {
			if err := s.checkWebsocketPayload(len(pkgs[i])); err != nil {
				// report the packages the batch delivered before the offending
				// one; for the first package the count stays 0
				return total, perrors.WithStack(err)
			}
			lg, err := conn.Send(pkgs[i])
			total += lg
			if err != nil {
				return total, perrors.Wrapf(err, "s.Connection.Write(pkgs num:%d)", len(pkgs))
			}
		}
		return total, nil
	}

	// get len
	var (
		l      int
		wlg    int
		err    error
		length int
		arrp   *[]byte
		arr    []byte
	)
	length = 0
	for i := 0; i < len(pkgs); i++ {
		length += len(pkgs[i])
	}

	// merge the pkgs
	arrp = gxbytes.AcquireBytes(length)
	defer gxbytes.ReleaseBytes(arrp)
	arr = *arrp

	l = 0
	for i := 0; i < len(pkgs); i++ {
		copy(arr[l:], pkgs[i])
		l += len(pkgs[i])
	}

	wlg, err = s.WriteBytes(arr)
	if err != nil {
		// WriteBytes returns the bytes it already wrote, e.g. the fragments
		// that went out before the failing one: keep that count.
		return wlg, perrors.WithStack(err)
	}

	num := len(pkgs) - 1
	for i := 0; i < num; i++ {
		s.IncWritePkgNum()
	}

	return wlg, nil
}

// invokeEventCallback isolates callbacks invoked by cleanup or the timer wheel.
// Each call needs its own recovery: handlePackage's recovery cannot catch a
// second panic raised later in the same defer.
func (s *session) invokeEventCallback(name string, f func()) (panicked bool) {
	completed := false
	defer func() {
		if completed {
			return
		}
		// With GODEBUG=panicnil=1, recover returns nil for panic(nil) even
		// though it still stops the panic. Track completion separately so that
		// such a panic is logged and reported to the caller as well.
		r := recover()
		panicked = true
		const size = 64 << 10
		rBuf := make([]byte, size)
		rBuf = rBuf[:runtime.Stack(rBuf, false)]
		// The pointer identifies the session even after stop has changed
		// its token to session-closed for OnError/OnClose.
		log.Errorf("[session.%s] panic session %p (%s): err=%v\n%s", name, s, s.sessionToken(), r, rBuf)
	}()
	s.invokeCallback(f)
	completed = true
	return false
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
	if ctx.lifecycle.Stopped() {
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
	if ctx.lifecycle.Stopped() {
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
	if ctx.lifecycle.Stopped() {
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
		if s.closedLocked() {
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

// run opens the session and starts its heartbeat and read loop. Startup itself
// is tracked so reset requests from OnOpen wait for initialization to unwind.
//
// run returns an error only when the heartbeat timer could not be installed.
// The session is then already closed, and its OnError and OnClose follow on the
// session's own goroutine. Other startup failures, such as an OnOpen error,
// are handled here and return nil.
func (s *session) run() error {
	if !s.beginStartup() {
		return nil
	}
	defer s.grWG.Done()
	if !s.lifecycle.BeginOpen() {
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
		errStr := fmt.Sprintf("session{name:%s, conn:%#v, listener:%#v, writer:%#v}",
			name, conn, listener, writer)
		log.Error(errStr)
		panic(errStr)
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

	if !s.lifecycle.Activate() {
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

func (s *session) addTask(pkg any) {
	s.lock.RLock()
	lifecycle := s.lifecycle
	endPoint := s.endPoint
	s.lock.RUnlock()

	if endPoint != nil {
		if pool := endPoint.GetTaskPool(); pool != nil {
			pool.AddTaskAlways(func() { s.dispatch(lifecycle, pkg) })
			return
		}
	}
	s.dispatch(lifecycle, pkg)
}

// dispatch always uses the generation captured at submission. Only pooled
// work needs a closure. Listener replacement remains visible until delivery.
func (s *session) dispatch(generation *lc.Lifecycle, pkg any) {
	if generation == nil || !generation.TryAcquire() {
		return
	}
	defer generation.Release()
	listener := s.listenerSnapshot()
	if listener == nil {
		return
	}
	s.invokeCallback(func() { listener.OnMessage(s, pkg) })
	s.IncReadPkgNum()
}

// shutdown ends a session goroutine counted in grNum: it stops the session,
// delivers OnError (when err is set) and OnClose, then detaches resources. It
// runs on that goroutine, which is where OnError and OnClose are delivered.
func (s *session) shutdown(err error) {
	defer s.gc()
	grNum := s.grNum.Add(-1)
	log.Infof("%s, [session.shutdown] gr will exit now, left gr num %d", s.sessionToken(), grNum)
	s.stop()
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

func (s *session) handlePackage() {
	var err error

	defer func() {
		if r := recover(); r != nil {
			const size = 64 << 10
			rBuf := make([]byte, size)
			rBuf = rBuf[:runtime.Stack(rBuf, false)]
			log.Errorf("[session.handlePackage] panic session %s: err=%s\n%s", s.sessionToken(), r, rBuf)
		}
		s.shutdown(err)
	}()

	if _, ok := s.Connection.(*gettyTCPConn); ok {
		if reader := s.readerSnapshot(); reader == nil {
			errStr := fmt.Sprintf("session{name:%s, conn:%#v, reader:%#v}", s.name, s.Connection, reader)
			log.Error(errStr)
			panic(errStr)
		}

		err = s.handleTCPPackage()
	} else if _, ok := s.Connection.(*gettyWSConn); ok {
		err = s.handleWSPackage()
	} else if _, ok := s.Connection.(*gettyUDPConn); ok {
		// #130 item 6: without a reader the datagram loop panics on the first
		// datagram with an obscure nil dereference. Fail with the same
		// configuration error as the TCP branch, naming the real problem.
		if reader := s.readerSnapshot(); reader == nil {
			errStr := fmt.Sprintf("session{name:%s, conn:%#v, reader:%#v}", s.name, s.Connection, reader)
			log.Error(errStr)
			panic(errStr)
		}

		err = s.handleUDPPackage()
	} else {
		panic(fmt.Sprintf("unknown type session{%#v}", s))
	}
}

// handleTCPPackage decodes TCP messages and limits both declared package sizes
// and the unconsumed buffer when the decoder needs more data.
func (s *session) handleTCPPackage() error {
	var (
		ok       bool
		err      error
		netError net.Error
		conn     *gettyTCPConn
		exit     bool
		bufLen   int
		pkgLen   int
		buf      []byte
		pktBuf   *gxbytes.Buffer
		pkg      any
	)

	pktBuf = gxbytes.NewBuffer(nil)

	// A *tls.Conn is already handshaken when it gets here: a server session's
	// handshake runs under WithServerTlsHandshakeTimeout in startSession, and a
	// client's completes inside tls.DialWithDialer. No handshake is retried in
	// the read loop, so there is a single timeout source per side.
	conn = s.Connection.(*gettyTCPConn)
	for {
		if s.IsClosed() {
			err = nil
			// do not handle the left stream in pktBuf and exit asap.
			// it is impossible packing a package by the left stream.
			break
		}

		bufLen = 0
		for {
			// for clause for the network timeout condition check
			// s.conn.SetReadTimeout(time.Now().Add(s.rTimeout))
			buf = pktBuf.WriteNextBegin(maxReadBufLen)
			bufLen, err = conn.recv(buf)
			if err != nil {
				if netError, ok = perrors.Cause(err).(net.Error); ok && netError.Timeout() {
					break
				}
				if perrors.Cause(err) == io.EOF {
					log.Infof("%s, session.conn read EOF, client send over, session exit", s.sessionToken())
					// A peer's graceful shutdown also needs a replacement connection.
					// Client shutdown removes the reconnect attributes separately.
					err = nil
					exit = true
					if bufLen != 0 {
						// Process the bytes returned with EOF below, then exit
						// without issuing another read on the closed stream.
						log.Infof("%s, session.conn read EOF, while the bufLen(%d) is non-zero.", s.sessionToken(), bufLen)
					}
					break
				}
				log.Errorf("%s, [session.conn.read] = error:%+v", s.sessionToken(), perrors.WithStack(err))
				exit = true
			}
			break
		}
		if bufLen != 0 {
			if _, werr := pktBuf.WriteNextEnd(bufLen); werr != nil {
				log.Warnf("%s, pktBuf.WriteNextEnd(%d) error:%+v", s.sessionToken(), bufLen, perrors.WithStack(werr))
			}
			for pktBuf.Len() > 0 {
				// The read loop pins this generation. Close from the previous
				// OnMessage stops decoding, but a peer EOF still delivers final data.
				if s.lifecycle.Stopped() {
					return nil
				}
				pkg, pkgLen, err = s.readPackage(pktBuf.Bytes())
				// SetMaxMsgLen uses the same lock; use one snapshot for both checks.
				s.lock.RLock()
				maxMsgLen := s.maxMsgLen
				s.lock.RUnlock()
				// for case 3/case 4
				if err == nil && maxMsgLen > 0 {
					if pkgLen > int(maxMsgLen) {
						err = perrors.Errorf("pkgLen %d > session max message len %d", pkgLen, maxMsgLen)
					} else if pkg == nil && pktBuf.Len() > int(maxMsgLen) {
						// Only limit the remainder when decoding stalls. A read batch
						// can contain multiple legal messages whose total exceeds the limit.
						err = perrors.Errorf("incomplete package length %d > session max message len %d", pktBuf.Len(), maxMsgLen)
					}
				}
				if err == nil && pkg != nil && (pkgLen <= 0 || pkgLen > pktBuf.Len()) {
					err = perrors.Errorf("invalid package length %d returned by Reader", pkgLen)
				}
				// handle case 1
				if err != nil {
					log.Warnf("%s, [session.handleTCPPackage] = len{%d}, error:%+v",
						s.sessionToken(), pkgLen, perrors.WithStack(err))
					exit = true
					break
				}
				// handle case 2/case 3
				if pkg == nil {
					break
				}
				// handle case 4
				s.UpdateActive()
				s.addTask(pkg)
				pktBuf.Next(pkgLen)
				// continue to handle case 5
			}
		}
		if exit {
			break
		}
	}

	return perrors.WithStack(err)
}

// get package from udp packet
func (s *session) handleUDPPackage() error {
	var (
		ok       bool
		err      error
		netError net.Error
		conn     *gettyUDPConn
		bufLen   int
		bufp     *[]byte
		buf      []byte
		addr     *net.UDPAddr
		pkgLen   int
		pkg      any
	)

	conn = s.Connection.(*gettyUDPConn)
	defer func() {
		if bufp != nil {
			gxbytes.ReleaseBytes(bufp)
		}
	}()
	for !s.IsClosed() {
		// Use one limit snapshot for the read buffer and this datagram's length check.
		s.lock.RLock()
		maxMsgLen := s.maxMsgLen
		s.lock.RUnlock()
		if readBufferSize := udpReadBufferSize(maxMsgLen); len(buf) != readBufferSize {
			if bufp != nil {
				gxbytes.ReleaseBytes(bufp)
			}
			bufp = gxbytes.AcquireBytes(readBufferSize)
			buf = *bufp
		}

		bufLen, addr, err = conn.recv(buf)
		if log.IsDebugEnabled() {
			log.Debugf("conn.read() = bufLen:%d, addr:%#v, err:%+v", bufLen, addr, perrors.WithStack(err))
		}
		if netError, ok = perrors.Cause(err).(net.Error); ok && netError.Timeout() {
			continue
		}
		if err != nil {
			log.Errorf("%s, [session.handleUDPPackage] = len:%d, error:%+v",
				s.sessionToken(), bufLen, perrors.WithStack(err))
			err = perrors.Wrapf(err, "conn.read()")
			break
		}

		if bufLen == 0 {
			log.Errorf("conn.read() = bufLen:%d, addr:%s, err:%+v", bufLen, addr, perrors.WithStack(err))
			continue
		}

		if bufLen == len(connectPingPackage) && bytes.Equal(connectPingPackage, buf[:bufLen]) {
			log.Infof("got %s connectPingPackage", addr)
			continue
		}

		pkg, pkgLen, err = s.readPackage(buf[:bufLen])
		if log.IsDebugEnabled() {
			log.Debugf("s.reader.Read() = pkg:%#v, pkgLen:%d, err:%+v", pkg, pkgLen, perrors.WithStack(err))
		}
		if err == nil && maxMsgLen > 0 && bufLen > int(maxMsgLen) {
			err = perrors.Errorf("Message Too Long, bufLen %d, session max message len %d", bufLen, maxMsgLen)
		}
		if err != nil {
			log.Warnf("%s, [session.handleUDPPackage] = len:%d, error:%+v",
				s.sessionToken(), pkgLen, perrors.WithStack(err))
			continue
		}
		if pkgLen == 0 {
			log.Errorf("s.reader.Read() = pkg:%#v, pkgLen:%d, err:%+v", pkg, pkgLen, perrors.WithStack(err))
			continue
		}

		s.UpdateActive()
		s.addTask(UDPContext{Pkg: pkg, PeerAddr: addr})
	}

	return perrors.WithStack(err)
}

// handleWSPackage receives size-limited WebSocket messages and dispatches them
// directly or through the application's decoder.
func (s *session) handleWSPackage() error {
	var (
		ok           bool
		err          error
		netError     net.Error
		length       int
		conn         *gettyWSConn
		pkg          []byte
		unmarshalPkg any
	)

	conn = s.Connection.(*gettyWSConn)
	for !s.IsClosed() {
		// SetMaxMsgLen writes s.maxMsgLen under s.lock; snapshot it the same
		// way so a concurrent update cannot race with the receive loop. Both
		// the receive limit and the decoder check below use this snapshot.
		s.lock.RLock()
		maxMsgLen := s.maxMsgLen
		s.lock.RUnlock()

		pkg, err = conn.recv(maxMsgLen)
		if netError, ok = perrors.Cause(err).(net.Error); ok && netError.Timeout() {
			continue
		}
		if err != nil {
			log.Warnf("%s, [session.handleWSPackage] = error:%+v",
				s.sessionToken(), perrors.WithStack(err))
			return perrors.WithStack(err)
		}
		s.UpdateActive()
		if reader := s.readerSnapshot(); reader != nil {
			unmarshalPkg, length, err = s.decode(reader, pkg)
			if err == nil && maxMsgLen > 0 && length > int(maxMsgLen) {
				err = perrors.Errorf("Message Too Long, length %d, session max message len %d", length, maxMsgLen)
			}
			if err != nil {
				log.Warnf("%s, [session.handleWSPackage] = len:%d, error:%+v",
					s.sessionToken(), length, perrors.WithStack(err))
				continue
			}

			// #128: a reader that returns (nil, 0, nil) has no complete package
			// in this message yet. Unlike TCP there is no buffered remainder to
			// grow, but the next message may still complete the package, so keep
			// reading instead of handing a nil package to the listener.
			if unmarshalPkg == nil {
				continue
			}

			s.addTask(unmarshalPkg)
		} else {
			s.addTask(pkg)
		}
	}

	return nil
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
	once.Do(func() {
		if generation != nil {
			generation.BeginClose()
		}
		// let read/Write timeout asap
		now := time.Now()
		if conn := s.Conn(); conn != nil {
			if err := conn.SetReadDeadline(now.Add(s.ReadTimeout())); err != nil {
				log.Warnf("failed to set read deadline: %+v", err)
			}
			if err := conn.SetWriteDeadline(now.Add(s.WriteTimeout())); err != nil {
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
		clt, cltFound := s.GetAttribute(sessionClientKey).(*client)
		ignoreReconnect, flagFound := s.GetAttribute(ignoreReconnectKey).(bool)
		if cltFound && flagFound && !ignoreReconnect {
			clt.runReconnectAfterDisconnect()
		}
	})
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

// GetActive return connection's time
func (s *session) GetActive() time.Time {
	if s == nil {
		return launchTime
	}
	s.lock.RLock()
	defer s.lock.RUnlock()
	if s.Connection != nil {
		return s.Connection.GetActive()
	}
	return launchTime
}

// UpdateActive update connection's active time
func (s *session) UpdateActive() {
	if s == nil {
		return
	}
	s.lock.RLock()
	defer s.lock.RUnlock()

	if s.Connection != nil {
		s.Connection.UpdateActive()
	}
}

func (s *session) ID() uint32 {
	if s == nil {
		return 0
	}
	s.lock.RLock()
	defer s.lock.RUnlock()
	if s.Connection != nil {
		return s.Connection.ID()
	}
	return 0
}

func (s *session) LocalAddr() string {
	if s == nil {
		return ""
	}
	s.lock.RLock()
	defer s.lock.RUnlock()
	if s.Connection != nil {
		return s.Connection.LocalAddr()
	}
	return ""
}

func (s *session) RemoteAddr() string {
	if s == nil {
		return ""
	}
	s.lock.RLock()
	defer s.lock.RUnlock()
	if s.Connection != nil {
		return s.Connection.RemoteAddr()
	}
	return ""
}

func (s *session) IncReadPkgNum() {
	if s == nil {
		return
	}
	s.lock.RLock()
	defer s.lock.RUnlock()
	if s.Connection != nil {
		s.Connection.IncReadPkgNum()
	}
}

func (s *session) IncWritePkgNum() {
	if s == nil {
		return
	}
	s.lock.RLock()
	defer s.lock.RUnlock()
	if s.Connection != nil {
		s.Connection.IncWritePkgNum()
	}
}

func (s *session) Send(pkg any) (int, error) {
	if s == nil {
		return 0, nil
	}
	// #131: Send is a public write entry point and must join the same packetLock
	// domain as WriteBytes/WritePkg. Without it, a direct Send can slip between
	// the maxPacketLen-sized fragments of a concurrent WriteBytes (corrupting the
	// peer's byte stream framing) or run inside the temporary write-timeout
	// window that WritePkg(timeout>0) owns via packetLock.Lock.
	// The connection serializes its writes, including TCP batches. The read
	// lock here coordinates Send with the session's exclusive writers.
	s.packetLock.RLock()
	defer s.packetLock.RUnlock()
	// Snapshot the connection under s.lock and release it before conn.Send:
	// gettyUDPConn.Send calls back s.EndPoint(), which takes s.lock.RLock again,
	// and a recursive RLock can deadlock behind a queued writer. This mirrors
	// WriteBytes/WritePkg, which also only hold s.lock for the snapshot.
	s.lock.RLock()
	conn := s.Connection
	s.lock.RUnlock()
	if conn != nil {
		if _, ok := conn.(*gettyWSConn); ok {
			if pkgBytes, ok := pkg.([]byte); ok {
				if err := s.checkWebsocketPayload(len(pkgBytes)); err != nil {
					return 0, perrors.WithStack(err)
				}
			}
		}
		return conn.Send(pkg)
	}
	return 0, nil
}

func (s *session) ReadTimeout() time.Duration {
	if s == nil {
		return time.Duration(0)
	}
	s.lock.RLock()
	defer s.lock.RUnlock()
	if s.Connection != nil {
		return s.Connection.ReadTimeout()
	}
	return time.Duration(0)
}

// WriteTimeout mirrors ReadTimeout. Without it the promoted Connection method
// was called directly, so stop() panicked once gc()/Reset() had nil-ed
// s.Connection (issue #112).
func (s *session) WriteTimeout() time.Duration {
	if s == nil {
		return time.Duration(0)
	}
	s.lock.RLock()
	defer s.lock.RUnlock()
	if s.Connection != nil {
		return s.Connection.WriteTimeout()
	}
	return time.Duration(0)
}

func (s *session) SetSession(ss Session) {
	if s == nil {
		return
	}
	s.lock.RLock()
	if s.Connection != nil {
		s.Connection.SetSession(ss)
	}
	s.lock.RUnlock()
}

func (s *session) SetReadTimeout(rTimeout time.Duration) {
	if s == nil {
		return
	}
	s.lock.RLock()
	defer s.lock.RUnlock()
	if s.Connection != nil {
		s.Connection.SetReadTimeout(rTimeout)
	}
}

func (s *session) SetWriteTimeout(wTimeout time.Duration) {
	if s == nil {
		return
	}
	s.lock.RLock()
	defer s.lock.RUnlock()
	if s.Connection != nil {
		s.Connection.SetWriteTimeout(wTimeout)
	}
}

func (s *session) SetCompressType(c CompressType) {
	if s == nil {
		return
	}
	s.lock.RLock()
	defer s.lock.RUnlock()
	if s.Connection != nil {
		s.Connection.SetCompressType(c)
	}
}

func (s *session) CloseConn(waitSec int) {
	if s == nil {
		return
	}
	s.lock.RLock()
	defer s.lock.RUnlock()
	if s.Connection != nil {
		s.Connection.CloseConn(waitSec)
	}
}

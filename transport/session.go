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
	"fmt"
	"math"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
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
	reader atomic.Pointer[Reader] // immutable snapshot, optional for raw WebSocket messages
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
	grNum            uatomic.Int32
	pendingAdmission bool // under lock, until the client pool owns reconnection
	grWG             sync.WaitGroup
	lock             sync.RWMutex
	packetLock       sync.RWMutex
	resetLock        sync.Mutex
	resetRun         *sessionResetRun

	// callbacks
	closeCallback      callbacks
	closeCallbackMutex sync.RWMutex
	callbackDepth      uatomic.Int32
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

// invokeCallback counts active user callbacks across this session. The defer
// restores the count on panic and supports nested and concurrent callbacks.
func (s *session) invokeCallback(f func()) {
	s.callbackDepth.Add(1)
	defer s.callbackDepth.Add(-1)
	f()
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
// messages; use SetMaxWriteMsgLen for that. WebSocket reads use the limit
// captured at the start of each read. Updates do not interrupt an ongoing read.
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

	s.writer = handler
	s.publishReader(handler)
}

func (s *session) SetReader(reader Reader) {
	s.lock.Lock()
	defer s.lock.Unlock()

	s.publishReader(reader)
}

// Publish the interface as one immutable value. Replacements allocate on the
// configuration path so a decoder can reconfigure itself without a read lock.
func (s *session) publishReader(reader Reader) {
	if reader == nil {
		s.reader.Store(nil)
		return
	}
	s.reader.Store(&reader)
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

// SetWaitTime bounds TCP message draining after peer EOF (default 3s)
// and sets the existing socket linger duration.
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
	if conn == nil || gc == nil || lifecycle.Stopped() {
		return 0, 0, ErrSessionClosed
	}
	if 0 < timeout {
		// Only this packet owns the override. Restoring an earlier default
		// would overwrite a concurrent SetWriteTimeout, even for equal values.
		gc.writeOverride.Store(timeout)
		defer gc.writeOverride.Store(0)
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
	conn, generation := s.Connection, s.lifecycle
	s.lock.RUnlock()
	if conn == nil || generation.Stopped() {
		return 0, ErrSessionClosed
	}

	// #128: one gettyWSConn.Send is one whole WS message, so a package bigger
	// than maxPacketLen has to leave in a single Send. Fragmenting it would
	// produce several independent messages, and the peer's reader - which has
	// no cross-message buffering - can never reassemble them. WS itself has no
	// 16 KiB message limit, so the payload goes out as one message.
	if ws, ok := conn.(*gettyWSConn); ok {
		if err := s.checkWebsocketPayload(len(pkg)); err != nil {
			return 0, perrors.WithStack(err)
		}
		lg, err := ws.sendBytes(pkg)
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
	conn, generation := s.Connection, s.lifecycle
	s.lock.RUnlock()
	if conn == nil {
		return 0, ErrSessionClosed
	}
	if _, ok := conn.(*gettyTCPConn); ok {
		s.packetLock.RLock()
		defer s.packetLock.RUnlock()
		if generation.Stopped() {
			return 0, ErrSessionClosed
		}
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
	if ws, ok := conn.(*gettyWSConn); ok {
		// #128: the batch must hold the write lock, not the read lock. A ws
		// connection serialises one WriteMessage at a time, not the whole loop,
		// so with a read lock a concurrent Send/WriteBytes could land between
		// two of this batch's messages (A1, B1, A2) and the peer would see a
		// batch it cannot recognise. The TCP connection serializes a full batch
		// with its other writes.
		s.packetLock.Lock()
		defer s.packetLock.Unlock()
		if generation.Stopped() {
			return 0, ErrSessionClosed
		}
		total := 0
		for i := range pkgs {
			if err := s.checkWebsocketPayload(len(pkgs[i])); err != nil {
				// report the packages the batch delivered before the offending
				// one; for the first package the count stays 0
				return total, perrors.WithStack(err)
			}
			lg, err := ws.sendBytes(pkgs[i])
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
	conn, generation := s.Connection, s.lifecycle
	s.lock.RUnlock()
	if conn != nil {
		if generation.Stopped() {
			return 0, ErrSessionClosed
		}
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

// stopWriteTimeout keeps a shorter packet timeout in effect while stopping.
// Taking packetLock here would wait for the very write we need to interrupt.
func (s *session) stopWriteTimeout() time.Duration {
	if c := s.gettyConn(); c != nil {
		return min(c.wTimeout.Load(), c.WriteTimeout())
	}
	return s.WriteTimeout()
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
	// Public callers observe the configured default, including during an
	// exclusive packet write. Only the transport uses the effective timeout.
	if c := gettyConnOf(s.Connection); c != nil {
		return c.wTimeout.Load()
	}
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

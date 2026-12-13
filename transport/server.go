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
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	stdlog "log"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

import (
	gxnet "github.com/dubbogo/gost/net"
	gxsync "github.com/dubbogo/gost/sync"

	"github.com/gorilla/websocket"

	perrors "github.com/pkg/errors"

	uatomic "go.uber.org/atomic"
)

import (
	log "github.com/AlexStocks/getty/util"
)

var (
	errSelfConnect        = perrors.New("connect self!")
	errServerClosed       = perrors.New("server closed")
	serverFastFailTimeout = time.Second * 1

	serverID uatomic.Int32
)

// defaultMaxConcurrentStartups is the default number of accepted connections
// a tcp server may be starting up at once.
const defaultMaxConcurrentStartups = 1024

// Server accepts connections and manages its registered event loops.
// Close normally waits for those loops to exit, and for accepted connections
// whose startup is still in progress. While any TCP/UDP session
// NewSessionCallback or OnOpen callback is active, or an accepted TCP connection
// is still completing its TLS handshake, Close
// initiates shutdown without waiting for the loops, even when called by another
// goroutine. Callbacks must return so initialization and loop cleanup can finish;
// call Close again after callbacks finish to wait. This is endpoint-wide activity tracking,
// not detection of the calling goroutine. WS/WSS callbacks run in HTTP handlers
// outside this wait group and retain the normal event-loop wait. Each accepted
// TCP connection completes its TLS handshake and initialization on its own
// goroutine, so a stalled client cannot hold up the next accept and
// NewSessionCallback/OnOpen calls for different connections may run concurrently,
// at most WithServerMaxConcurrentStartups of them at once.
type Server interface {
	EndPoint
}

// StreamServer is like tcp/websocket/wss server
type StreamServer interface {
	Server
	// Listener get the network listener
	Listener() net.Listener
}

// PacketServer is like udp listen endpoint.
// A UDP_ENDPOINT serves all peers over a single session bound to PacketConn;
// when that session closes, fails in OnOpen, or is reset (via Reset,
// ResetAsync, or TryReset), the endpoint stops, IsClosed reports true, and
// subsequent PacketConn reads return net.ErrClosed.
type PacketServer interface {
	Server
	// PacketConn get the network listener
	PacketConn() net.PacketConn
}

type server struct {
	ServerOptions

	// endpoint ID
	endPointID EndPointID

	// net
	pktListener    net.PacketConn
	streamListener net.Listener
	lock           sync.RWMutex // for server
	endPointType   EndPointType
	server         *http.Server // for ws or wss server
	httpConns      map[net.Conn]struct{}
	// wsConns tracks every connection taken over by a WS/WSS handler: nil
	// until the upgrade succeeds, then the upgraded connection.
	wsConns map[net.Conn]*gettyWSConn
	sync.Once
	done chan struct{}
	// doneCtx is canceled together with done, so a TLS handshake or a session
	// startup already under way stops promptly when the server closes.
	doneCtx    context.Context
	doneCancel context.CancelFunc
	wg         sync.WaitGroup
	// startupSem bounds the accepted connections starting up at once: the accept
	// loop takes a slot before Accept and serveAcceptedConn releases it when the
	// startup ends. newServer sizes it from maxConcurrentStartups.
	startupSem chan struct{}
	// initializing counts active TCP/UDP initialization callbacks under lock.
	initializing int
	// rejections bounds logging across concurrent TCP session startups.
	rejections rejectionLogLimiter
}

func (s *server) init(opts ...ServerOption) {
	for _, opt := range opts {
		opt(&(s.ServerOptions))
	}
}

func newServer(t EndPointType, opts ...ServerOption) *server {
	s := &server{
		endPointID:   serverID.Add(1),
		endPointType: t,
		done:         make(chan struct{}),
		rejections:   rejectionLogLimiter{interval: rejectionLogInterval},
	}
	s.doneCtx, s.doneCancel = context.WithCancel(context.Background())
	s.tlsHandshakeTimeout = defaultTLSHandshakeTimeout
	s.maxConcurrentStartups = defaultMaxConcurrentStartups

	if t == WS_SERVER || t == WSS_SERVER {
		s.readHeaderTimeout = 5 * time.Second
		s.idleTimeout = time.Minute
		s.handshakeTimeout = 5 * time.Second
		s.httpConns = make(map[net.Conn]struct{})
		s.wsConns = make(map[net.Conn]*gettyWSConn)
	}

	s.init(opts...)
	s.startupSem = make(chan struct{}, s.maxConcurrentStartups)

	if t != UDP_ENDPOINT && s.sslEnabled && s.tlsConfigBuilder == nil {
		// #125: every endpoint whose listener goes through listenTCP - tcp, ws
		// and wss - builds the listener TLS configuration from this builder when
		// sslEnabled is set, so a missing builder used to kill the process with a
		// nil interface call from inside RunEventLoop/listen(). The udp endpoint
		// never reads sslEnabled and is left alone; ws/wss normally take their
		// certificate from WithWebsocketServerCert/WithWebsocketServerPrivateKey
		// and do not set sslEnabled at all.
		panic(fmt.Sprintf("server type:%s, sslEnabled is true but no tlsConfigBuilder was supplied; use WithServerTlsConfigBuilder, or drop sslEnabled for ws/wss and configure their certificate instead", t))
	}

	if (t == WS_SERVER || t == WSS_SERVER) && s.path == "" {
		// Registering an empty pattern panics inside http.ServeMux, and that
		// registration happens in runWSEventLoop's goroutine, so the process
		// went down with "http: invalid pattern" without naming the option that
		// was missing. Fail where the caller can see it, the way the cert/key
		// check in NewWSSServer does.
		panic(fmt.Sprintf("server type:%s, no websocket path was supplied; use WithWebsocketServerPath", t))
	}

	return s
}

// NewTCPServer builds a tcp server.
func NewTCPServer(opts ...ServerOption) Server {
	return newServer(TCP_SERVER, opts...)
}

// NewUDPEndPoint builds an unconnected udp server.
// It serves all peers through a single session sharing PacketConn; closing
// or resetting that session stops the endpoint and closes PacketConn
// (subsequent reads return net.ErrClosed).
func NewUDPEndPoint(opts ...ServerOption) Server {
	return newServer(UDP_ENDPOINT, opts...)
}

// NewWSServer builds a websocket server.
func NewWSServer(opts ...ServerOption) Server {
	return newServer(WS_SERVER, opts...)
}

// NewWSSServer builds a secure websocket server.
func NewWSSServer(opts ...ServerOption) Server {
	s := newServer(WSS_SERVER, opts...)

	if s.addr == "" || s.cert == "" || s.privateKey == "" {
		panic(fmt.Sprintf("@addr:%s, @cert:%s, @privateKey:%s, @caCert:%s",
			s.addr, s.cert, s.privateKey, s.caCert))
	}

	return s
}

func (s *server) ID() int32 {
	return s.endPointID
}

func (s *server) EndPointType() EndPointType {
	return s.endPointType
}

func (s *server) stop() {
	if s.IsClosed() {
		return
	}
	s.Do(func() {
		close(s.done)
		s.doneCancel()
		s.lock.Lock()
		httpServer := s.server
		s.server = nil
		wsConns := s.wsConns
		s.wsConns = nil
		streamListener := s.streamListener
		pktListener := s.pktListener
		s.lock.Unlock()

		if httpServer != nil {
			s.shutDownHTTPServer(httpServer)
		}
		shutDownWSConns(wsConns)
		if streamListener != nil {
			_ = streamListener.Close()
		}
		if pktListener != nil {
			_ = pktListener.Close()
		}
	})
}

// shutDownHTTPServer also bounds the TLS close_notify writes that net/http
// can perform while shutting down idle connections.
func (s *server) shutDownHTTPServer(httpServer *http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), serverFastFailTimeout)
	defer cancel()
	transportsClosed := make(chan struct{})
	stopClosing := context.AfterFunc(ctx, func() {
		s.closeHTTPConns()
		close(transportsClosed)
	})

	err := httpServer.Shutdown(ctx)
	if !stopClosing() {
		<-transportsClosed
	} else if err != nil {
		s.closeHTTPConns()
	}
	if err != nil {
		log.Errorf("server shutdown error:%v", err)
	}
}

func (s *server) closeHTTPConns() {
	s.lock.Lock()
	conns := s.httpConns
	s.httpConns = nil
	s.lock.Unlock()

	for conn := range conns {
		closeTransport(conn)
	}
}

// shutDownWSConns writes best-effort Close frames under a shared deadline.
// The timer also bounds the wait when another goroutine changes a write deadline.
func shutDownWSConns(wsConns map[net.Conn]*gettyWSConn) {
	if len(wsConns) == 0 {
		return
	}

	deadline := time.Now().Add(serverFastFailTimeout)
	frames := make(chan struct{}, len(wsConns))
	pending := 0
	for _, wsConn := range wsConns {
		if wsConn != nil {
			pending++
			go func() {
				wsConn.writeCloseFrame(deadline)
				frames <- struct{}{}
			}()
		}
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
waitForFrames:
	for range pending {
		select {
		case <-frames:
		case <-timer.C:
			break waitForFrames
		}
	}
	for conn := range wsConns {
		closeTransport(conn)
	}
}

// closeTransport closes the connection without waiting for TLS close_notify.
func closeTransport(conn net.Conn) {
	if tlsConn, ok := conn.(*tls.Conn); ok {
		conn = tlsConn.NetConn()
	}
	_ = conn.Close()
}

func (s *server) GetTaskPool() gxsync.GenericTaskPool {
	return s.tPool
}

func (s *server) IsClosed() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// net.ipv4.tcp_max_syn_backlog
// net.ipv4.tcp_timestamps
// net.ipv4.tcp_tw_recycle
func (s *server) listenTCP() error {
	var (
		err            error
		streamListener net.Listener
		sslConfig      *tls.Config
	)
	if s.IsClosed() {
		return errServerClosed
	}

	if s.sslEnabled {
		sslConfig, err = s.tlsConfigBuilder.BuildTlsConfig()
		if err != nil {
			return perrors.Wrapf(err, "BuildTlsConfig(addr:%s)", s.addr)
		}
		if sslConfig == nil {
			return fmt.Errorf("BuildTlsConfig returned nil config without error for addr:%s", s.addr)
		}
		// Match tls.Listen's validation: tls.NewListener does not check that
		// the config can supply a certificate. Reject it before opening a socket.
		if len(sslConfig.Certificates) == 0 && sslConfig.GetCertificate == nil && sslConfig.GetConfigForClient == nil {
			return fmt.Errorf("tls: neither Certificates, GetCertificate, nor GetConfigForClient set in Config")
		}
	}

	if len(s.addr) == 0 || !strings.Contains(s.addr, ":") {
		streamListener, err = gxnet.ListenOnTCPRandomPort(s.addr)
		if err != nil {
			return perrors.Wrapf(err, "gxnet.ListenOnTCPRandomPort(addr:%s)", s.addr)
		}
	} else {
		streamListener, err = net.Listen("tcp", s.addr)
		if err != nil {
			return perrors.Wrapf(err, "net.Listen(tcp, addr:%s)", s.addr)
		}
	}

	// Apply TLS to both explicit addresses and automatically assigned ports.
	if s.sslEnabled {
		streamListener = tls.NewListener(streamListener, sslConfig)
	}

	return s.publishStreamListener(streamListener)
}

func (s *server) publishStreamListener(streamListener net.Listener) error {
	addr := streamListener.Addr().String()
	s.lock.Lock()
	select {
	case <-s.done:
		s.lock.Unlock()
		_ = streamListener.Close()
		return errServerClosed
	default:
	}
	s.streamListener = streamListener
	s.addr = addr
	s.lock.Unlock()

	return nil
}

func (s *server) listenUDP() error {
	var (
		err         error
		localAddr   *net.UDPAddr
		pktListener *net.UDPConn
	)
	if s.IsClosed() {
		return errServerClosed
	}

	if len(s.addr) == 0 || !strings.Contains(s.addr, ":") {
		pktListener, err = gxnet.ListenOnUDPRandomPort(s.addr)
		if err != nil {
			return perrors.Wrapf(err, "gxnet.ListenOnUDPRandomPort(addr:%s)", s.addr)
		}
	} else {
		localAddr, err = net.ResolveUDPAddr("udp", s.addr)
		if err != nil {
			return perrors.Wrapf(err, "net.ResolveUDPAddr(udp, addr:%s)", s.addr)
		}
		pktListener, err = net.ListenUDP("udp", localAddr)
		if err != nil {
			return perrors.Wrapf(err, "net.ListenUDP((udp, localAddr:%#v)", localAddr)
		}
	}

	return s.publishPacketListener(pktListener)
}

func (s *server) publishPacketListener(pktListener net.PacketConn) error {
	addr := pktListener.LocalAddr().String()
	s.lock.Lock()
	select {
	case <-s.done:
		s.lock.Unlock()
		_ = pktListener.Close()
		return errServerClosed
	default:
	}
	s.pktListener = pktListener
	s.addr = addr
	s.lock.Unlock()

	return nil
}

// Listen announces on the local network address.
func (s *server) listen() error {
	switch s.endPointType {
	case TCP_SERVER, WS_SERVER, WSS_SERVER:
		return perrors.WithStack(s.listenTCP())
	case UDP_ENDPOINT:
		return perrors.WithStack(s.listenUDP())
	}

	return nil
}

// callNewSession invokes the user's NewSessionCallback and turns a panic from it
// into an error. It is called from goroutines this library started - the tcp
// accept loop, the udp endpoint loop, the ws handler and the client's reconnect
// loop - where nothing else recovers a panic, so a bug in application code would
// otherwise kill the whole process instead of closing the one connection it was
// called for. handlePackage already contains a panic from the user's OnMessage
// the same way.
func callNewSession(cb NewSessionCallback, ss Session) (err error) {
	defer func() {
		if r := recover(); r != nil {
			const size = 64 << 10
			rBuf := make([]byte, size)
			rBuf = rBuf[:runtime.Stack(rBuf, false)]
			err = perrors.Errorf("[newSession] panic: err=%v\n%s", r, rBuf)
		}
	}()

	return cb(ss)
}

const rejectionLogInterval = time.Second

// rejectionLogLimiter folds rejections arriving within one interval into the
// next report so log volume is independent of connection rate.
type rejectionLogLimiter struct {
	mu         sync.Mutex
	interval   time.Duration
	next       time.Time
	suppressed int
	total      int
}

func (l *rejectionLogLimiter) allow(now time.Time) (suppressed, total int, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.total++
	if now.Before(l.next) {
		l.suppressed++
		return 0, l.total, false
	}
	suppressed, l.suppressed = l.suppressed, 0
	l.next = now.Add(l.interval)
	return suppressed, l.total, true
}

func (s *server) logStartupRejection(conn net.Conn, stage string, err error) {
	if s.IsClosed() || errors.Is(err, errServerClosed) {
		return
	}
	suppressed, total, ok := s.rejections.allow(time.Now())
	if !ok {
		return
	}

	message := err.Error()
	if lineEnd := strings.IndexByte(message, '\n'); lineEnd >= 0 {
		// Keep the stack in a separate, rate-limited diagnostic.
		log.Debugf("server{%s} rejected connection from %v (%s): %s", s.addr, conn.RemoteAddr(), stage, message)
		message = message[:lineEnd]
	}
	if suppressed == 0 {
		log.Infof("server{%s} rejected connection from %v (%s): %s", s.addr, conn.RemoteAddr(), stage, message)
		return
	}
	log.Infof("server{%s} rejected connection from %v (%s): %s (+%d suppressed, %d total since start)",
		s.addr, conn.RemoteAddr(), stage, message, suppressed, total)
}

// accept accepts a connection, configures its session and runs session startup.
// If initialization fails before run, it closes the accepted connection.
// Session startup handles OnOpen failure and shutdown through its own lifecycle.
// The accept loop does not call this directly: it hands each accepted connection
// to serveAcceptedConn, so a slow client cannot hold up the next accept.
func (s *server) accept(newSession NewSessionCallback) (Session, error) {
	conn, err := s.acceptConn()
	if err != nil {
		return nil, err
	}

	ss, err := s.startSession(newSession, conn)
	if err != nil {
		_ = conn.Close()
		return nil, perrors.WithStack(err)
	}

	return ss, nil
}

// acceptConn accepts one connection and rejects a connection to the server's
// own address.
func (s *server) acceptConn() (net.Conn, error) {
	conn, err := s.streamListener.Accept()
	if err != nil {
		return nil, perrors.WithStack(err)
	}
	if gxnet.IsSameAddr(conn.RemoteAddr(), conn.LocalAddr()) {
		log.Warnf("conn.localAddr{%s} == conn.RemoteAddr{%s}", conn.LocalAddr().String(), conn.RemoteAddr().String())
		// #123: the connection was accepted, so it owns a descriptor. Returning
		// without closing it leaks that fd until the process exits, because the
		// caller just keeps accepting. The client side already closes before it
		// reports errSelfConnect.
		_ = conn.Close()
		return nil, perrors.WithStack(errSelfConnect)
	}

	return conn, nil
}

// startSession completes the TLS handshake and then runs the session's
// initialization callbacks.
//
// #191: tls.Listener.Accept returns a connection whose handshake has not run
// yet, so the first Write in OnOpen triggers it implicitly. At that point only a
// write deadline is armed, and a handshake waits on a read (the ClientHello),
// which the write deadline cannot bound; the read deadline is set by the read
// loop only after OnOpen returns. A client that completed the TCP handshake and
// then stayed silent therefore blocked OnOpen - and the accept loop with it -
// for as long as it stayed connected. Finishing the handshake here, under a
// deadline, means callbacks always run on an established connection.
func (s *server) startSession(newSession NewSessionCallback, conn net.Conn) (Session, error) {
	if tlsConn, ok := conn.(*tls.Conn); ok {
		// The handshake is counted as initialization: a synchronous TLS config
		// hook (GetConfigForClient, GetCertificate) runs on this goroutine and
		// may call Close, which must return instead of waiting for the handshake
		// it is blocking. A handshake started from another goroutine is also
		// interrupted by doneCtx, so the shortened wait does not delay shutdown.
		if err := s.invokeInitCallback(func() error { return s.handshakeSession(tlsConn) }); err != nil {
			s.logStartupRejection(conn, "TLS handshake", err)
			return nil, err
		}
	}

	ss := newTCPSession(conn, s)
	if err := s.initSession(newSession, ss); err != nil {
		s.logStartupRejection(conn, "session initialization", err)
		return nil, err
	}

	return ss, nil
}

// handshakeSession runs the TLS handshake and turns a panic from a TLS config
// hook into a startup error. The hook runs synchronously on this goroutine, and
// Go does not recover it. Before the handshake moved ahead of the session,
// handlePackage's deferred recover contained such a panic; it must keep closing
// one connection instead of terminating the process.
func (s *server) handshakeSession(conn *tls.Conn) (err error) {
	defer func() {
		if r := recover(); r != nil {
			const size = 64 << 10
			rBuf := make([]byte, size)
			rBuf = rBuf[:runtime.Stack(rBuf, false)]
			err = perrors.Errorf("[tlsHandshake] panic: err=%v\n%s", r, rBuf)
		}
	}()

	return s.handshakeTLS(conn)
}

// handshakeTLS bounds a server-side TLS handshake and aborts it when the server
// closes. HandshakeContext closes the connection when it fails.
func (s *server) handshakeTLS(conn *tls.Conn) error {
	ctx, cancel := context.WithTimeout(s.doneCtx, s.tlsHandshakeTimeout)
	defer cancel()
	if err := conn.HandshakeContext(ctx); err != nil {
		return perrors.Wrapf(err, "tls handshake with %s", conn.RemoteAddr())
	}

	return nil
}

// serveAcceptedConn runs a connection's startup on its own goroutine so the
// accept loop keeps accepting. The goroutine is registered in s.wg: Close then
// waits for startup that outlives an initialization callback, while doneCtx
// aborts a handshake still in progress. It takes over the startup slot the
// accept loop acquired and releases it when the startup ends.
func (s *server) serveAcceptedConn(newSession NewSessionCallback, conn net.Conn) {
	s.lock.Lock()
	if s.IsClosed() {
		s.lock.Unlock()
		_ = conn.Close()
		s.releaseStartup()
		return
	}
	// The accept loop itself is registered in s.wg, so this Add cannot race a
	// Wait that has already observed a zero counter.
	s.wg.Add(1)
	s.lock.Unlock()

	go func() {
		defer s.wg.Done()
		defer s.releaseStartup()
		if _, err := s.startSession(newSession, conn); err != nil {
			_ = conn.Close()
		}
	}()
}

// acquireStartup takes a startup slot before the next Accept, so the accept loop
// stops accepting once maxConcurrentStartups connections are still starting
// instead of giving each of them a goroutine and a descriptor. Connections
// arriving meanwhile wait in the listener backlog. It reports false when the
// server closes first.
func (s *server) acquireStartup() bool {
	select {
	case s.startupSem <- struct{}{}:
		return true
	case <-s.done:
		return false
	}
}

// releaseStartup gives a startup slot back to the accept loop.
func (s *server) releaseStartup() {
	<-s.startupSem
}

// invokeInitCallback tracks a callback on an event-loop goroutine, so it can
// close the server without waiting for that same goroutine to exit.
// It is also used by session.callOnOpen for TCP/UDP server sessions.
func (s *server) invokeInitCallback(f func() error) error {
	s.lock.Lock()
	if s.IsClosed() {
		s.lock.Unlock()
		return errServerClosed
	}
	s.initializing++
	s.lock.Unlock()
	defer func() {
		s.lock.Lock()
		s.initializing--
		s.lock.Unlock()
	}()

	return f()
}

// initSession configures and starts a TCP/UDP session, cleaning up the session
// if initialization fails before run. The caller also closes the connection on
// error. Once run starts, its lifecycle handles OnOpen failure and shutdown.
// A heartbeat that run could not start is returned as an error too (#189): the
// session is already closed and finishes on its own goroutine, but the event
// loop must see the failed start (the UDP endpoint has lost its only socket).
func (s *server) initSession(newSession NewSessionCallback, ss Session) error {
	candidate := ss.(*session)
	if !candidate.beginStartup() {
		return ErrSessionClosed
	}
	defer candidate.grWG.Done()

	err := s.invokeInitCallback(func() (err error) {
		candidate.invokeCallback(func() { err = callNewSession(newSession, ss) })
		return err
	})
	// A callback may have closed the server; do not start OnOpen afterwards.
	if err == nil && s.IsClosed() {
		err = errServerClosed
	}
	if err != nil {
		// No read loop owns cleanup yet. Keep startup registered until stop/gc
		// finish, so a close callback requesting Reset cannot replace this session.
		candidate.Close()
		candidate.gc()
		return err
	}
	return candidate.run()
}

// startEventLoop registers one event loop goroutine. RunEventLoop publishes the
// listener first (under s.lock) and only then reaches the run*EventLoop call
// that used to do the wg.Add on its own, so a Close() landing in between closed
// done and returned from wg.Wait() while the counter was still zero - and the
// event loop was registered afterwards anyway. Testing done and doing the Add
// under the same lock makes both atomic with respect to stop(): either the loop
// is registered before stop() closes done (and Wait() then waits for it), or
// the closed server refuses the registration and no goroutine is started.
func (s *server) startEventLoop() bool {
	s.lock.Lock()
	defer s.lock.Unlock()
	select {
	case <-s.done:
		return false
	default:
	}
	s.wg.Add(1)

	return true
}

func (s *server) runTCPEventLoop(newSession NewSessionCallback) {
	if !s.startEventLoop() {
		return
	}
	go func() {
		defer s.wg.Done()
		var delay time.Duration
		for {
			if s.IsClosed() {
				log.Infof("server{%s} stop accepting client connect request.", s.addr)
				return
			}
			if delay != 0 {
				// #130: do not sit out the back-off when the server is closing -
				// Close() waits for this goroutine, and a full delay would also
				// let the loop call Accept once more before checking IsClosed().
				// #189: gxtime.After returns a nil channel when the timer wheel
				// refuses the timer (its action queue is full), and this select
				// would then wait for s.done alone. Use a runtime timer.
				timer := time.NewTimer(delay)
				select {
				case <-s.done:
					timer.Stop()
					return
				case <-timer.C:
				}
			}
			// A startup holds a goroutine and a descriptor until its handshake
			// finishes or times out, so a flood of silent clients would grow both
			// without bound unless the loop stops accepting at the limit.
			if !s.acquireStartup() {
				return
			}
			conn, err := s.acceptConn()
			if err != nil {
				s.releaseStartup()
				if perrors.Cause(err) == errServerClosed {
					return
				}
				// Close() closes the listener, so the Accept error it causes is part
				// of a normal shutdown rather than a failure to report.
				if s.IsClosed() {
					return
				}
				if errors.Is(err, errSelfConnect) {
					// The listener accepted a connection; reset its backoff.
					delay = 0
					continue
				}
				//	Accept timeouts (per https://github.com/golang/go/issues/45729,
				//  Timeout() captures the retryable subset of the old Temporary()) are
				//  retried quietly; every other error - EMFILE/ENFILE from fd exhaustion,
				//  for instance - is reported.
				if netErr, ok := perrors.Cause(err).(net.Error); !ok || !netErr.Timeout() {
					log.Warnf("server{%s}.Accept() = err {%+v}", s.addr, perrors.WithStack(err))
				}
				// #130: any persistent accept error must back off, not only a timeout.
				//  Re-calling Accept at full speed spins the CPU and floods the log
				//  exactly when the process is out of resources.
				if delay == 0 {
					delay = 5 * time.Millisecond
				} else {
					delay *= 2
				}
				if max := 1 * time.Second; delay > max {
					delay = max
				}
				continue
			}
			delay = 0
			s.serveAcceptedConn(newSession, conn)
		}
	}()
}

func (s *server) runUDPEventLoop(newSession NewSessionCallback) {
	if !s.startEventLoop() {
		return
	}
	go func() {
		defer s.wg.Done()
		var (
			err  error
			conn *net.UDPConn
			ss   Session
		)

		conn = s.pktListener.(*net.UDPConn)
		ss = newUDPSession(conn, s)
		if err = s.initSession(newSession, ss); err != nil {
			if perrors.Cause(err) == errServerClosed {
				_ = conn.Close()
				return
			}
			// #125: this runs in a goroutine the library started, so a panic here
			// is unrecoverable and takes the whole process down over a caller
			// error. The TCP accept path logs and keeps serving; do the same.
			// Close callbacks may reset ss concurrently; do not dump its fields.
			log.Errorf("server{%s}.newSession() = err {%s}", s.addr, perrors.WithStack(err))
			// The UDP endpoint serves every peer over this single packet listener;
			// once it is closed nothing can be served anymore. Mark the server
			// closed, otherwise IsClosed() keeps reporting false and callers waiting
			// on it (or expecting Close to have run) never observe the shutdown.
			_ = conn.Close()
			s.stop()
			return
		}
	}()
}

type wsHandler struct {
	http.ServeMux
	server     *server
	newSession NewSessionCallback
	upgrader   websocket.Upgrader
}

type wsServerConnKey struct{}

// trackHTTPConn records the connections still owned by net/http. A hijacked
// connection is already tracked separately by its WebSocket handler.
func (s *server) trackHTTPConn(conn net.Conn, state http.ConnState) {
	switch state {
	case http.StateNew:
		s.lock.Lock()
		tracking := s.httpConns != nil
		if tracking {
			s.httpConns[conn] = struct{}{}
		}
		s.lock.Unlock()
		if !tracking {
			closeTransport(conn)
		}
	case http.StateHijacked, http.StateClosed:
		s.lock.Lock()
		delete(s.httpConns, conn)
		s.lock.Unlock()
	}
}

// trackWSConn 在 HTTP 移交连接前登记它，使服务器也能关闭正在写升级响应的连接。
func (s *server) trackWSConn(conn net.Conn) bool {
	s.lock.Lock()
	defer s.lock.Unlock()
	if s.IsClosed() {
		return false
	}
	s.wsConns[conn] = nil
	return true
}

// attachWSConn records the upgraded connection so shutdown can send it a Close
// frame. A connection the shutdown already took away is left alone.
func (s *server) attachWSConn(transport net.Conn, conn *gettyWSConn) bool {
	s.lock.Lock()
	defer s.lock.Unlock()
	if s.IsClosed() {
		return false
	}
	s.wsConns[transport] = conn
	return true
}

func (s *server) forgetWSConn(conn net.Conn) {
	s.lock.Lock()
	delete(s.wsConns, conn)
	s.lock.Unlock()
}

func newWSHandler(server *server, newSession NewSessionCallback) *wsHandler {
	return &wsHandler{
		server:     server,
		newSession: newSession,
		upgrader: websocket.Upgrader{
			// in default, ReadBufferSize & WriteBufferSize is 4k
			HandshakeTimeout:  server.handshakeTimeout,
			CheckOrigin:       func(_ *http.Request) bool { return true }, // allow connections from any origin
			EnableCompression: true,
		},
	}
}

func (s *wsHandler) serveWSRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		// w.WriteHeader(http.StatusMethodNotAllowed)
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	transport, ok := r.Context().Value(wsServerConnKey{}).(net.Conn)
	if !ok || transport == nil {
		http.Error(w, "WebSocket transport is unavailable", http.StatusInternalServerError)
		return
	}
	if !s.server.trackWSConn(transport) {
		http.Error(w, "HTTP server is closed(code:500-11).", http.StatusInternalServerError)
		log.Warnf("server{%s} stop acceptting client connect request.", s.server.addr)
		return
	}

	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		s.server.forgetWSConn(transport)
		reqPath := ""
		if r.URL != nil {
			reqPath = r.URL.Path
		}
		log.Warnf("upgrader.Upgrade(remoteAddr:%s, path:%q) = error:%+v", r.RemoteAddr, reqPath, err)
		return
	}
	sessionOwnsConn := false
	defer func() {
		if !sessionOwnsConn {
			closeTransport(transport)
			s.server.forgetWSConn(transport)
		}
	}()
	if conn.RemoteAddr().String() == conn.LocalAddr().String() {
		log.Warnf("conn.localAddr{%s} == conn.RemoteAddr{%s}", conn.LocalAddr().String(), conn.RemoteAddr().String())
		return
	}
	ss := newWSSession(conn, s.server).(*session)
	wsConn := ss.Connection.(*gettyWSConn)
	wsConn.server = s.server
	if !s.server.attachWSConn(transport, wsConn) || !ss.beginStartup() {
		return
	}
	defer ss.grWG.Done()
	sessionOwnsConn = true

	ss.invokeCallback(func() { err = callNewSession(s.newSession, ss) })
	if err != nil || s.server.IsClosed() {
		ss.Close()
		ss.gc()
		if err != nil {
			log.Warnf("server{%s}.newSession() = err {%s}", s.server.addr, err)
		}
		return
	}
	if ss.maxMsgLen > 0 {
		conn.SetReadLimit(int64(ss.maxMsgLen))
	}
	// A failed start has already closed the session; it releases the
	// connection on its own goroutine.
	if err := ss.run(); err != nil {
		log.Warnf("server{%s} failed to start websocket session: %v", s.server.addr, err)
	}
}

// gettyErrorLogWriter forwards what an http.Server writes to its ErrorLog to the
// getty logger, so those lines honour SetLogger instead of going to the
// standard logger.
//
// Lines go out at Info level and are capped in size: the default zap logger
// attaches a caller and stacktrace to Warn and above, and a public wss port can
// see many failed handshakes per second, each producing one of these lines.
type gettyErrorLogWriter struct{}

const maxHTTPErrorLogLen = 512

func (gettyErrorLogWriter) Write(p []byte) (int, error) {
	msg := strings.TrimRight(string(p), "\n")
	if len(msg) > maxHTTPErrorLogLen {
		cut := maxHTTPErrorLogLen
		for cut > 0 && !utf8.RuneStart(msg[cut]) {
			cut--
		}
		msg = msg[:cut] + "...(truncated)"
	}
	log.Info(msg)
	return len(p), nil
}

// newHTTPServer builds the http.Server behind a ws or wss server.
func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:     addr,
		Handler:  handler,
		ErrorLog: stdlog.New(gettyErrorLogWriter{}, "", 0),
		// ReadTimeout:    server.HTTPTimeout,
		// WriteTimeout:   server.HTTPTimeout,
	}
}

func (s *server) runWSEventLoop(newSession NewSessionCallback, config *tls.Config) {
	handler := newWSHandler(s, newSession)
	handler.HandleFunc(s.path, handler.serveWSRequest)
	httpServer := newHTTPServer(s.addr, handler)
	httpServer.ReadHeaderTimeout = s.readHeaderTimeout
	httpServer.IdleTimeout = s.idleTimeout
	httpServer.ConnState = s.trackHTTPConn
	httpServer.ConnContext = func(ctx context.Context, conn net.Conn) context.Context {
		return context.WithValue(ctx, wsServerConnKey{}, conn)
	}
	s.lock.Lock()
	if s.IsClosed() {
		s.lock.Unlock()
		return
	}
	listener := s.streamListener
	if config != nil {
		listener = tls.NewListener(listener, config)
	}
	s.server = httpServer
	s.wg.Add(1)
	s.lock.Unlock()
	go func() {
		defer s.wg.Done()
		err := httpServer.Serve(listener)
		if err != nil && !errors.Is(err, http.ErrServerClosed) && !s.IsClosed() {
			log.Errorf("http.server.Serve(addr{%s}) = err:%+v", s.addr, perrors.WithStack(err))
		}
	}()
}

// buildWSSTLSConfig loads the WSS certificates before RunEventLoop opens a
// listener or registers an event loop. Its panics therefore run on the caller's
// goroutine, where the caller can recover without leaking server resources.
func (s *server) buildWSSTLSConfig() *tls.Config {
	var (
		err         error
		certPem     []byte
		certificate tls.Certificate
		certPool    *x509.CertPool
	)

	if certificate, err = tls.LoadX509KeyPair(s.cert, s.privateKey); err != nil {
		panic(fmt.Sprintf("tls.LoadX509KeyPair(certs{%s}, privateKey{%s}) = err:%+v",
			s.cert, s.privateKey, perrors.WithStack(err)))
	}
	config := &tls.Config{
		ClientAuth:   tls.NoClientCert,
		NextProtos:   []string{"http/1.1"},
		Certificates: []tls.Certificate{certificate},
	}

	if s.caCert != "" {
		certPem, err = os.ReadFile(s.caCert)
		if err != nil {
			panic(fmt.Errorf("os.ReadFile(certFile{%s}) = err:%+v", s.caCert, perrors.WithStack(err)))
		}
		certPool = x509.NewCertPool()
		if ok := certPool.AppendCertsFromPEM(certPem); !ok {
			panic(fmt.Sprintf("certPool.AppendCertsFromPEM(certFile{%s}) = false", s.caCert))
		}
		config.ClientCAs = certPool
		config.ClientAuth = tls.RequireAndVerifyClientCert
	}

	return config
}

// RunEventLoop serves client request.
// @newSession: new connection callback
func (s *server) RunEventLoop(newSession NewSessionCallback) {
	if s.IsClosed() {
		return
	}

	var wssConfig *tls.Config
	if s.endPointType == WSS_SERVER {
		wssConfig = s.buildWSSTLSConfig()
	}

	if err := s.listen(); err != nil {
		if perrors.Cause(err) == errServerClosed {
			return
		}
		panic(fmt.Errorf("server.listen() = error:%+v", perrors.WithStack(err)))
	}

	switch s.endPointType {
	case TCP_SERVER:
		s.runTCPEventLoop(newSession)
	case UDP_ENDPOINT:
		s.runUDPEventLoop(newSession)
	case WS_SERVER, WSS_SERVER:
		s.runWSEventLoop(newSession, wssConfig)
	default:
		panic(fmt.Sprintf("illegal server type %s", s.endPointType.String()))
	}
}

func (s *server) Listener() net.Listener {
	s.lock.RLock()
	defer s.lock.RUnlock()
	return s.streamListener
}

func (s *server) PacketConn() net.PacketConn {
	s.lock.RLock()
	defer s.lock.RUnlock()
	return s.pktListener
}

// Close stops accepting connections. It waits for registered event loops unless
// a TCP/UDP initialization callback or a TCP TLS handshake is active; see Server
// for the caller contract.
func (s *server) Close() {
	s.stop()
	s.lock.RLock()
	initializing := s.initializing > 0
	s.lock.RUnlock()
	if !initializing {
		s.wg.Wait()
	}
}

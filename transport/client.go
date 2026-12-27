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
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

import (
	gxnet "github.com/dubbogo/gost/net"
	gxsync "github.com/dubbogo/gost/sync"

	"github.com/gorilla/websocket"

	perrors "github.com/pkg/errors"
)

import (
	lc "github.com/AlexStocks/getty/transport/internal/lifecycle"
	log "github.com/AlexStocks/getty/util"
)

const (
	defaultReconnectInterval    = 3e8 // 300ms
	connectInterval             = 5e8 // 500ms
	connectTimeout              = 3e9
	defaultMaxReconnectAttempts = 50
	maxBackOffTimes             = 10
)

var (
	sessionClientKey   = "session-client-owner"
	connectPingPackage = []byte("connect-ping")

	clientID           = EndPointID(0)
	ignoreReconnectKey = "ignore-reconnect"
)

type Client interface {
	EndPoint
}

type client struct {
	ClientOptions

	// endpoint ID
	endPointID EndPointID

	// net
	sync.Mutex
	endPointType EndPointType

	newSession NewSessionCallback
	ssMap      map[Session]struct{}
	udpProbe   *net.UDPConn // single-flight reconnect owns at most one outstanding probe

	// reconnectDone is the running loop's completion channel (nil while idle);
	// reconnectPending records triggers that arrived while a loop runs, to be
	// served by it, keeping reconnect triggers single-flight.
	reconnectDone    chan struct{}
	reconnectPending bool
	// A disconnect delay survives worker completion so a successful but
	// short-lived connection cannot start a fresh, unthrottled reconnect pass.
	reconnectAfter time.Time
	lastConnect    time.Time

	sync.Once
	done chan struct{}
}

func (c *client) init(opts ...ClientOption) {
	for _, opt := range opts {
		opt(&(c.ClientOptions))
	}
}

func newClient(t EndPointType, opts ...ClientOption) *client {
	c := &client{
		endPointID:   atomic.AddInt32(&clientID, 1),
		endPointType: t,
		done:         make(chan struct{}),
	}

	c.init(opts...)

	if c.number <= 0 || c.addr == "" {
		panic(fmt.Sprintf("client type:%s, @connNum:%d, @serverAddr:%s", t, c.number, c.addr))
	}
	if t == TCP_CLIENT && c.sslEnabled && c.tlsConfigBuilder == nil {
		// #125: dialTCP is the only dial that reads sslEnabled - dialWSS takes its
		// trust collection from WithRootCertificateFile and dialWS/dialUDP have no
		// TLS at all - so the check covers exactly the combination that would
		// reach the nil builder from inside the reconnect goroutine and kill the
		// process there. Failing here instead keeps a ws/wss/udp configuration
		// that always worked working.
		panic(fmt.Sprintf("client type:%s, sslEnabled is true but no tlsConfigBuilder was supplied; use WithClientTlsConfigBuilder", t))
	}

	c.ssMap = make(map[Session]struct{}, c.number)

	return c
}

// NewTCPClient builds a tcp client.
func NewTCPClient(opts ...ClientOption) Client {
	return newClient(TCP_CLIENT, opts...)
}

// NewUDPClient builds a connected udp client
func NewUDPClient(opts ...ClientOption) Client {
	return newClient(UDP_CLIENT, opts...)
}

// NewWSClient builds a ws client.
func NewWSClient(opts ...ClientOption) Client {
	c := newClient(WS_CLIENT, opts...)

	if !strings.HasPrefix(c.addr, "ws://") {
		panic(fmt.Sprintf("the prefix @serverAddr:%s is not ws://", c.addr))
	}

	return c
}

// NewWSSClient function builds a wss client.
func NewWSSClient(opts ...ClientOption) Client {
	c := newClient(WSS_CLIENT, opts...)

	if c.cert == "" {
		panic(fmt.Sprintf("@cert:%s", c.cert))
	}
	if !strings.HasPrefix(c.addr, "wss://") {
		panic(fmt.Sprintf("the prefix @serverAddr:%s is not wss://", c.addr))
	}

	return c
}

func (c *client) ID() EndPointID {
	return c.endPointID
}

func (c *client) EndPointType() EndPointType {
	return c.endPointType
}

func (c *client) dialTCP() Session {
	var (
		err  error
		conn net.Conn
	)

	// #106: this function performs a SINGLE dial attempt and returns nil on
	// failure. The bounded retry/back-off is owned by reConnect() (which
	// honors maxReconnectAttempts). Previously dialTCP had an unbounded
	// for{} loop here that never returned on failure, making
	// WithReconnectAttempts a no-op and hanging clients/tests forever when
	// the target was unreachable.
	if c.IsClosed() {
		return nil
	}
	if c.sslEnabled {
		// #101: guard against a TLS config builder that returns (nil, nil);
		// previously a nil config with nil err fell through and the nil conn
		// was dereferenced below (conn.RemoteAddr) -> panic.
		sslConfig, buildTlsConfErr := c.tlsConfigBuilder.BuildTlsConfig()
		if buildTlsConfErr != nil {
			err = buildTlsConfErr
		} else if sslConfig == nil {
			err = fmt.Errorf("tlsConfigBuilder returned nil config without error")
		} else {
			d := &net.Dialer{Timeout: connectTimeout}
			conn, err = tls.DialWithDialer(d, "tcp", c.addr, sslConfig)
		}
	} else {
		conn, err = net.DialTimeout("tcp", c.addr, connectTimeout)
	}
	if err == nil && gxnet.IsSameAddr(conn.RemoteAddr(), conn.LocalAddr()) {
		_ = conn.Close()
		err = errSelfConnect
	}
	if err == nil {
		return newTCPSession(conn, c)
	}

	log.Infof("net.DialTimeout(addr:%s, timeout:%v) = error:%+v", c.addr, connectTimeout, perrors.WithStack(err))
	return nil
}

func (c *client) dialUDP() Session {
	var (
		err       error
		conn      *net.UDPConn
		localAddr *net.UDPAddr
		peerAddr  *net.UDPAddr
		length    int
		buf       [128]byte
	)

	// #106: single attempt; reConnect() owns bounded retry/back-off.
	if c.IsClosed() {
		return nil
	}
	localAddr = &net.UDPAddr{IP: net.IPv4zero, Port: 0}
	peerAddr, err = net.ResolveUDPAddr("udp", c.addr)
	if err != nil {
		// #130: do not swallow the resolution error. Passing a nil peerAddr to
		// DialUDP reports a misleading "missing address" instead, leaving the real
		// cause (a malformed or unresolvable server address) invisible forever.
		log.Warnf("net.ResolveUDPAddr(udp, addr:%s) = error:%+v", c.addr, perrors.WithStack(err))
		return nil
	}
	conn, err = net.DialUDP("udp", localAddr, peerAddr)
	if err == nil && gxnet.IsSameAddr(conn.RemoteAddr(), conn.LocalAddr()) {
		_ = conn.Close()
		err = errSelfConnect
	}
	if err != nil {
		// #104: the format string referenced a timeout verb but no argument
		// was supplied; UDP dial has no timeout, so drop the verb.
		log.Warnf("net.DialUDP(addr:%s) = error:%+v", c.addr, perrors.WithStack(err))
		return nil
	}

	// Register before sending so Close can interrupt a silent peer. Never
	// hold the client lock across a socket operation.
	c.Lock()
	if c.IsClosed() {
		c.Unlock()
		_ = conn.Close()
		return nil
	}
	c.udpProbe = conn
	c.Unlock()
	defer func() {
		c.Lock()
		c.udpProbe = nil
		c.Unlock()
	}()

	// Getty endpoints acknowledge with an empty datagram. Older peers stay
	// silent, so preserve the original timeout and asynchronous error checks.
	if err := conn.SetWriteDeadline(time.Now().Add(1e9)); err != nil {
		log.Warnf("failed to set write deadline: %+v", err)
	}
	if length, err = conn.Write(connectPingPackage[:]); err != nil {
		_ = conn.Close()
		log.Warnf("conn.Write(%s) = {length:%d, err:%+v}", string(connectPingPackage), length, perrors.WithStack(err))
		return nil
	}
	if err := conn.SetReadDeadline(time.Now().Add(1e9)); err != nil {
		log.Warnf("failed to set read deadline: %+v", err)
	}
	length, err = conn.Read(buf[:])
	if netErr, ok := perrors.Cause(err).(net.Error); ok && netErr.Timeout() {
		err = nil
	}
	if err != nil || c.IsClosed() {
		log.Infof("conn{%#v}.Read() = {length:%d, err:%+v}", conn, length, perrors.WithStack(err))
		_ = conn.Close()
		return nil
	}
	return newUDPSession(conn, c)
}

func (c *client) dialWS() Session {
	var (
		err    error
		dialer websocket.Dialer
		conn   *websocket.Conn
		ss     Session
	)

	// #106: single attempt; reConnect() owns bounded retry/back-off.
	if c.IsClosed() {
		return nil
	}
	dialer.EnableCompression = true
	// #125: a zero-value websocket.Dialer derives no deadline of its own, so a
	// peer that completes the tcp handshake and then stops answering - a hung
	// load balancer, a half-dead process - left the dial blocked forever: the
	// reconnect loop could not back off, RunEventLoop never returned and Close()
	// could not interrupt it. Bound the upgrade handshake like dialTCP bounds
	// the tcp dial.
	dialer.HandshakeTimeout = connectTimeout
	conn, _, err = dialer.Dial(c.addr, nil)
	if err == nil && gxnet.IsSameAddr(conn.RemoteAddr(), conn.LocalAddr()) {
		_ = conn.Close()
		err = errSelfConnect
	}
	if err == nil {
		ss = newWSSession(conn, c)

		return ss
	}

	log.Infof("websocket.dialer.Dial(addr:%s) = error:%+v", c.addr, perrors.WithStack(err))
	return nil
}

func (c *client) buildWSSClientTLSConfig() (*tls.Config, error) {
	config := &tls.Config{MinVersion: tls.VersionTLS12}
	if c.cert == "" {
		return config, nil
	}

	certPEM, err := os.ReadFile(c.cert)
	if err != nil {
		return nil, perrors.Wrapf(err, "os.ReadFile(cert:%s)", c.cert)
	}
	certPool := x509.NewCertPool()
	if !certPool.AppendCertsFromPEM(certPEM) {
		return nil, fmt.Errorf("failed to parse root certificate: %s", c.cert)
	}
	config.RootCAs = certPool
	return config, nil
}

func (c *client) dialWSS() Session {
	var (
		err    error
		config *tls.Config
		dialer websocket.Dialer
		conn   *websocket.Conn
		ss     Session
	)

	// #106: single attempt; reConnect() owns bounded retry/back-off.
	if c.IsClosed() {
		return nil
	}
	dialer.EnableCompression = true

	config, err = c.buildWSSClientTLSConfig()
	if err != nil {
		log.Errorf("build WSS client TLS config = error:%+v", perrors.WithStack(err))
		return nil
	}

	dialer.TLSClientConfig = config
	// #125: same as dialWS - without HandshakeTimeout the upgrade response (and
	// the tls handshake that precedes it) has no deadline, so this dial can hang
	// past Close().
	dialer.HandshakeTimeout = connectTimeout
	conn, _, err = dialer.Dial(c.addr, nil)
	if err == nil && gxnet.IsSameAddr(conn.RemoteAddr(), conn.LocalAddr()) {
		_ = conn.Close()
		err = errSelfConnect
	}
	if err == nil {
		ss = newWSSession(conn, c)
		ss.SetName(defaultWSSSessionName)

		return ss
	}

	log.Infof("websocket.dialer.Dial(addr:%s) = error:%+v", c.addr, perrors.WithStack(err))
	return nil
}

func (c *client) dial() Session {
	switch c.endPointType {
	case TCP_CLIENT:
		return c.dialTCP()
	case UDP_CLIENT:
		return c.dialUDP()
	case WS_CLIENT:
		return c.dialWS()
	case WSS_CLIENT:
		return c.dialWSS()
	}

	return nil
}

func (c *client) GetTaskPool() gxsync.GenericTaskPool {
	return c.tPool
}

// clientSessionActive reads one lifecycle snapshot: Reset installs an open done
// channel after clearing Connection, but that empty session cannot occupy a slot.
func clientSessionActive(ss Session) bool {
	s := ss.(*session)
	s.lock.RLock()
	defer s.lock.RUnlock()
	return s.Connection != nil && s.lifecycle.State() == lc.Active
}

// activeCountLocked also removes sessions that are draining, closed or
// detached. The caller holds the client lock.
func (c *client) activeCountLocked() int {
	for s := range c.ssMap {
		if !clientSessionActive(s) {
			delete(c.ssMap, s)
		}
	}
	return len(c.ssMap)
}

func (c *client) sessionNum() int {
	c.Lock()
	defer c.Unlock()
	return c.activeCountLocked()
}

// Map size bounds the number of active sessions from above. During a
// successful fill, only the final capacity check needs to inspect sessions.
func (c *client) poolFullLocked() bool {
	return len(c.ssMap) >= c.number && c.activeCountLocked() >= c.number
}

func (c *client) poolFull() bool {
	c.Lock()
	defer c.Unlock()
	return c.poolFullLocked()
}

func (c *client) connect() bool {
	var (
		err error
		ss  Session
	)

	ss = c.dial()
	if ss == nil {
		// client has been closed
		return false
	}
	c.Lock()
	newSession := c.newSession
	// Record the successful dial before run starts its reader: an immediate
	// peer close must be throttled even if the session never reaches the pool.
	c.lastConnect = time.Now()
	c.Unlock()
	candidate := ss.(*session)
	// Set before publishing the fresh session to any callback. The current
	// attempt owns failures until the pool accepts this candidate (#193).
	candidate.pendingAdmission = true
	if !candidate.beginStartup() {
		return false
	}
	defer candidate.grWG.Done()
	if !c.IsClosed() {
		candidate.invokeCallback(func() { err = callNewSession(newSession, ss) })
	}
	if err == nil && !c.IsClosed() && !candidate.lifecycle.Stopped() {
		// NewSessionCallback is the documented place to ask for a bigger
		// maxMsgLen, and gorilla's read limit can only change before the first
		// read, so it has to be applied here and not while dialing - doing it
		// there left a websocket client stuck with the 4KB default no matter
		// what the callback asked for. The server already applies it after its
		// own newSession call.
		applyWSReadLimit(ss)
		// Set the reconnect attributes before run(): session.stop() decides
		// whether to reconnect from these attributes, so a connection that
		// dies right after run() must already carry them, otherwise the
		// reconnect is silently skipped and the pool stays short by one
		// (AlexStocks/getty issue #121 defect 3).
		ss.SetAttribute(sessionClientKey, c)
		ss.SetAttribute(ignoreReconnectKey, false)
		_ = candidate.run()
		return c.registerCandidate(candidate)
	}
	// The candidate has no read loop yet. Keep it registered until all
	// callbacks and transport cleanup have been handed off to this generation.
	candidate.Close()
	candidate.gc()
	return false
}

// registerCandidate transfers reconnect ownership exactly once. stop takes
// the session read lock while marking Closing, so a disconnect either fails
// the current attempt or schedules a replacement, never both.
func (c *client) registerCandidate(s *session) bool {
	c.Lock()
	// #130: recheck under the insertion lock even after a successful dial.
	full := c.poolFullLocked()
	s.lock.Lock()
	active := s.Connection != nil && s.lifecycle.State() == lc.Active
	accepted := active && c.ssMap != nil && !full
	if accepted {
		s.pendingAdmission = false
		c.ssMap[s] = struct{}{}
	}
	s.lock.Unlock()
	closed := c.ssMap == nil
	c.Unlock()
	if !accepted {
		s.RemoveAttribute(sessionClientKey)
		s.RemoveAttribute(ignoreReconnectKey)
		// A peer can send FIN before insertion. Its reader owns graceful
		// delivery. Force close only a surplus live socket or a stopped client.
		if active || closed {
			s.Close()
		}
	}
	return accepted
}

// there are two methods to keep connection pool. the first approach is like
// redigo's lazy connection pool(https://github.com/gomodule/redigo/blob/master/redis/pool.go:),
// in which you should apply testOnBorrow to check alive of the connection.
// the second way is as follows. @RunEventLoop detects the aliveness of the connection
// in regular time interval.
// the active method maybe overburden the cpu slightly.
// however, you can get a active tcp connection very quickly.
func (c *client) RunEventLoop(newSession NewSessionCallback) {
	c.Lock()
	c.newSession = newSession
	c.Unlock()
	<-c.runReconnect()
}

// runReconnectAfterDisconnect makes a short-lived stream connection consume one
// reconnect interval. A connection that lived longer can reconnect immediately.
// Initial pool filling and the failed-dial attempt budget remain unchanged.
func (c *client) runReconnectAfterDisconnect() {
	c.Lock()
	if c.endPointType == TCP_CLIENT || c.endPointType == WS_CLIENT || c.endPointType == WSS_CLIENT {
		interval := time.Duration(c.reconnectInterval)
		if interval == 0 {
			interval = defaultReconnectInterval
		}
		c.reconnectAfter = c.lastConnect.Add(interval)
	}
	c.Unlock()
	c.runReconnect()
}

func (c *client) waitReconnect() bool {
	for {
		c.Lock()
		delay := time.Until(c.reconnectAfter)
		c.Unlock()
		if delay <= 0 {
			return !c.IsClosed()
		}
		timer := time.NewTimer(delay)
		select {
		case <-c.done:
			timer.Stop()
			return false
		case <-timer.C:
		}
		// Another disconnect may have moved the deadline while we waited.
	}
}

// runReconnect triggers a reconnect pass and returns the channel of the loop
// serving it; while a loop is active, further triggers are coalesced into it
// (single-flight). After the client is closed the returned channel closes
// immediately and no loop is started.
func (c *client) runReconnect() <-chan struct{} {
	c.Lock()
	select {
	case <-c.done:
		c.Unlock()
		done := make(chan struct{})
		close(done)
		return done
	default:
	}

	if c.reconnectDone != nil {
		c.reconnectPending = true
		done := c.reconnectDone
		c.Unlock()
		return done
	}

	done := make(chan struct{})
	c.reconnectDone = done
	c.reconnectPending = true
	c.Unlock()

	go func() {
		defer close(done)
		for {
			c.Lock()
			select {
			case <-c.done:
				c.reconnectDone = nil
				c.reconnectPending = false
				c.Unlock()
				return
			default:
			}
			if !c.reconnectPending {
				c.reconnectDone = nil
				c.Unlock()
				return
			}
			c.reconnectPending = false
			c.Unlock()

			c.reConnect()
		}
	}()
	return done
}

// a for-loop connect to make sure the connection pool is valid
func (c *client) reConnect() {
	var reconnectAttempts int
	reconnectInterval := c.reconnectInterval
	if reconnectInterval == 0 {
		reconnectInterval = defaultReconnectInterval
	}
	maxReconnectAttempts := c.maxReconnectAttempts
	if maxReconnectAttempts == 0 {
		maxReconnectAttempts = defaultMaxReconnectAttempts
	}
	for reconnectAttempts < maxReconnectAttempts {
		if c.IsClosed() {
			log.Warnf("client{peer:%s} goroutine exit now.", c.addr)
			return
		}

		if c.poolFull() {
			return
		}
		if !c.waitReconnect() {
			return
		}
		if c.connect() {
			reconnectAttempts = 0
			continue
		}
		reconnectAttempts++
		// Reclaim stale entries even if a failed fill never reaches capacity.
		if c.IsClosed() || c.sessionNum() >= c.number || reconnectAttempts >= maxReconnectAttempts {
			return
		}

		backOffTimes := reconnectAttempts
		if maxBackOffTimes < backOffTimes {
			backOffTimes = maxBackOffTimes
		}
		backoff := time.Duration(int64(backOffTimes) * int64(reconnectInterval))
		// #189: gxtime.After returns a nil channel when the timer wheel refuses
		// the timer (its action queue is full), and this select would then wait
		// for c.done alone, leaving the pool short. Use a runtime timer.
		timer := time.NewTimer(backoff)
		select {
		case <-c.done:
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (c *client) stop() {
	c.Do(func() {
		c.Lock()
		close(c.done)
		probe := c.udpProbe
		sessions := c.ssMap
		c.ssMap = nil
		c.Unlock()
		if probe != nil {
			_ = probe.Close()
		}

		for ss := range sessions {
			c.closeMember(ss.(*session))
		}
	})
}

// A partially filled map can still contain reset sessions. Pin a live
// generation through Close so Reset cannot replace it after the check.
// Draining sessions still belong to this client and must be interrupted.
func (c *client) closeMember(s *session) {
	s.lock.RLock()
	owner, generation, once := s.endPoint, s.lifecycle, s.once
	s.lock.RUnlock()
	if owner != c {
		return
	}
	if !generation.TryAcquire() {
		// ResetAsync has closed admission but its worker may not have run yet.
		s.stopGeneration(once, generation)
		return
	}
	defer generation.Release()
	s.RemoveAttribute(sessionClientKey)
	s.RemoveAttribute(ignoreReconnectKey)
	s.Close()
}

func (c *client) IsClosed() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// Close stops the client without waiting for the reconnect loop, which exits
// on its own once it observes the closed done channel. Waiting would deadlock
// whenever Close is invoked from inside a reconnect pass (NewSessionCallback
// runs there).
func (c *client) Close() {
	c.stop()
}

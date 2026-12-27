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
	"crypto/tls"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

import (
	"github.com/gorilla/websocket"

	"github.com/stretchr/testify/assert"
)

import (
	logutil "github.com/AlexStocks/getty/util"
)

type PackageHandler struct{}

var errTestTLSConfig = errors.New("test TLS config failure")

func TestWebSocketClientReconnectsAfterShortLivedConnection(t *testing.T) {
	for _, secure := range []bool{false, true} {
		name := "ws"
		if secure {
			name = "wss"
		}
		t.Run(name, func(t *testing.T) {
			var connections atomic.Int32
			upgrader := websocket.Upgrader{}
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				connections.Add(1)
				time.Sleep(10 * time.Millisecond)
				_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
				_ = conn.Close()
			}))
			if secure {
				server.StartTLS()
			} else {
				server.Start()
			}
			t.Cleanup(server.Close)

			const interval = 100 * time.Millisecond
			options := []ClientOption{
				WithConnectionNumber(1),
				WithReconnectInterval(int(interval)),
			}
			var clt Client
			if secure {
				cert := filepath.Join(t.TempDir(), "server.crt")
				certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
				if err := os.WriteFile(cert, certificate, 0o600); err != nil {
					t.Fatal(err)
				}
				options = append(options, WithServerAddress("wss"+strings.TrimPrefix(server.URL, "https")), WithRootCertificateFile(cert))
				clt = NewWSSClient(options...)
			} else {
				options = append(options, WithServerAddress("ws"+strings.TrimPrefix(server.URL, "http")))
				clt = NewWSClient(options...)
			}
			t.Cleanup(clt.Close)
			go clt.RunEventLoop(func(ss Session) error {
				ss.SetPkgHandler(&PackageHandler{})
				ss.SetEventListener(&recordingEventListener{})
				return nil
			})

			time.Sleep(550 * time.Millisecond)
			clt.Close()
			count := connections.Load()
			if count < 2 || count > 10 {
				t.Fatalf("%s client made %d connections in 550ms with a 100ms reconnect interval, want 2..10", name, count)
			}
		})
	}
}

// Exercise the real receive loop: earlier reconnect tests triggered stop
// directly and could not catch EOF suppression or successful short-lived dials.
func TestTCPClientReconnectsAfterPeerDisconnect(t *testing.T) {
	for _, mode := range []netCutMode{netCutFIN, netCutRST} {
		t.Run(fmt.Sprintf("mode-%d", mode), func(t *testing.T) {
			ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			accepted := make(chan *net.TCPConn, 8)
			acceptDone := make(chan struct{})
			go func() {
				defer close(acceptDone)
				for {
					conn, err := ln.AcceptTCP()
					if err != nil {
						return
					}
					select {
					case accepted <- conn:
					case <-t.Context().Done():
						_ = conn.Close()
						return
					}
				}
			}()
			t.Cleanup(func() {
				_ = ln.Close()
				<-acceptDone
				for len(accepted) > 0 {
					_ = (<-accepted).Close()
				}
			})

			const interval = 100 * time.Millisecond
			clt := newClient(TCP_CLIENT, WithServerAddress(ln.Addr().String()),
				WithConnectionNumber(1), WithReconnectInterval(int(interval)), WithReconnectAttempts(3))
			sessions := make(chan Session, 8)
			clt.RunEventLoop(func(ss Session) error {
				ss.SetPkgHandler(&PackageHandler{})
				ss.SetEventListener(&recordingEventListener{})
				ss.SetReadTimeout(50 * time.Millisecond)
				sessions <- ss
				return nil
			})
			t.Cleanup(clt.Close)
			var peer *net.TCPConn
			for attempt := range 4 {
				select {
				case conn := <-accepted:
					peer = conn
					t.Cleanup(func() { _ = conn.Close() })
				case <-time.After(2 * time.Second):
					t.Fatalf("peer disconnect did not restore connection %d", attempt+1)
				}
				var ss Session
				select {
				case ss = <-sessions:
					t.Cleanup(func() {
						clt.Close()
						waitForReset(t, ss.(AsyncResetter).ResetAsync())
					})
				case <-time.After(time.Second):
					t.Fatal("accepted connection did not initialize a session")
				}
				deadline := time.Now().Add(time.Second)
				for {
					clt.Lock()
					_, admitted := clt.ssMap[ss]
					clt.Unlock()
					if admitted {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("replacement session did not enter the pool")
					}
					time.Sleep(time.Millisecond)
				}
				if got := clt.sessionNum(); got != 1 {
					t.Fatalf("active pool size = %d, want 1", got)
				}
				if attempt == 3 {
					break
				}
				if mode == netCutRST {
					if err := peer.SetLinger(0); err != nil {
						t.Fatal(err)
					}
				}
				closedAt := time.Now()
				if err := peer.Close(); err != nil {
					t.Fatal(err)
				}
				select {
				case <-sessions:
					t.Fatal("replacement bypassed the configured disconnect backoff")
				case <-time.After(interval * 3 / 4):
				}
				t.Logf("disconnect %d: no replacement within %v", attempt+1, time.Since(closedAt))
			}
			select {
			case <-accepted:
				t.Fatal("healthy replacement caused another connection")
			case <-time.After(interval):
			}
		})
	}
}

func TestTCPClientDisconnectBackoffCancelledByClose(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	accepted := make(chan net.Conn, 1)
	acceptDone := make(chan struct{})
	go func() {
		defer close(acceptDone)
		conn, err := ln.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	clt := newClient(TCP_CLIENT, WithServerAddress(ln.Addr().String()), WithConnectionNumber(1),
		WithReconnectInterval(int(2*time.Second)), WithReconnectAttempts(3))
	t.Cleanup(clt.Close)
	var ss Session
	clt.RunEventLoop(func(session Session) error {
		ss = session
		ss.SetPkgHandler(&PackageHandler{})
		ss.SetEventListener(&recordingEventListener{})
		return nil
	})
	t.Cleanup(func() {
		clt.Close()
		waitForReset(t, ss.(AsyncResetter).ResetAsync())
	})
	var peer net.Conn
	select {
	case peer = <-accepted:
	case <-time.After(time.Second):
		t.Fatal("server did not accept initial connection")
	}
	<-acceptDone
	if err := peer.Close(); err != nil {
		t.Fatal(err)
	}
	var done <-chan struct{}
	deadline := time.Now().Add(time.Second)
	for {
		clt.Lock()
		done = clt.reconnectDone
		waiting := time.Until(clt.reconnectAfter) > time.Second
		clt.Unlock()
		if done != nil && waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("peer close did not schedule the disconnect backoff")
		}
		time.Sleep(time.Millisecond)
	}
	clt.Close()
	select {
	case <-done:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("Close did not interrupt reconnect waiting")
	}
	if err := ln.(*net.TCPListener).SetDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if conn, err := ln.Accept(); err == nil {
		_ = conn.Close()
		t.Fatal("client dialed again after Close")
	} else if netErr, ok := err.(net.Error); !ok || !netErr.Timeout() {
		t.Fatalf("unexpected accept error: %v", err)
	}
}

type countingTLSConfigBuilder struct {
	calls   atomic.Int32
	entered chan struct{}
	release <-chan struct{}
	exited  chan struct{}
}

func (b *countingTLSConfigBuilder) BuildTlsConfig() (*tls.Config, error) {
	b.calls.Add(1)
	if b.entered != nil {
		select {
		case b.entered <- struct{}{}:
		default:
		}
	}
	if b.release != nil {
		<-b.release
	}
	if b.exited != nil {
		select {
		case b.exited <- struct{}{}:
		default:
		}
	}
	return nil, errTestTLSConfig
}

func newFailingReconnectClient(builder TlsConfigBuilder, interval time.Duration, attempts int) *client {
	return newClient(TCP_CLIENT,
		WithServerAddress("127.0.0.1:1"),
		WithConnectionNumber(1),
		WithReconnectInterval(int(interval)),
		WithReconnectAttempts(attempts),
		WithClientSslEnabled(true),
		WithClientTlsConfigBuilder(builder),
	)
}

func TestReconnectAttemptsAreExactAndSkipFinalBackoff(t *testing.T) {
	builder := &countingTLSConfigBuilder{entered: make(chan struct{}, 4)}
	clt := newFailingReconnectClient(builder, 100*time.Millisecond, 3)

	started := time.Now()
	clt.RunEventLoop(func(Session) error { return nil })
	elapsed := time.Since(started)

	if got := builder.calls.Load(); got != 3 {
		t.Fatalf("TLS config build calls = %d, want exactly 3 reconnect attempts", got)
	}
	// Correct behavior waits after attempts one and two only: 100ms + 200ms.
	// A final backoff adds another 300ms.
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("reconnect loop took %v; it appears to wait after the final attempt", elapsed)
	}
}

func TestReconnectBackoffIsCancelledByClose(t *testing.T) {
	builder := &countingTLSConfigBuilder{entered: make(chan struct{}, 4)}
	clt := newFailingReconnectClient(builder, 2*time.Second, 3)

	eventLoopDone := make(chan struct{})
	go func() {
		clt.RunEventLoop(func(Session) error { return nil })
		close(eventLoopDone)
	}()
	select {
	case <-builder.entered:
	case <-time.After(time.Second):
		t.Fatal("first reconnect attempt did not start")
	}
	time.Sleep(20 * time.Millisecond)

	closeDone := make(chan struct{})
	go func() {
		clt.Close()
		close(closeDone)
	}()

	timedOut := false
	select {
	case <-closeDone:
	case <-time.After(200 * time.Millisecond):
		timedOut = true
	}
	if timedOut {
		select {
		case <-closeDone:
		case <-time.After(3 * time.Second):
			t.Fatal("Close did not return after the current backoff elapsed")
		}
		t.Fatal("Close did not cancel the reconnect backoff")
	}
	select {
	case <-eventLoopDone:
	case <-time.After(time.Second):
		t.Fatal("RunEventLoop did not return after Close")
	}
}

// newBlockingReconnectClient builds a TCP client whose NewSessionCallback
// blocks until release() is called, so tests can hold a reconnect pass in
// flight and observe how further triggers behave.
func newBlockingReconnectClient(t *testing.T) (*client, *MessageHandler, <-chan struct{}, func(), *atomic.Int32) {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	assert.Nil(t, err)
	assert.NotNil(t, listener)

	acceptedConns := make(chan net.Conn, 8)
	acceptDone := make(chan struct{})
	go func() {
		defer close(acceptDone)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			select {
			case acceptedConns <- conn:
			default:
				_ = conn.Close()
			}
		}
	}()

	clt := newClient(
		TCP_CLIENT,
		WithServerAddress(listener.Addr().String()),
		WithConnectionNumber(1),
		WithReconnectInterval(int(time.Millisecond)),
		WithReconnectAttempts(2),
	)
	var (
		callbacks       atomic.Int32
		callbackEntered = make(chan struct{}, 1)
		releaseCallback = make(chan struct{})
		releaseOnce     sync.Once
		msgHandler      sessionCloseMessageHandler
	)
	msgHandler.closed = make(chan struct{}, 1)
	release := func() {
		releaseOnce.Do(func() {
			close(releaseCallback)
		})
	}
	clt.newSession = func(session Session) error {
		callbacks.Add(1)
		select {
		case callbackEntered <- struct{}{}:
		default:
		}
		<-releaseCallback
		if err := newSessionCallback(session, &msgHandler.MessageHandler); err != nil {
			return err
		}
		session.SetEventListener(&msgHandler)
		return nil
	}
	t.Cleanup(func() {
		release()
		_ = listener.Close()
		<-acceptDone
		closedAcceptedConn := false
		for {
			select {
			case conn := <-acceptedConns:
				closedAcceptedConn = true
				_ = conn.Close()
			default:
				if closedAcceptedConn {
					select {
					case <-msgHandler.closed:
					case <-time.After(time.Second):
					}
				}
				clt.Close()
				return
			}
		}
	})

	return clt, &msgHandler.MessageHandler, callbackEntered, release, &callbacks
}

func TestTCPClientReconnectRunsSingleFlight(t *testing.T) {
	clt, msgHandler, callbackEntered, release, callbacks := newBlockingReconnectClient(t)

	firstDone := clt.runReconnect()
	select {
	case <-callbackEntered:
	case <-time.After(time.Second):
		t.Fatal("first reconnect did not enter NewSessionCallback")
	}

	secondDone := clt.runReconnect()
	if secondDone != firstDone {
		t.Fatal("concurrent reconnect trigger did not share the active worker")
	}
	assert.Equal(t, int32(1), callbacks.Load())
	select {
	case <-callbackEntered:
		t.Fatal("concurrent reconnect trigger entered a second NewSessionCallback")
	case <-time.After(100 * time.Millisecond):
	}

	release()
	select {
	case <-firstDone:
	case <-time.After(time.Second):
		t.Fatal("single-flight reconnect did not finish")
	}

	assert.Equal(t, int32(1), callbacks.Load())
	assert.Equal(t, 1, msgHandler.SessionNumber())
	assert.Equal(t, 1, clt.sessionNum())
}

func TestSessionTriggeredReconnectIsCoalesced(t *testing.T) {
	clt, msgHandler, callbackEntered, release, callbacks := newBlockingReconnectClient(t)

	firstDone := clt.runReconnect()
	select {
	case <-callbackEntered:
	case <-time.After(time.Second):
		t.Fatal("first reconnect did not enter NewSessionCallback")
	}

	localConn, peerConn := net.Pipe()
	defer func() {
		_ = localConn.Close()
		_ = peerConn.Close()
	}()
	ss := newTCPSession(localConn, clt).(*session)
	ss.SetAttribute(sessionClientKey, clt)
	ss.SetAttribute(ignoreReconnectKey, false)
	ss.stop()

	clt.Lock()
	activeDone := clt.reconnectDone
	pending := clt.reconnectPending
	clt.Unlock()
	if activeDone != firstDone {
		t.Fatal("session-triggered reconnect did not share the active worker")
	}
	assert.True(t, pending)
	assert.Equal(t, int32(1), callbacks.Load())
	select {
	case <-callbackEntered:
		t.Fatal("session-triggered reconnect entered a second NewSessionCallback")
	case <-time.After(100 * time.Millisecond):
	}

	release()
	select {
	case <-firstDone:
	case <-time.After(time.Second):
		t.Fatal("coalesced reconnect did not finish")
	}

	assert.Equal(t, int32(1), callbacks.Load())
	assert.Equal(t, 1, msgHandler.SessionNumber())
	assert.Equal(t, 1, clt.sessionNum())
}

func TestReconnectTriggerDuringBackoffIsCoalesced(t *testing.T) {
	builder := &countingTLSConfigBuilder{
		entered: make(chan struct{}, 2),
		exited:  make(chan struct{}, 2),
	}
	// The second attempt fires only after one full backoff interval, so keep
	// that interval far above the 50ms assertion window below: on a loaded
	// CI machine scheduling delays must not be able to start attempt 2 inside
	// the window. Close() below cancels the backoff, so the test stays fast.
	clt := newFailingReconnectClient(builder, 2*time.Second, 2)
	firstDone := clt.runReconnect()

	select {
	case <-builder.entered:
	case <-time.After(time.Second):
		t.Fatal("first reconnect attempt did not start")
	}
	select {
	case <-builder.exited:
	case <-time.After(time.Second):
		t.Fatal("first reconnect attempt did not finish")
	}

	secondDone := clt.runReconnect()
	if secondDone != firstDone {
		t.Fatal("backoff trigger did not share the active reconnect worker")
	}

	select {
	case <-builder.entered:
		t.Fatal("backoff trigger started a second reconnect worker too early")
	case <-time.After(50 * time.Millisecond):
	}

	assert.Equal(t, int32(1), builder.calls.Load())

	clt.Close()
	select {
	case <-firstDone:
	case <-time.After(time.Second):
		t.Fatal("reconnect worker did not finish after Close")
	}
}

func TestRunReconnectAfterCloseIsNoop(t *testing.T) {
	builder := &countingTLSConfigBuilder{entered: make(chan struct{}, 1)}
	clt := newFailingReconnectClient(builder, time.Millisecond, 1)
	clt.Close()

	done := clt.runReconnect()
	select {
	case <-done:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("runReconnect did not return immediately after Close")
	}
	assert.Equal(t, int32(0), builder.calls.Load())
}

func TestSessionTriggeredReconnectDoesNotBlockClose(t *testing.T) {
	releaseReconnect := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			close(releaseReconnect)
		})
	}
	defer release()

	builder := &countingTLSConfigBuilder{
		entered: make(chan struct{}, 1),
		release: releaseReconnect,
		exited:  make(chan struct{}, 1),
	}
	clt := newFailingReconnectClient(builder, 2*time.Second, 3)

	localConn, peerConn := net.Pipe()
	defer func() {
		_ = localConn.Close()
		_ = peerConn.Close()
	}()
	ss := newTCPSession(localConn, clt).(*session)
	ss.SetAttribute(sessionClientKey, clt)
	ss.SetAttribute(ignoreReconnectKey, false)

	ss.stop()
	select {
	case <-builder.entered:
	case <-time.After(time.Second):
		t.Fatal("session-triggered reconnect did not start")
	}

	closeDone := make(chan struct{})
	go func() {
		clt.Close()
		close(closeDone)
	}()
	select {
	case <-closeDone:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("Close blocked on the session-triggered reconnect worker")
	}
	release()
	select {
	case <-builder.exited:
	case <-time.After(time.Second):
		t.Fatal("session-triggered reconnect did not leave the blocked point after release")
	}
}

func TestNewSessionCallbackCloseDoesNotDeadlock(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	assert.Nil(t, err)
	assert.NotNil(t, listener)
	accepted := make(chan struct{}, 1)
	acceptDone := make(chan struct{})
	go func() {
		defer close(acceptDone)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			select {
			case accepted <- struct{}{}:
			default:
			}
			_ = conn.Close()
		}
	}()
	defer func() {
		_ = listener.Close()
		<-acceptDone
	}()

	clt := newClient(
		TCP_CLIENT,
		WithServerAddress(listener.Addr().String()),
		WithConnectionNumber(1),
		WithReconnectInterval(int(time.Millisecond)),
		WithReconnectAttempts(1),
	)
	callbackEntered := make(chan struct{})
	runDone := make(chan struct{})
	go func() {
		clt.RunEventLoop(func(Session) error {
			close(callbackEntered)
			clt.Close()
			return errors.New("reject session and stop client")
		})
		close(runDone)
	}()
	select {
	case <-accepted:
	case <-time.After(time.Second):
		t.Fatal("listener did not accept the client connection")
	}
	select {
	case <-callbackEntered:
	case <-time.After(time.Second):
		t.Fatal("NewSessionCallback did not run")
	}
	select {
	case <-runDone:
	case <-time.After(time.Second):
		t.Fatal("RunEventLoop did not return after Close from NewSessionCallback")
	}
}

func TestTCPClientSetsReconnectAttributesBeforeRun(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	assert.Nil(t, err)
	assert.NotNil(t, listener)
	defer func() {
		_ = listener.Close()
	}()

	acceptedConn := make(chan net.Conn, 1)
	acceptErr := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			acceptErr <- err
			return
		}
		acceptedConn <- conn
	}()

	clt := NewTCPClient(
		WithServerAddress(listener.Addr().String()),
		WithConnectionNumber(1),
	).(*client)
	defer clt.Close()

	attrState := make(chan string, 1)
	handler := &attributeProbeMessageHandler{
		MessageHandler: MessageHandler{},
		attrState:      attrState,
	}
	clt.newSession = func(session Session) error {
		var pkgHandler PackageHandler
		session.SetName("reconnect-attribute-client-session")
		session.SetPkgHandler(&pkgHandler)
		session.SetEventListener(handler)
		session.SetReadTimeout(time.Millisecond)
		session.SetWriteTimeout(time.Millisecond)
		session.SetWaitTime(time.Millisecond)

		return nil
	}

	assert.True(t, clt.connect())

	select {
	case state := <-attrState:
		assert.Equal(t, "set", state)
	case <-time.After(time.Second):
		t.Fatal("session OnOpen was not invoked")
	}

	select {
	case conn := <-acceptedConn:
		_ = conn.Close()
	case err := <-acceptErr:
		t.Fatalf("server accept failed: %+v", err)
	case <-time.After(time.Second):
		t.Fatal("server did not accept client connection")
	}
}

// attributeProbeMessageHandler records whether the reconnect attributes are
// already set when OnOpen runs. session.run() invokes OnOpen synchronously, so
// observing them inside OnOpen proves they were set before run().
type attributeProbeMessageHandler struct {
	MessageHandler
	attrState chan string
}

func (h *attributeProbeMessageHandler) OnOpen(session Session) error {
	clt, cltFound := session.GetAttribute(sessionClientKey).(*client)
	ignoreReconnect, flagFound := session.GetAttribute(ignoreReconnectKey).(bool)
	if cltFound && flagFound && clt != nil && !ignoreReconnect {
		h.attrState <- "set"
	} else {
		h.attrState <- "missing"
	}

	return nil
}

// closeInOnOpenListener closes the first closeBudget sessions from OnOpen,
// i.e. synchronously inside run() before connect() registers the session.
type closeInOnOpenListener struct {
	MessageHandler
	closeBudget atomic.Int32
}

func (h *closeInOnOpenListener) OnOpen(session Session) error {
	if h.closeBudget.Add(-1) >= 0 {
		session.Close()
	}
	return nil
}

// TestTCPClientOnOpenCloseKeepsPoolAtConfiguredSize: sessions closed
// synchronously in OnOpen must never land in ssMap, and the pool must settle
// at exactly WithConnectionNumber live sessions.
func TestTCPClientOnOpenCloseKeepsPoolAtConfiguredSize(t *testing.T) {
	const (
		wantPoolSize = 3
		// With single-flight reconnects the closing sessions are re-dialed by
		// one loop with backoff, so keep the burst small enough to fit the
		// poll deadline (12 failures x 20ms backoff ramp ~= 1.5s).
		closeBurst = 12
	)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	assert.Nil(t, err)
	assert.NotNil(t, listener)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				_, _ = io.Copy(io.Discard, conn)
			}()
		}
	}()

	clt := NewTCPClient(
		WithServerAddress(listener.Addr().String()),
		WithConnectionNumber(wantPoolSize),
		WithReconnectInterval(int(20*time.Millisecond)),
		WithReconnectAttempts(50),
	).(*client)

	handler := &closeInOnOpenListener{}
	handler.closeBudget.Store(closeBurst)
	cb := func(session Session) error {
		var pkgHandler PackageHandler
		session.SetName("onopen-close-client-session")
		session.SetPkgHandler(&pkgHandler)
		session.SetEventListener(handler)
		session.SetReadTimeout(20 * time.Millisecond)
		session.SetWriteTimeout(20 * time.Millisecond)
		session.SetWaitTime(20 * time.Millisecond)

		return nil
	}

	runEventLoopDone := make(chan struct{})
	go func() {
		clt.RunEventLoop(cb)
		close(runEventLoopDone)
	}()
	defer func() {
		clt.Close()
		select {
		case <-runEventLoopDone:
		case <-time.After(2 * time.Second):
			t.Error("RunEventLoop did not return after Close")
		}
	}()

	// Wait until the pool holds exactly wantPoolSize live sessions for 300ms.
	deadline := time.Now().Add(8 * time.Second)
	stable := 0
	for {
		clt.Lock()
		total := len(clt.ssMap)
		active := 0
		for s := range clt.ssMap {
			if !s.IsClosed() {
				active++
			}
		}
		clt.Unlock()
		if total == wantPoolSize && active == wantPoolSize {
			stable++
			if stable >= 15 {
				break
			}
		} else {
			stable = 0
			if time.Now().After(deadline) {
				t.Fatalf("pool did not stabilize at %d live sessions: got %d sessions (%d live)", wantPoolSize, total, active)
			}
		}
		time.Sleep(20 * time.Millisecond)
	}

	clt.Lock()
	total := len(clt.ssMap)
	closed := 0
	for s := range clt.ssMap {
		if s.IsClosed() {
			closed++
		}
	}
	clt.Unlock()
	// Inspect ssMap before calling sessionNum(): it prunes closed sessions
	// from the map, which would otherwise hide them from the closed count.
	assert.Equal(t, wantPoolSize, total)
	assert.Equal(t, 0, closed)
	assert.Equal(t, wantPoolSize, clt.sessionNum())
}

// TestTCPClientConnectRejectsSurplusSession is the regression test for #130
// defect 2: connect() must re-check the pool capacity in the very critical
// section that admits the session, because reConnect()'s check and that insert
// are not atomic with respect to each other. A connect() that would exceed
// WithConnectionNumber must be reported as failed, must not grow ssMap and must
// close the surplus session instead of leaking it.
func TestTCPClientConnectRejectsSurplusSession(t *testing.T) {
	const poolSize = 1

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	assert.Nil(t, err)
	assert.NotNil(t, listener)
	accepted := make(chan net.Conn, 4)
	acceptDone := make(chan struct{})
	go func() {
		defer close(acceptDone)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			accepted <- conn
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-acceptDone
	})

	clt := NewTCPClient(
		WithServerAddress(listener.Addr().String()),
		WithConnectionNumber(poolSize),
		WithReconnectInterval(int(20*time.Millisecond)),
		WithReconnectAttempts(1),
	).(*client)
	clt.newSession = func(session Session) error {
		var (
			pkgHandler PackageHandler
			msgHandler MessageHandler
		)
		session.SetName("surplus-connect-client-session")
		session.SetPkgHandler(&pkgHandler)
		session.SetEventListener(&msgHandler)
		session.SetReadTimeout(20 * time.Millisecond)
		session.SetWriteTimeout(20 * time.Millisecond)
		session.SetWaitTime(20 * time.Millisecond)
		return nil
	}
	t.Cleanup(clt.Close)

	// connect() drives dial -> run -> insert synchronously, so the capacity
	// check is exercised without racing reconnect loops.
	assert.True(t, clt.connect())
	assert.Equal(t, poolSize, clt.sessionNum())

	// The pool is full: this session must be rejected, must not enter ssMap and
	// must be closed again.
	assert.False(t, clt.connect(), "a session above WithConnectionNumber must be rejected")
	assert.Equal(t, poolSize, clt.sessionNum())

	first, surplus := <-accepted, <-accepted
	defer func() { _ = first.Close(); _ = surplus.Close() }()
	// The rejected session must have been closed, so the peer sees the
	// connection go away (EOF) rather than a still-open connection (read
	// deadline timeout).
	assert.Nil(t, surplus.SetReadDeadline(time.Now().Add(2*time.Second)))
	n, err := surplus.Read(make([]byte, 1))
	assert.Zero(t, n)
	if assert.Error(t, err) {
		var netErr net.Error
		if errors.As(err, &netErr) {
			assert.False(t, netErr.Timeout(), "the rejected session is still holding its connection open")
		}
	}
}

func (h *PackageHandler) Read(ss Session, data []byte) (any, int, error) {
	return nil, 0, nil
}

func (h *PackageHandler) Write(ss Session, pkg any) ([]byte, error) {
	return nil, nil
}

type MessageHandler struct {
	lock  sync.Mutex
	array []Session
}

func (h *MessageHandler) SessionNumber() int {
	h.lock.Lock()
	connNum := len(h.array)
	h.lock.Unlock()

	return connNum
}

func (h *MessageHandler) OnOpen(session Session) error {
	h.lock.Lock()
	defer h.lock.Unlock()
	h.array = append(h.array, session)

	return nil
}
func (h *MessageHandler) OnError(session Session, err error) {}
func (h *MessageHandler) OnClose(session Session)            {}
func (h *MessageHandler) OnMessage(session Session, pkg any) {}
func (h *MessageHandler) OnCron(session Session)             {}

type sessionCloseMessageHandler struct {
	MessageHandler
	closed chan struct{}
}

func (h *sessionCloseMessageHandler) OnClose(session Session) {
	select {
	case h.closed <- struct{}{}:
	default:
	}
}

type Package struct{}

func (p Package) String() string {
	return ""
}
func (p Package) Marshal() (*bytes.Buffer, error)           { return nil, nil }
func (p *Package) Unmarshal(buf *bytes.Buffer) (int, error) { return 0, nil }

func newSessionCallback(session Session, handler *MessageHandler) error {
	var pkgHandler PackageHandler
	session.SetName("hello-client-session")
	session.SetMaxMsgLen(128 * 1024) // max message package length 128k
	session.SetPkgHandler(&pkgHandler)
	session.SetEventListener(handler)
	session.SetReadTimeout(3e9)
	session.SetWriteTimeout(3e9)
	session.SetCronPeriod((int)(30e9 / 1e6))
	session.SetWaitTime(3e9)

	return nil
}

func TestTCPClient(t *testing.T) {
	listenLocalServer := func() (net.Listener, error) {
		// #106: bind a concrete loopback address instead of ":0" (which
		// resolves to the unspecified "[::]" address). Dialing "[::]:port"
		// is not a valid connect destination, so every dial failed and the
		// client's reconnect loop hung the test forever.
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}

		// Read and discard everything the client sends. The peer must not
		// interpret the bytes as HTTP: once the codec batch path is enabled,
		// it receives deflate/snappy frames, and an HTTP server closes the
		// connection mid-test, making the write accounting assertions flaky.
		go func() {
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				go func() {
					defer func() { _ = conn.Close() }()
					_, _ = io.Copy(io.Discard, conn)
				}()
			}
		}()
		return listener, nil
	}

	listener, err := listenLocalServer()
	assert.Nil(t, err)
	assert.NotNil(t, listener)
	t.Cleanup(func() { _ = listener.Close() })

	addr := listener.Addr().(*net.TCPAddr)
	t.Logf("server addr: %v", addr)
	clt := NewTCPClient(
		WithServerAddress(addr.String()),
		WithReconnectInterval(5e8),
		WithConnectionNumber(1),
		WithReconnectAttempts(10),
	)
	assert.NotNil(t, clt)
	assert.True(t, clt.ID() > 0)
	// assert.Equal(t, clt.endPointType, TCP_CLIENT)

	var msgHandler MessageHandler
	cb := func(session Session) error {
		return newSessionCallback(session, &msgHandler)
	}

	clt.RunEventLoop(cb)
	time.Sleep(1e9)

	assert.Equal(t, 1, msgHandler.SessionNumber())
	ss := msgHandler.array[0]
	ss.SetSession(ss)
	_, err = ss.Send([]byte("hello"))
	assert.Nil(t, err)
	active := ss.GetActive()
	assert.NotNil(t, active)
	// the session read loop already started IO, so reconfiguring the codec
	// mid-stream must be rejected (see SetCompressType)
	assert.Panics(t, func() { ss.SetCompressType(CompressNone) })
	conn := ss.(*session).Connection.(*gettyTCPConn)
	assert.True(t, conn.compress == CompressNone)
	beforeWriteBytes := conn.writeBytes.Load()
	beforeWritePkgNum := conn.writePkgNum.Load()
	l, err := conn.Send([]byte("hello"))
	assert.Nil(t, err)
	assert.True(t, l == 5)
	beforeWritePkgNum += 1
	beforeWriteBytes += 5
	assert.Equal(t, beforeWritePkgNum, conn.writePkgNum.Load())
	assert.Equal(t, beforeWriteBytes, conn.writeBytes.Load())
	l, err = ss.WriteBytes([]byte("hello"))
	assert.Nil(t, err)
	assert.True(t, l == 5)
	beforeWriteBytes += 5
	beforeWritePkgNum += 1
	assert.Equal(t, beforeWriteBytes, conn.writeBytes.Load())
	assert.Equal(t, beforeWritePkgNum, conn.writePkgNum.Load())
	var pkgs [][]byte
	pkgs = append(pkgs, []byte("hello"), []byte("hello"))
	l, err = conn.Send(pkgs)
	assert.Nil(t, err)
	assert.True(t, l == 10)
	beforeWritePkgNum += 2
	beforeWriteBytes += 10
	assert.Equal(t, beforeWritePkgNum, conn.writePkgNum.Load())
	assert.Equal(t, beforeWriteBytes, conn.writeBytes.Load())
	assert.Panics(t, func() { ss.SetCompressType(CompressSnappy) })
	var anotherPkgs [][]byte
	anotherPkgs = append(anotherPkgs, []byte("hello"), []byte("hello"))
	l, err = ss.WriteBytesArray(anotherPkgs...)
	assert.Nil(t, err)
	assert.True(t, l == 10)
	beforeWritePkgNum += 2
	beforeWriteBytes += 10
	assert.Equal(t, beforeWritePkgNum, conn.writePkgNum.Load())
	assert.Equal(t, beforeWriteBytes, conn.writeBytes.Load())
	assert.True(t, conn.compress == CompressNone)

	batchSize := 128 * 1023
	source := make([]byte, batchSize)
	for i := 0; i < batchSize; i++ {
		source[i] = 't'
	}
	l, err = ss.WriteBytes(source)
	assert.Nil(t, err)
	assert.True(t, l == batchSize)
	beforeWriteBytes += uint64(batchSize)
	beforeWritePkgNum += 1
	assert.Equal(t, beforeWriteBytes, conn.writeBytes.Load())
	assert.Equal(t, beforeWritePkgNum, conn.writePkgNum.Load())

	batchSize = 32 * 1024
	source = make([]byte, batchSize)
	for i := 0; i < batchSize; i++ {
		source[i] = 't'
	}
	l, err = ss.WriteBytes(source)
	assert.Nil(t, err)
	assert.True(t, l == batchSize)
	beforeWriteBytes += uint64(batchSize)
	beforeWritePkgNum += 1
	assert.Equal(t, beforeWriteBytes, conn.writeBytes.Load())
	assert.Equal(t, beforeWritePkgNum, conn.writePkgNum.Load())
	assert.Equal(t, time.Duration(3000000000), ss.ReadTimeout())
	clt.Close()
	assert.True(t, clt.IsClosed())
}

func TestUDPClient(t *testing.T) {
	var (
		err      error
		conn     *net.UDPConn
		sendLen  int
		totalLen int
	)
	func() {
		ip := net.ParseIP("127.0.0.1")
		srcAddr := &net.UDPAddr{IP: ip, Port: 0}
		conn, err = net.ListenUDP("udp", srcAddr)
		assert.Nil(t, err)
		assert.NotNil(t, conn)
	}()
	defer func() { _ = conn.Close() }()

	addr := conn.LocalAddr()
	t.Logf("server addr: %v", addr)
	clt := NewUDPClient(
		WithServerAddress(addr.String()),
		WithReconnectInterval(5e8),
		WithConnectionNumber(1),
	)
	assert.NotNil(t, clt)
	assert.True(t, clt.ID() > 0)
	// assert.Equal(t, clt.endPointType, UDP_CLIENT)

	var msgHandler MessageHandler
	cb := func(session Session) error {
		return newSessionCallback(session, &msgHandler)
	}

	clt.RunEventLoop(cb)
	time.Sleep(1e9)

	assert.Equal(t, 1, msgHandler.SessionNumber())
	ss := msgHandler.array[0]
	ss.SetSession(ss)
	_, err = ss.Send([]byte("hello"))
	assert.NotNil(t, err)
	active := ss.GetActive()
	assert.NotNil(t, active)
	totalLen, sendLen, err = ss.WritePkg(nil, 0)
	assert.NotNil(t, err)
	assert.True(t, sendLen == 0)
	assert.True(t, totalLen == 0)
	totalLen, sendLen, err = ss.WritePkg([]byte("hello"), 0)
	assert.NotNil(t, err)
	assert.True(t, sendLen == 0)
	assert.True(t, totalLen == 0)
	l, err := ss.WriteBytes([]byte("hello"))
	assert.Zero(t, l)
	assert.NotNil(t, err)
	l, err = ss.WriteBytesArray([]byte("hello"))
	assert.Zero(t, l)
	assert.NotNil(t, err)
	l, err = ss.WriteBytesArray([]byte("hello"), []byte("world"))
	assert.Zero(t, l)
	assert.NotNil(t, err)
	ss.SetCompressType(CompressNone)
	host, port, _ := net.SplitHostPort(addr.String())
	if len(host) < 8 {
		host = "127.0.0.1"
	}
	remotePort, _ := strconv.Atoi(port)
	serverAddr := net.UDPAddr{IP: net.ParseIP(host), Port: remotePort}
	udpCtx := UDPContext{
		Pkg:      "hello",
		PeerAddr: &serverAddr,
	}
	t.Logf("udp context:%s", udpCtx)
	udpConn := ss.(*session).Connection.(*gettyUDPConn)
	_, err = udpConn.Send(udpCtx)
	assert.NotNil(t, err)
	udpCtx.Pkg = []byte("hello")
	beforeWriteBytes := udpConn.writeBytes.Load()
	_, err = udpConn.Send(udpCtx)
	beforeWriteBytes += 5
	assert.Equal(t, beforeWriteBytes, udpConn.writeBytes.Load())
	assert.Nil(t, err)

	beforeWritePkgNum := udpConn.writePkgNum.Load()
	totalLen, sendLen, err = ss.WritePkg(udpCtx, 0)
	beforeWritePkgNum += 1
	assert.Equal(t, beforeWritePkgNum, udpConn.writePkgNum.Load())
	assert.Nil(t, err)
	assert.True(t, sendLen == 0)
	assert.True(t, totalLen == 0)

	clt.Close()
	assert.True(t, clt.IsClosed())
	async, ok := msgHandler.array[0].(AsyncResetter)
	if !ok {
		t.Fatal("built-in session does not implement AsyncResetter")
	}
	waitForReset(t, async.ResetAsync())
	assert.Nil(t, msgHandler.array[0].Conn())
	// ss.WritePkg([]byte("hello"), 0)
}

// logLineRecorder is a util.Logger that records every line the package logs, so
// a test can assert which failure a path reported even when the failure does not
// change the returned value. It is safe for concurrent use.
type logLineRecorder struct {
	lock  sync.Mutex
	lines []string
}

func (l *logLineRecorder) record(text string) {
	l.lock.Lock()
	l.lines = append(l.lines, text)
	l.lock.Unlock()
}

func (l *logLineRecorder) recordf(format string, args ...any) {
	l.record(fmt.Sprintf(format, args...))
}

func (l *logLineRecorder) Info(args ...any)  { l.record(fmt.Sprint(args...)) }
func (l *logLineRecorder) Warn(args ...any)  { l.record(fmt.Sprint(args...)) }
func (l *logLineRecorder) Error(args ...any) { l.record(fmt.Sprint(args...)) }
func (l *logLineRecorder) Debug(args ...any) { l.record(fmt.Sprint(args...)) }

func (l *logLineRecorder) Infof(format string, args ...any)  { l.recordf(format, args...) }
func (l *logLineRecorder) Warnf(format string, args ...any)  { l.recordf(format, args...) }
func (l *logLineRecorder) Errorf(format string, args ...any) { l.recordf(format, args...) }
func (l *logLineRecorder) Debugf(format string, args ...any) { l.recordf(format, args...) }

func (l *logLineRecorder) snapshot() []string {
	l.lock.Lock()
	defer l.lock.Unlock()
	return append([]string(nil), l.lines...)
}

func (l *logLineRecorder) contains(substr string) bool {
	for _, line := range l.snapshot() {
		if strings.Contains(line, substr) {
			return true
		}
	}
	return false
}

// TestUDPClientDialReportsUnresolvableAddress is the regression test for #130
// defect 5. An unresolvable server address must fail the UDP dial with the
// resolution error; before the fix the error was discarded and the dial failed
// with a misleading "missing address" from net.DialUDP instead, so the real
// cause never surfaced in any reconnect cycle. Both the old and the fixed code
// return a nil session, so the assertions pin down which failure is reported.
func TestUDPClientDialReportsUnresolvableAddress(t *testing.T) {
	capture := &logLineRecorder{}
	prev := logutil.GetLogger()
	logutil.SetLogger(capture)
	defer logutil.SetLogger(prev)

	// "127.0.0.1" has no port: net.ResolveUDPAddr rejects it.
	clt := newClient(UDP_CLIENT, WithServerAddress("127.0.0.1"), WithConnectionNumber(1))
	assert.Nil(t, clt.dialUDP(), "an unresolvable peer address must fail the dial")

	assert.True(t, capture.contains("ResolveUDPAddr"),
		"the address resolution failure must be reported, logged lines: %v", capture.snapshot())
	assert.False(t, capture.contains("missing address"),
		"the misleading net.DialUDP error must not be the reported cause, logged lines: %v", capture.snapshot())
}

func TestNewWSClient(t *testing.T) {
	var (
		server           Server
		serverMsgHandler MessageHandler
	)
	addr := "127.0.0.1:65000"
	path := "/hello"
	func() {
		server = NewWSServer(
			WithLocalAddress(addr),
			WithWebsocketServerPath(path),
		)
		newServerSession := func(session Session) error {
			return newSessionCallback(session, &serverMsgHandler)
		}
		go server.RunEventLoop(newServerSession)
	}()
	time.Sleep(1e9)

	client := NewWSClient(
		WithServerAddress("ws://"+addr+path),
		WithConnectionNumber(1),
	)

	var msgHandler MessageHandler
	cb := func(session Session) error {
		return newSessionCallback(session, &msgHandler)
	}

	client.RunEventLoop(cb)
	time.Sleep(1e9)

	assert.Equal(t, 1, msgHandler.SessionNumber())
	ss := msgHandler.array[0]
	// the session read loop already started IO, so reconfiguring compression
	// mid-stream must be rejected, same contract as the TCP connection
	assert.Panics(t, func() { ss.SetCompressType(CompressNone) })
	conn := ss.(*session).Connection.(*gettyWSConn)
	assert.True(t, conn.compress == CompressNone)
	err := conn.handlePing("hello")
	assert.Nil(t, err)
	l, err := conn.Send("hello")
	assert.NotNil(t, err)
	assert.True(t, l == 0)
	// ss.SetSession(ss)
	// _, err = ss.Send([]byte("hello"))
	// assert.Nil(t, err)
	// active := ss.GetActive()
	// assert.NotNil(t, active)
	beforeWriteBytes := conn.writeBytes.Load()
	_, err = conn.Send([]byte("hello"))
	assert.Nil(t, err)
	beforeWriteBytes += 5
	assert.Equal(t, beforeWriteBytes, conn.writeBytes.Load())
	beforeWritePkgNum := conn.writePkgNum.Load()
	l, err = ss.WriteBytes([]byte("hello"))
	assert.Nil(t, err)
	assert.True(t, l == 5)
	beforeWritePkgNum += 1
	assert.Equal(t, beforeWritePkgNum, conn.writePkgNum.Load())
	l, err = ss.WriteBytesArray([]byte("hello"), []byte("hello"))
	assert.Nil(t, err)
	assert.True(t, l == 10)
	beforeWritePkgNum += 2
	assert.Equal(t, beforeWritePkgNum, conn.writePkgNum.Load())
	err = conn.writePing()
	assert.Nil(t, err)

	done := make(chan int)
	conn.conn.SetCloseHandler(func(code int, text string) error {
		defer func() {
			done <- code
			close(done)
		}()
		message := websocket.FormatCloseMessage(code, "")
		_ = conn.conn.WriteControl(websocket.CloseMessage, message, time.Now().Add(1e9))
		return nil
	})
	serverSession := serverMsgHandler.array[0]
	serverSession.Close()
	select {
	case code := <-done:
		assert.True(t, code == websocket.CloseNormalClosure)
	case <-time.After(5e9):
		assert.True(t, false)
	}
	assert.True(t, serverSession.IsClosed())

	ss.SetReader(nil)
	assert.Nil(t, ss.(*session).readerSnapshot())
	ss.SetWriter(nil)
	assert.Nil(t, ss.(*session).writer)
	assert.Nil(t, ss.(*session).GetAttribute("hello"))

	client.Close()
	assert.True(t, client.IsClosed())
	server.Close()
	assert.True(t, server.IsClosed())
}

var (
	WssServerCRT = []byte(`-----BEGIN CERTIFICATE-----
MIICHjCCAYegAwIBAgIQKpKqamBqmZ0hfp8sYb4uNDANBgkqhkiG9w0BAQsFADAS
MRAwDgYDVQQKEwdBY21lIENvMCAXDTcwMDEwMTAwMDAwMFoYDzIwODQwMTI5MTYw
MDAwWjASMRAwDgYDVQQKEwdBY21lIENvMIGfMA0GCSqGSIb3DQEBAQUAA4GNADCB
iQKBgQC5Nxsk6WjeaYazRYiGxHZ5G3FXSlSjV7lZeebItdEPzO8kVPIGCSTy/M5X
Nnpp3uVDFXQub0/O5t9Y6wcuqpUGMOV+XL7MZqSZlodXm0XhNYzCAjZ+URNjTHGP
NXIqdDEG5Ba8SXMOfY6H97+QxugZoAMFZ+N83ggr12IYNO/FbQIDAQABo3MwcTAO
BgNVHQ8BAf8EBAMCAqQwEwYDVR0lBAwwCgYIKwYBBQUHAwEwDwYDVR0TAQH/BAUw
AwEB/zA5BgNVHREEMjAwgglsb2NhbGhvc3SCC2V4YW1wbGUuY29thwR/AAABhxAA
AAAAAAAAAAAAAAAAAAABMA0GCSqGSIb3DQEBCwUAA4GBAE5dr9q7ORmKZ7yZqeSL
305armc13A7UxffUajeJFujpl2jOqnb5PuKJ7fn5HQKGB0qSq3IHsFua2WONXcTW
Vn4gS0k50IaDpW+yl+ArIo0QwbjPIAcFysX10p9dVO7A1uEpHbRDzefem6r9uVGk
i7dOLEoC8hkfk6nJsNEIEqu6
-----END CERTIFICATE-----`)
	WssServerCRTFile = "/tmp/server.crt"
	WssServerKEY     = []byte(`-----BEGIN RSA PRIVATE KEY-----
MIICXgIBAAKBgQC5Nxsk6WjeaYazRYiGxHZ5G3FXSlSjV7lZeebItdEPzO8kVPIG
CSTy/M5XNnpp3uVDFXQub0/O5t9Y6wcuqpUGMOV+XL7MZqSZlodXm0XhNYzCAjZ+
URNjTHGPNXIqdDEG5Ba8SXMOfY6H97+QxugZoAMFZ+N83ggr12IYNO/FbQIDAQAB
AoGBAJgvuXQY/fxSxUWkysvBvn9Al17cSrN0r23gBkvBaakMASvfSIbBGMU4COwM
bYV0ivkWNcK539/oQHk1lU85Bv0K9V9wtuFrYW0mN3TU6jnl6eEnzW5oy0Z9TwyY
wuGQOSXGr/aDVu8Wr7eOmSvn6j8rWO2dSMHCllJnSBoqQ1aZAkEA5YQspoMhUaq+
kC53GTgMhotnmK3fWfWKrlLf0spsaNl99W3+plwqxnJbye+5uEutRR1PWSWCCKq5
bN9veOXViwJBAM6WS5aeKO/JX09O0Ang9Y0+atMKO0YjX6fNFE2UJ5Ewzyr4DMZK
TmBpyzm4x/GhV9ukqcDcd3dNlUOtgRqY3+cCQQDCGmssk1+dUpqBE1rT8CvfqYv+
eqWWzerwDNSPz3OppK4630Bqby4Z0GNCP8RAUXgDKIuPqAH11HSm17vNcgqLAkA8
8FCzyUvCD+CxgEoV3+oPFA5m2mnJsr2QvgnzKHTTe1ZhEnKSO3ELN6nfCQbR3AoS
nGwGnAIRiy0wnYmr0tSZAkEAsWFm/D7sTQhX4Qnh15ZDdUn1WSWjBZevUtJnQcpx
TjihZq2sd3uK/XrzG+w7B+cPZlrZtQ94sDSVQwWl/sxB4A==
-----END RSA PRIVATE KEY-----`)
	WssServerKEYFile = "/tmp/server.key"
	WssClientCRT     = []byte(`-----BEGIN CERTIFICATE-----
MIICHjCCAYegAwIBAgIQKpKqamBqmZ0hfp8sYb4uNDANBgkqhkiG9w0BAQsFADAS
MRAwDgYDVQQKEwdBY21lIENvMCAXDTcwMDEwMTAwMDAwMFoYDzIwODQwMTI5MTYw
MDAwWjASMRAwDgYDVQQKEwdBY21lIENvMIGfMA0GCSqGSIb3DQEBAQUAA4GNADCB
iQKBgQC5Nxsk6WjeaYazRYiGxHZ5G3FXSlSjV7lZeebItdEPzO8kVPIGCSTy/M5X
Nnpp3uVDFXQub0/O5t9Y6wcuqpUGMOV+XL7MZqSZlodXm0XhNYzCAjZ+URNjTHGP
NXIqdDEG5Ba8SXMOfY6H97+QxugZoAMFZ+N83ggr12IYNO/FbQIDAQABo3MwcTAO
BgNVHQ8BAf8EBAMCAqQwEwYDVR0lBAwwCgYIKwYBBQUHAwEwDwYDVR0TAQH/BAUw
AwEB/zA5BgNVHREEMjAwgglsb2NhbGhvc3SCC2V4YW1wbGUuY29thwR/AAABhxAA
AAAAAAAAAAAAAAAAAAABMA0GCSqGSIb3DQEBCwUAA4GBAE5dr9q7ORmKZ7yZqeSL
305armc13A7UxffUajeJFujpl2jOqnb5PuKJ7fn5HQKGB0qSq3IHsFua2WONXcTW
Vn4gS0k50IaDpW+yl+ArIo0QwbjPIAcFysX10p9dVO7A1uEpHbRDzefem6r9uVGk
i7dOLEoC8hkfk6nJsNEIEqu6
-----END CERTIFICATE-----`)
	WssClientCRTFile = "/tmp/client.crt"
)

func DownloadFile(filepath string, content []byte) error {
	// Create the file
	out, err := os.Create(filepath)
	if err != nil {
		return err
	}
	defer func() { _ = out.Close() }()

	// Write the body to file
	_, err = out.Write(content)
	return err
}

func TestBuildWSSClientTLSConfig(t *testing.T) {
	t.Run("system roots", func(t *testing.T) {
		config, err := (&client{}).buildWSSClientTLSConfig()
		if err != nil {
			t.Fatal(err)
		}
		if config.RootCAs != nil {
			t.Fatal("RootCAs must be nil when no custom root certificate is configured")
		}
		if config.MinVersion != tls.VersionTLS12 {
			t.Fatalf("MinVersion = %d, want TLS 1.2 (%d)", config.MinVersion, tls.VersionTLS12)
		}
	})

	t.Run("custom root certificate", func(t *testing.T) {
		certPath := filepath.Join(t.TempDir(), "root.crt")
		if err := os.WriteFile(certPath, WssClientCRT, 0o600); err != nil {
			t.Fatal(err)
		}
		config, err := (&client{ClientOptions: ClientOptions{cert: certPath}}).buildWSSClientTLSConfig()
		if err != nil {
			t.Fatal(err)
		}
		if config.RootCAs == nil {
			t.Fatal("RootCAs is nil with a configured root certificate")
		}
		if len(config.Certificates) != 0 {
			t.Fatalf("client Certificates contains %d entries, want 0 for a root-only option", len(config.Certificates))
		}
		if config.MinVersion != tls.VersionTLS12 {
			t.Fatalf("MinVersion = %d, want TLS 1.2 (%d)", config.MinVersion, tls.VersionTLS12)
		}
	})

	t.Run("invalid PEM", func(t *testing.T) {
		certPath := filepath.Join(t.TempDir(), "invalid.crt")
		if err := os.WriteFile(certPath, []byte("not a certificate"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := (&client{ClientOptions: ClientOptions{cert: certPath}}).buildWSSClientTLSConfig(); err == nil {
			t.Fatal("invalid PEM returned nil error")
		}
	})

	t.Run("missing file", func(t *testing.T) {
		certPath := filepath.Join(t.TempDir(), "missing.crt")
		if _, err := (&client{ClientOptions: ClientOptions{cert: certPath}}).buildWSSClientTLSConfig(); err == nil {
			t.Fatal("missing root certificate returned nil error")
		}
	})
}

func TestNewWSSClient(t *testing.T) {
	var (
		err              error
		server           Server
		serverMsgHandler MessageHandler
	)

	_ = os.Remove(WssServerCRTFile)
	err = DownloadFile(WssServerCRTFile, WssServerCRT)
	assert.Nil(t, err)
	defer func() { _ = os.Remove(WssServerCRTFile) }()

	_ = os.Remove(WssServerKEYFile)
	err = DownloadFile(WssServerKEYFile, WssServerKEY)
	assert.Nil(t, err)
	defer func() { _ = os.Remove(WssServerKEYFile) }()

	_ = os.Remove(WssClientCRTFile)
	err = DownloadFile(WssClientCRTFile, WssClientCRT)
	assert.Nil(t, err)
	defer func() { _ = os.Remove(WssClientCRTFile) }()

	addr := "127.0.0.1:63450"
	path := "/hello"
	func() {
		server = NewWSSServer(
			WithLocalAddress(addr),
			WithWebsocketServerPath(path),
			WithWebsocketServerCert(WssServerCRTFile),
			WithWebsocketServerPrivateKey(WssServerKEYFile),
		)
		newServerSession := func(session Session) error {
			return newSessionCallback(session, &serverMsgHandler)
		}
		go server.RunEventLoop(newServerSession)
	}()
	time.Sleep(1e9)

	client := NewWSSClient(
		WithServerAddress("wss://"+addr+path),
		WithConnectionNumber(1),
		WithRootCertificateFile(WssClientCRTFile),
	)

	var msgHandler MessageHandler
	cb := func(session Session) error {
		return newSessionCallback(session, &msgHandler)
	}

	client.RunEventLoop(cb)
	time.Sleep(1e9)

	assert.Equal(t, 1, msgHandler.SessionNumber())
	client.Close()
	assert.True(t, client.IsClosed())
	assert.False(t, server.IsClosed())
	// time.Sleep(1000e9)
	// server.Close()
	// assert.True(t, server.IsClosed())
}

// wsEchoMsgListener reports the length of every pkg the session delivers.
type wsEchoMsgListener struct{ echoed chan<- int }

func (*wsEchoMsgListener) OnOpen(Session) error   { return nil }
func (*wsEchoMsgListener) OnClose(Session)        {}
func (*wsEchoMsgListener) OnError(Session, error) {}
func (*wsEchoMsgListener) OnCron(Session)         {}
func (l *wsEchoMsgListener) OnMessage(_ Session, pkg any) {
	body, _ := pkg.(string)
	l.echoed <- len(body)
}

// TestWSClientReadLimitFollowsSetMaxMsgLen pins that a websocket client actually
// gets the maxMsgLen its NewSessionCallback asks for. gorilla's read limit can
// only change before the first read, and the client used to set it while
// dialing - before the callback ran - so it stayed at the 4KB default and any
// larger message was rejected with "read limit exceeded".
func TestWSClientReadLimitFollowsSetMaxMsgLen(t *testing.T) {
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			messageType, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if err := conn.WriteMessage(messageType, data); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	// above the 4KB default maxMsgLen, below what the callback asks for
	const payloadSize = 8 << 10
	echoed := make(chan int, 4)
	sessionCh := make(chan Session, 1)

	client := NewWSClient(
		WithServerAddress("ws"+strings.TrimPrefix(srv.URL, "http")),
		WithConnectionNumber(1),
	)
	defer client.Close()

	client.RunEventLoop(func(ss Session) error {
		ss.SetReader(wholeFrameReader{})
		ss.SetWriter(timeoutTestWriter{})
		ss.SetEventListener(&wsEchoMsgListener{echoed: echoed})
		ss.SetMaxMsgLen(64 << 10)
		sessionCh <- ss
		return nil
	})

	var ss Session
	select {
	case ss = <-sessionCh:
	case <-time.After(5 * time.Second):
		t.Fatal("client session did not come up")
	}

	if _, err := ss.WriteBytes(make([]byte, payloadSize)); err != nil {
		t.Fatalf("WriteBytes: %v", err)
	}

	select {
	case n := <-echoed:
		if n != payloadSize {
			t.Fatalf("echoed pkg length = %d, want %d", n, payloadSize)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no echo for a payload above the 4KB default: the client read limit did not follow SetMaxMsgLen")
	}
}

// Regression test for #125: newClient only validated number/addr, so
// sslEnabled without a tlsConfigBuilder reached dialTCP, which runs inside the
// reconnect goroutine - a nil-pointer panic there is unrecoverable and appears
// as an unrelated crash. The combination is now rejected synchronously, with a
// message naming the missing option.
func TestNewClientSSLRequiresTLSConfigBuilder(t *testing.T) {
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("NewTCPClient(sslEnabled, no tlsConfigBuilder) did not panic")
		}
		if !strings.Contains(fmt.Sprint(r), "tlsConfigBuilder") {
			t.Fatalf("panic value %v does not name the missing option", r)
		}
	}()

	NewTCPClient(
		WithServerAddress("127.0.0.1:1"),
		WithConnectionNumber(1),
		WithClientSslEnabled(true),
	)
}

// TestSSLFlagIsOnlyRequiredWhereItIsRead pins the scope of the check above:
// sslEnabled is consumed by dialTCP alone - dialWSS takes its trust collection
// from WithRootCertificateFile, and dialWS/dialUDP do not use TLS - so asking for
// it on those clients must not turn a configuration that always worked into a
// construction panic.
func TestSSLFlagIsOnlyRequiredWhereItIsRead(t *testing.T) {
	NewWSClient(WithServerAddress("ws://127.0.0.1:1"), WithConnectionNumber(1), WithClientSslEnabled(true))
	NewUDPClient(WithServerAddress("127.0.0.1:1"), WithConnectionNumber(1), WithClientSslEnabled(true))
	// wss needs a trust collection of its own; the path is never read during
	// construction, so the repository fixture is enough here
	NewWSSClient(
		WithServerAddress("wss://127.0.0.1:1"),
		WithConnectionNumber(1),
		WithClientSslEnabled(true),
		WithRootCertificateFile("../examples/profiles/wss/server_cert/server.crt"),
	)
}

// TestWSClientDialTimesOut covers a peer that completes the tcp handshake and
// then never answers the upgrade - a hung load balancer, a half-dead process. A
// zero-value websocket.Dialer derives no deadline of its own, so the dial used to
// block forever: the reconnect loop could not back off, RunEventLoop never
// returned and Close() could not interrupt it. dialWS must now wait out
// connectTimeout and report the failure.
func TestWSClientDialTimesOut(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = ln.Close() }()
	// accept and hold: the tcp connection succeeds, the http upgrade never does.
	// The accepted connections are handed over so the test can close them:
	// closing the listener does not close a connection that was already
	// accepted, and an unconsumed net.Conn keeps its descriptor until the
	// finalizer runs.
	accepted := make(chan net.Conn, 4)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			accepted <- conn
		}
	}()
	t.Cleanup(func() {
		for {
			select {
			case conn := <-accepted:
				_ = conn.Close()
			default:
				return
			}
		}
	})

	c := newClient(WS_CLIENT, WithServerAddress("ws://"+ln.Addr().String()), WithConnectionNumber(1))
	done := make(chan Session, 1)
	start := time.Now()
	go func() { done <- c.dialWS() }()

	select {
	case ss := <-done:
		if ss != nil {
			t.Fatalf("dialWS returned session %v for a peer that never answered the upgrade", ss)
		}
		if elapsed := time.Since(start); elapsed <= connectTimeout {
			t.Fatalf("dialWS returned after %v, before the %v handshake timeout: it did not reach the peer", elapsed, connectTimeout)
		}
	case <-time.After(connectTimeout + 10*time.Second):
		t.Fatal("dialWS did not return within 10s of connectTimeout: the websocket dial has no deadline")
	}
}

// wholeBufferReadWriter hands whatever sits in the read buffer to OnMessage as a
// single package. The framing is not the subject here, and PackageHandler, which
// the other tests use, always reports "not enough data" and therefore never
// delivers a package.
type wholeBufferReadWriter struct{}

func (wholeBufferReadWriter) Read(_ Session, data []byte) (any, int, error) {
	if len(data) == 0 {
		return nil, 0, nil
	}
	buf := make([]byte, len(data))
	copy(buf, data)

	return buf, len(data), nil
}

func (wholeBufferReadWriter) Write(_ Session, pkg any) ([]byte, error) {
	b, _ := pkg.([]byte)

	return b, nil
}

// echoBytesListener records the length of every package it receives and writes it
// back.
type echoBytesListener struct {
	MessageHandler

	received chan int
}

func (l *echoBytesListener) OnMessage(ss Session, pkg any) {
	if b, ok := pkg.([]byte); ok {
		select {
		case l.received <- len(b):
		default:
		}

		_, _ = ss.WriteBytes(b)
	}
}

// recordingListener keeps the session it opened and signals when that session
// closes.
type recordingListener struct {
	MessageHandler

	mu      sync.Mutex
	session Session
	closed  chan struct{}
}

func newRecordingListener() *recordingListener {
	return &recordingListener{closed: make(chan struct{}, 4)}
}

func (l *recordingListener) OnOpen(ss Session) error {
	l.mu.Lock()
	l.session = ss
	l.mu.Unlock()

	return nil
}

func (l *recordingListener) OnClose(Session) {
	select {
	case l.closed <- struct{}{}:
	default:
	}
}

func (l *recordingListener) waitForSession(t *testing.T) Session {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for {
		l.mu.Lock()
		ss := l.session
		l.mu.Unlock()
		if ss != nil {
			return ss
		}
		if time.Now().After(deadline) {
			t.Fatal("the ws client never opened a session")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// startWSEchoServer runs a getty ws server that records and echoes every package
// it receives, with maxMsgLen as its read limit, and returns the address to dial.
// It listens on an ephemeral port: a hard-coded one makes the test fail when
// anything else on the machine holds it, and the failure then surfaces as a dial
// that never opens a session.
func startWSEchoServer(t *testing.T, path string, maxMsgLen int) (string, *echoBytesListener) {
	t.Helper()

	listener := &echoBytesListener{received: make(chan int, 4)}
	server := newServer(WS_SERVER, WithLocalAddress("127.0.0.1:0"), WithWebsocketServerPath(path))
	server.RunEventLoop(func(ss Session) error {
		ss.SetPkgHandler(wholeBufferReadWriter{})
		ss.SetEventListener(listener)
		ss.SetMaxMsgLen(maxMsgLen)
		ss.SetReadTimeout(5 * time.Second)
		ss.SetWriteTimeout(5 * time.Second)

		return nil
	})
	t.Cleanup(server.Close)

	addr := server.Listener().Addr().String()
	waitForTCPListener(t, addr)
	return addr, listener
}

// waitForTCPListener blocks until addr accepts a TCP connection. RunEventLoop
// publishes the listener synchronously but starts the HTTP serve goroutine
// asynchronously, so sleeping for a fixed interval is both slower than needed
// on an idle machine and flaky on a loaded one.
func waitForTCPListener(t *testing.T, addr string) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("ws listener at %s did not become ready: %v", addr, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// startWSClient connects a getty ws client and returns the session it opened.
// maxMsgLen is the client's receive limit; maxWriteMsgLen is the optional
// outbound websocket per-message limit (0 means unlimited).
func startWSClient(t *testing.T, addr, path string, maxMsgLen, maxWriteMsgLen int, listener *recordingListener) Session {
	t.Helper()

	client := NewWSClient(WithServerAddress("ws://"+addr+path), WithConnectionNumber(1))
	client.RunEventLoop(func(ss Session) error {
		ss.SetPkgHandler(wholeBufferReadWriter{})
		ss.SetEventListener(listener)
		ss.SetMaxMsgLen(maxMsgLen)
		if maxWriteMsgLen > 0 {
			ss.SetMaxWriteMsgLen(maxWriteMsgLen)
		}
		ss.SetReadTimeout(5 * time.Second)
		ss.SetWriteTimeout(5 * time.Second)

		return nil
	})
	t.Cleanup(client.Close)

	return listener.waitForSession(t)
}

// TestWebsocketLargePayloadStaysOneMessage is the getty-to-getty case this PR's ws
// change needs: a payload above maxPacketLen leaves as a single websocket message.
// Before the fix WriteBytes fragmented it into 16 KiB pieces, so the peer - whose
// reader has no cross-message buffering - was handed two packages instead of one,
// and a 20 KiB payload never arrived whole. The write goes one way on purpose: the
// client side read limit ordering is what #144 fixes, and the property under test
// here is on the writing side.
func TestWebsocketLargePayloadStaysOneMessage(t *testing.T) {
	const (
		path      = "/large"
		maxMsgLen = 64 * 1024
		payload   = 20 * 1024
	)

	addr, server := startWSEchoServer(t, path, maxMsgLen)
	session := startWSClient(t, addr, path, maxMsgLen, 0, newRecordingListener())

	if _, err := session.WriteBytes(make([]byte, payload)); err != nil {
		t.Fatalf("WriteBytes(%d) = %v", payload, err)
	}

	select {
	case length := <-server.received:
		if length != payload {
			t.Fatalf("the peer received a %d byte package, want %d: the payload was split into several messages", length, payload)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the large payload never arrived")
	}

	// and it was one message, not a first fragment followed by the rest
	select {
	case length := <-server.received:
		t.Fatalf("a second package of %d bytes arrived: the payload was fragmented", length)
	case <-time.After(300 * time.Millisecond):
	}
}

// TestWebsocketWriteLimitIsIndependentOfReceiveLimit is the regression case for
// reusing maxMsgLen as an outbound limit: a session may keep a 4 KiB receive
// limit while sending a larger message to a peer that accepts it. Only an
// explicit SetMaxWriteMsgLen may reject the write.
func TestWebsocketWriteLimitIsIndependentOfReceiveLimit(t *testing.T) {
	const (
		path        = "/write-independent"
		serverLimit = 64 * 1024
		clientLimit = 4 * 1024
		payload     = 8 * 1024
	)

	addr, server := startWSEchoServer(t, path, serverLimit)
	session := startWSClient(t, addr, path, clientLimit, 0, newRecordingListener())

	if _, err := session.WriteBytes(make([]byte, payload)); err != nil {
		t.Fatalf("WriteBytes(%d) with a %d byte receive limit and no write limit = %v",
			payload, clientLimit, err)
	}
	select {
	case length := <-server.received:
		if length != payload {
			t.Fatalf("the peer received a %d byte package, want %d", length, payload)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the payload crossed the receive limit check but never reached the peer")
	}
}

// TestWebsocketPayloadAboveWriteLimitIsRejectedLocally pins the sender's half of
// the ws size contract. gorilla applies the read limit per message, so a payload
// above the peer's read limit does not arrive truncated, it makes the peer fail
// the connection; the sender can reject the write before that happens when it
// knows the peer's limit. The write limit is configured independently of the
// local receive limit.
func TestWebsocketPayloadAboveWriteLimitIsRejectedLocally(t *testing.T) {
	const (
		path        = "/limit"
		maxMsgLen   = 4096
		maxWriteLen = 4096
	)

	addr, server := startWSEchoServer(t, path, maxMsgLen)
	listener := newRecordingListener()
	session := startWSClient(t, addr, path, maxMsgLen, maxWriteLen, listener)

	// at the limit: written and echoed
	if _, err := session.WriteBytes(make([]byte, maxWriteLen)); err != nil {
		t.Fatalf("WriteBytes(%d) = %v, want a payload at the write limit to be written", maxWriteLen, err)
	}
	select {
	case length := <-server.received:
		if length != maxWriteLen {
			t.Fatalf("the peer received a %d byte package, want %d", length, maxWriteLen)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the payload at the write limit did not arrive")
	}

	// one byte above it: refused before anything goes out
	if _, err := session.WriteBytes(make([]byte, maxWriteLen+1)); err == nil {
		t.Fatal("WriteBytes wrote a payload above maxWriteMsgLen and made the peer fail the connection")
	}
	select {
	case length := <-server.received:
		t.Fatalf("an oversized payload still reached the peer as a %d byte package", length)
	case <-time.After(300 * time.Millisecond):
	}

	// and the connection is intact, so the caller can keep using it
	if _, err := session.WriteBytes(make([]byte, 16)); err != nil {
		t.Fatalf("a payload below the limit after a rejected one = %v", err)
	}
	select {
	case length := <-server.received:
		if length != 16 {
			t.Fatalf("the peer received a %d byte package after the rejection, want 16", length)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the connection did not survive a rejected payload")
	}

	// a batch stops at the offending package and reports the delivered prefix
	n, err := session.WriteBytesArray([]byte("ok"), make([]byte, maxWriteLen+1), []byte("never"))
	if err == nil {
		t.Fatal("WriteBytesArray accepted a batch with an oversized package")
	}
	if n != 2 {
		t.Fatalf("WriteBytesArray reported %d bytes before the oversized package, want 2", n)
	}
	select {
	case length := <-server.received:
		if length != 2 {
			t.Fatalf("the peer received a %d byte package from the batch prefix, want 2", length)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the batch prefix never arrived")
	}
}

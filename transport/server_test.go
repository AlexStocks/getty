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
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

import (
	"github.com/gorilla/websocket"

	"github.com/stretchr/testify/assert"
)

import (
	logutil "github.com/AlexStocks/getty/util"
)

type listenerTLSConfigBuilder struct {
	config *tls.Config
	err    error
	calls  int
}

// BuildTlsConfig records each invocation and returns the configured test result.
func (b *listenerTLSConfigBuilder) BuildTlsConfig() (*tls.Config, error) {
	b.calls++
	return b.config, b.err
}

// TestTCPListenerRejectsInvalidTLSConfig verifies that invalid TLS configurations
// fail without publishing a listener for empty, bare-IP, and explicit addresses.
func TestTCPListenerRejectsInvalidTLSConfig(t *testing.T) {
	buildErr := errors.New("test certificate failure")
	for _, address := range []string{"", "127.0.0.1", "127.0.0.1:0"} {
		for _, test := range []struct {
			name   string
			config *tls.Config
			err    error
		}{
			{name: "builder error", err: buildErr},
			{name: "nil config"},
			{name: "no certificate", config: &tls.Config{}},
		} {
			t.Run(address+"/"+test.name, func(t *testing.T) {
				builder := &listenerTLSConfigBuilder{config: test.config, err: test.err}
				srv := newServer(TCP_SERVER, WithLocalAddress(address),
					WithServerSslEnabled(true), WithServerTlsConfigBuilder(builder))
				t.Cleanup(srv.Close)

				err := srv.listenTCP()
				if err == nil {
					t.Fatal("listenTCP accepted an invalid TLS configuration")
				}
				if test.err != nil && !errors.Is(err, test.err) {
					t.Fatalf("listenTCP error = %v, want %v", err, test.err)
				}
				if builder.calls != 1 {
					t.Fatalf("TLS builder calls = %d, want 1", builder.calls)
				}
				if srv.Listener() != nil {
					t.Fatal("listenTCP published a listener despite an invalid TLS configuration")
				}
			})
		}
	}
}

// TestTCPListenerTransport verifies plain TCP and certificate-verified TLS
// communication for empty, bare-IP, and explicit addresses.
func TestTCPListenerTransport(t *testing.T) {
	ca := newTestCertificateAuthority(t)
	certificate := ca.issue(t, "getty test server", true)
	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)

	for _, address := range []string{"", "127.0.0.1", "127.0.0.1:0"} {
		for _, secure := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/TLS=%t", address, secure), func(t *testing.T) {
				builder := &listenerTLSConfigBuilder{config: &tls.Config{
					Certificates: []tls.Certificate{certificate},
					MinVersion:   tls.VersionTLS12,
				}}
				srv := newServer(TCP_SERVER, WithLocalAddress(address),
					WithServerSslEnabled(secure), WithServerTlsConfigBuilder(builder))
				t.Cleanup(srv.Close)
				if err := srv.listenTCP(); err != nil {
					t.Fatal(err)
				}
				wantCalls := 0
				if secure {
					wantCalls = 1
				}
				if builder.calls != wantCalls {
					t.Fatalf("TLS builder calls = %d, want %d", builder.calls, wantCalls)
				}

				listener := srv.Listener()
				addr := listener.Addr().(*net.TCPAddr)
				if addr.Port == 0 {
					t.Fatal("listenTCP did not allocate a port")
				}
				if address != "" && !addr.IP.Equal(net.ParseIP("127.0.0.1")) {
					t.Fatalf("listener address = %v, want loopback", addr)
				}
				payload := []byte("hello")
				received := make(chan error, 1)
				go func() {
					conn, err := listener.Accept()
					if err != nil {
						received <- err
						return
					}
					defer func() { _ = conn.Close() }()
					if _, isTLS := conn.(*tls.Conn); isTLS != secure {
						received <- fmt.Errorf("accepted connection type = %T, TLS enabled = %t", conn, secure)
						return
					}
					if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
						received <- err
						return
					}
					buf := make([]byte, len(payload))
					_, err = io.ReadFull(conn, buf)
					if err == nil && !bytes.Equal(buf, payload) {
						err = fmt.Errorf("received %q, want %q", buf, payload)
					}
					received <- err
				}()

				dialer := &net.Dialer{Timeout: 3 * time.Second}
				peer := net.JoinHostPort("127.0.0.1", fmt.Sprint(addr.Port))
				var conn net.Conn
				var err error
				if secure {
					conn, err = tls.DialWithDialer(dialer, "tcp", peer, &tls.Config{
						RootCAs: roots, MinVersion: tls.VersionTLS12,
					})
				} else {
					conn, err = dialer.Dial("tcp", peer)
				}
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = conn.Close() }()
				if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
					t.Fatal(err)
				}
				if _, err := conn.Write(payload); err != nil {
					t.Fatal(err)
				}
				if err := <-received; err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func testTCPServer(t *testing.T, address string) {
	var (
		server           *server
		serverMsgHandler MessageHandler
	)

	func() {
		server = newServer(
			TCP_SERVER,
			WithLocalAddress(address),
		)
		newServerSession := func(session Session) error {
			return newSessionCallback(session, &serverMsgHandler)
		}
		server.RunEventLoop(newServerSession)
		assert.True(t, server.ID() > 0)
		assert.True(t, server.EndPointType() == TCP_SERVER)
		assert.NotNil(t, server.Listener())
		assert.Nil(t, server.PacketConn())
	}()
	time.Sleep(500e6)

	addr := server.streamListener.Addr().String()
	t.Logf("@address:%s, tcp server addr: %v", address, addr)
	clt := newClient(TCP_CLIENT,
		WithServerAddress(addr),
		WithReconnectInterval(5e8),
		WithConnectionNumber(1),
	)
	assert.NotNil(t, clt)
	assert.True(t, clt.ID() > 0)
	assert.Equal(t, clt.EndPointType(), TCP_CLIENT)

	var msgHandler MessageHandler
	cb := func(session Session) error {
		return newSessionCallback(session, &msgHandler)
	}

	clt.RunEventLoop(cb)
	time.Sleep(1e9)

	assert.Equal(t, 1, msgHandler.SessionNumber())
	clt.Close()
	assert.True(t, clt.IsClosed())

	server.Close()
	assert.True(t, server.IsClosed())
}

// testTCPTlsServer connects Getty client and server sessions over mutual TLS
// using certificates issued by a temporary test certificate authority.
func testTCPTlsServer(t *testing.T, address string) {
	t.Helper()

	var (
		server           *server
		serverMsgHandler MessageHandler
	)
	ca := newTestCertificateAuthority(t)
	dir := t.TempDir()
	serverPemPath, serverKeyPath := writeTLSPair(t, dir, "server", ca.issue(t, "getty test server", true))
	clientPemPath, clientKeyPath := writeTLSPair(t, dir, "client", ca.issue(t, "getty test client", false))
	caPemPath := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caPemPath, ca.pem, 0o600); err != nil {
		t.Fatal(err)
	}

	configBuilder := &ServerTlsConfigBuilder{
		ServerKeyCertChainPath:        serverPemPath,
		ServerPrivateKeyPath:          serverKeyPath,
		ServerTrustCertCollectionPath: caPemPath,
	}

	func() {
		server = newServer(
			TCP_SERVER,
			WithLocalAddress(address),
			WithServerSslEnabled(true),
			WithServerTlsConfigBuilder(configBuilder),
		)
		newServerSession := func(session Session) error {
			return newSessionCallback(session, &serverMsgHandler)
		}
		server.RunEventLoop(newServerSession)
		assert.True(t, server.ID() > 0)
		assert.True(t, server.EndPointType() == TCP_SERVER)
		assert.NotNil(t, server.Listener())
		assert.Nil(t, server.PacketConn())
	}()
	time.Sleep(500e6)

	addr := server.streamListener.Addr().String()
	t.Logf("@address:%s, tcp server addr: %v", address, addr)
	clientConfig := &ClientTlsConfigBuilder{
		ClientKeyCertChainPath:        clientPemPath,
		ClientTrustCertCollectionPath: caPemPath,
		ClientPrivateKeyPath:          clientKeyPath,
	}

	clt := newClient(TCP_CLIENT,
		WithServerAddress(addr),
		WithReconnectInterval(5e8),
		WithConnectionNumber(1),
		WithClientSslEnabled(true),
		WithClientTlsConfigBuilder(clientConfig),
	)
	assert.NotNil(t, clt)
	assert.True(t, clt.ID() > 0)
	assert.Equal(t, clt.EndPointType(), TCP_CLIENT)

	var msgHandler MessageHandler
	cb := func(session Session) error {
		return newSessionCallback(session, &msgHandler)
	}

	clt.RunEventLoop(cb)
	time.Sleep(1e9)

	assert.Equal(t, 1, msgHandler.SessionNumber())
	clt.Close()
	assert.True(t, clt.IsClosed())

	server.Close()
	assert.True(t, server.IsClosed())
}

func testUDPServer(t *testing.T, address string) {
	var (
		server           *server
		serverMsgHandler MessageHandler
	)
	func() {
		server = newServer(
			UDP_ENDPOINT,
			WithLocalAddress(address),
		)
		newServerSession := func(session Session) error {
			return newSessionCallback(session, &serverMsgHandler)
		}
		server.RunEventLoop(newServerSession)
		assert.True(t, server.ID() > 0)
		assert.True(t, server.EndPointType() == UDP_ENDPOINT)
		assert.NotNil(t, server.pktListener)
	}()
	time.Sleep(500e6)

	addr := server.pktListener.LocalAddr().String()
	t.Logf("@address:%s, udp server addr: %v", address, addr)
}

func TestServerCloseKeepsPublishedListener(t *testing.T) {
	t.Run("TCP", func(t *testing.T) {
		server := newServer(TCP_SERVER, WithLocalAddress("127.0.0.1:0"))
		if err := server.listen(); err != nil {
			t.Fatal(err)
		}
		listener := server.Listener()
		if listener == nil {
			t.Fatal("listen did not publish the TCP listener")
		}

		server.Close()

		if got := server.Listener(); got != listener {
			t.Fatalf("Listener() after Close = %v, want the published listener %v", got, listener)
		}
	})

	t.Run("UDP", func(t *testing.T) {
		server := newServer(UDP_ENDPOINT, WithLocalAddress("127.0.0.1:0"))
		if err := server.listen(); err != nil {
			t.Fatal(err)
		}
		listener := server.PacketConn()
		if listener == nil {
			t.Fatal("listen did not publish the UDP listener")
		}

		server.Close()

		if got := server.PacketConn(); got != listener {
			t.Fatalf("PacketConn() after Close = %v, want the published listener %v", got, listener)
		}
	})
}

func TestServerClosePreventsLateListenerPublication(t *testing.T) {
	t.Run("already closed", func(t *testing.T) {
		server := newServer(TCP_SERVER, WithLocalAddress("127.0.0.1:0"))
		server.Close()
		server.RunEventLoop(func(Session) error { return nil })
		if server.Listener() != nil {
			t.Fatal("closed server opened a listener")
		}
	})

	t.Run("TCP", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		server := newServer(TCP_SERVER)
		server.lock.Lock()
		closeDone := make(chan struct{})
		go func() {
			server.Close()
			close(closeDone)
		}()
		select {
		case <-server.done:
		case <-time.After(time.Second):
			server.lock.Unlock()
			t.Fatal("Close did not start shutdown")
		}

		publishDone := make(chan error, 1)
		go func() {
			publishDone <- server.publishStreamListener(listener)
		}()
		server.lock.Unlock()

		if err := <-publishDone; !errors.Is(err, errServerClosed) {
			t.Fatalf("publishStreamListener returned %v, want %v", err, errServerClosed)
		}
		<-closeDone
		if server.Listener() != nil {
			t.Fatal("closed server published a late TCP listener")
		}
		if _, err := listener.Accept(); err == nil {
			t.Fatal("late TCP listener remained open after rejected publication")
		}
	})

	t.Run("UDP", func(t *testing.T) {
		listener, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		server := newServer(UDP_ENDPOINT)
		server.lock.Lock()
		closeDone := make(chan struct{})
		go func() {
			server.Close()
			close(closeDone)
		}()
		select {
		case <-server.done:
		case <-time.After(time.Second):
			server.lock.Unlock()
			t.Fatal("Close did not start shutdown")
		}

		publishDone := make(chan error, 1)
		go func() {
			publishDone <- server.publishPacketListener(listener)
		}()
		server.lock.Unlock()

		if err := <-publishDone; !errors.Is(err, errServerClosed) {
			t.Fatalf("publishPacketListener returned %v, want %v", err, errServerClosed)
		}
		<-closeDone
		if server.PacketConn() != nil {
			t.Fatal("closed server published a late UDP listener")
		}
		if _, _, err := listener.ReadFrom(make([]byte, 1)); err == nil {
			t.Fatal("late UDP listener remained open after rejected publication")
		}
	})
}

// TestServer exercises TCP and UDP listeners with automatically assigned ports
// and a TLS-enabled TCP server bound to a bare IP address.
func TestServer(t *testing.T) {
	var addr string

	testTCPServer(t, addr)
	testUDPServer(t, addr)

	addr = "127.0.0.1:0"
	testTCPServer(t, addr)
	testUDPServer(t, addr)

	addr = "127.0.0.1"
	testTCPServer(t, addr)
	testUDPServer(t, addr)
	testTCPTlsServer(t, addr)
}

// Regression test for #97: normal WSS shutdown must not panic on http.ErrServerClosed.
func TestWSSServerCloseDoesNotPanic(t *testing.T) {
	certPath, err := filepath.Abs("../examples/profiles/wss/server_cert/server.crt")
	if err != nil {
		t.Fatal(err)
	}
	keyPath, err := filepath.Abs("../examples/profiles/wss/server_cert/server.key")
	if err != nil {
		t.Fatal(err)
	}

	server := newServer(
		WSS_SERVER,
		WithLocalAddress("127.0.0.1:0"),
		WithWebsocketServerPath("/ws"),
		WithWebsocketServerCert(certPath),
		WithWebsocketServerPrivateKey(keyPath),
	)
	server.RunEventLoop(func(Session) error { return nil })

	closeServer := func() {
		t.Helper()
		closed := make(chan struct{})
		go func() {
			server.Close()
			close(closed)
		}()
		select {
		case <-closed:
		case <-time.After(2 * time.Second):
			t.Error("WSS server Close did not return")
		}
	}
	defer func() {
		if !server.IsClosed() {
			closeServer()
		}
	}()

	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatal(err)
	}
	rootCAs := x509.NewCertPool()
	if !rootCAs.AppendCertsFromPEM(certPEM) {
		t.Fatal("failed to parse WSS server certificate")
	}
	clientConn, err := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp", server.Listener().Addr().String(), &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    rootCAs,
	})
	if err != nil {
		t.Fatalf("TLS handshake with WSS server failed: %v", err)
	}
	if err := clientConn.Close(); err != nil {
		t.Fatalf("close TLS client connection: %v", err)
	}

	closeServer()
}

func TestWSServeWSRequestClosesSelfConnectConn(t *testing.T) {
	server := newServer(WS_SERVER, WithWebsocketServerPath("/ws"))
	newSessionCalled := false
	handler := newWSHandler(server, func(Session) error {
		newSessionCalled = true
		return errors.New("self-connect request should not create session")
	})

	conn := &selfConnectConn{addr: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 65000}}
	rw := &hijackResponseWriter{
		header: make(http.Header),
		conn:   conn,
	}
	ctx := context.WithValue(context.Background(), wsServerConnKey{}, net.Conn(conn))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")

	handler.serveWSRequest(rw, req)

	if !strings.HasPrefix(conn.writes.String(), "HTTP/1.1 101 Switching Protocols\r\n") {
		t.Fatalf("expected websocket upgrade to succeed, got response %q", conn.writes.String())
	}
	if newSessionCalled {
		t.Fatal("expected self-connect websocket request to be rejected before session creation")
	}
	if !conn.closed {
		t.Fatal("expected self-connect websocket connection to be closed")
	}
	if len(server.wsConns) != 0 {
		t.Fatal("rejected WebSocket connection is still registered")
	}
}

func TestWebsocketHandlerRequiresTransport(t *testing.T) {
	srv := newServer(WS_SERVER, WithWebsocketServerPath("/ws"))
	defer srv.Close()
	handler := newWSHandler(srv, func(Session) error {
		t.Fatal("created session without a transport")
		return nil
	})
	response := httptest.NewRecorder()
	handler.serveWSRequest(response, httptest.NewRequest(http.MethodGet, "/ws", nil))
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("handler returned status %d, want %d", response.Code, http.StatusInternalServerError)
	}
}

func TestWebsocketServerDefaultTimeouts(t *testing.T) {
	for _, kind := range []EndPointType{WS_SERVER, WSS_SERVER} {
		srv := newServer(kind, WithWebsocketServerPath("/ws"),
			WithWebsocketServerReadHeaderTimeout(0), WithWebsocketServerIdleTimeout(-time.Second),
			WithWebsocketServerHandshakeTimeout(0))
		assert.Equal(t, 5*time.Second, srv.readHeaderTimeout)
		assert.Equal(t, time.Minute, srv.idleTimeout)
		assert.Equal(t, 5*time.Second, srv.handshakeTimeout)
	}
}

type wsPipeListener struct {
	conn   net.Conn
	closed chan struct{}
	once   sync.Once
}

func (listener *wsPipeListener) Accept() (net.Conn, error) {
	if listener.conn != nil {
		conn := listener.conn
		listener.conn = nil
		return conn, nil
	}
	<-listener.closed
	return nil, net.ErrClosed
}

func (listener *wsPipeListener) Close() error {
	listener.once.Do(func() { close(listener.closed) })
	return nil
}

func (*wsPipeListener) Addr() net.Addr { return &net.TCPAddr{} }

func TestWebsocketServerDeadlines(t *testing.T) {
	const header = 15 * time.Second
	const idle = 20 * time.Second
	const handshake = 25 * time.Second
	const upgrade = "GET /ws HTTP/1.1\r\nHost: localhost\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n"
	for _, tt := range []struct {
		name      string
		request   string
		timeout   time.Duration
		keepAlive bool
		tls       bool
		shutdown  bool
	}{
		{name: "new", timeout: header},
		{name: "headers", request: "GET /ws HTTP/1.1\r\n", timeout: header},
		{name: "TLS handshake", tls: true, timeout: header},
		{name: "keep-alive", request: "GET /missing HTTP/1.1\r\nHost: localhost\r\n\r\n", keepAlive: true, timeout: idle},
		{name: "upgrade response", request: upgrade, timeout: handshake},
		{name: "close new", shutdown: true},
		{name: "close during headers", request: "GET /ws HTTP/1.1\r\n", shutdown: true},
		{name: "close during TLS", tls: true, shutdown: true},
		{name: "close during upgrade response", request: upgrade, shutdown: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				kind := WS_SERVER
				var config *tls.Config
				if tt.tls {
					kind = WSS_SERVER
					config = &tls.Config{MinVersion: tls.VersionTLS12}
				}
				srv := newServer(kind, WithWebsocketServerPath("/ws"),
					WithWebsocketServerReadHeaderTimeout(header), WithWebsocketServerIdleTimeout(idle),
					WithWebsocketServerHandshakeTimeout(handshake))
				local, peer := net.Pipe()
				defer func() { _ = peer.Close() }()
				srv.streamListener = &wsPipeListener{conn: &startupDistinctAddrConn{Conn: local}, closed: make(chan struct{})}
				srv.runWSEventLoop(func(Session) error { return errors.New("unexpected upgrade") }, config)
				defer srv.Close()
				if tt.request != "" {
					if _, err := io.WriteString(peer, tt.request); err != nil {
						t.Fatal(err)
					}
				}
				if tt.keepAlive {
					response, err := http.ReadResponse(bufio.NewReader(peer), nil)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = response.Body.Close() }()
					if _, err := io.Copy(io.Discard, response.Body); err != nil {
						t.Fatal(err)
					}
				}
				synctest.Wait()
				start := time.Now()
				if tt.shutdown {
					srv.Close()
					if elapsed := time.Since(start); elapsed > serverFastFailTimeout {
						t.Fatalf("Close took %v", elapsed)
					}
				} else {
					time.Sleep(tt.timeout - time.Millisecond)
					synctest.Wait()
					if err := peer.SetReadDeadline(time.Time{}); err != nil {
						t.Fatalf("pipe closed before the configured timeout: %v", err)
					}
					time.Sleep(time.Millisecond)
					synctest.Wait()
				}
				_ = peer.SetReadDeadline(time.Now().Add(time.Second))
				if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
					t.Fatalf("expected peer EOF, got %v", err)
				}
			})
		})
	}
}

func TestWebsocketServerCloseBoundsHTTPOverTLS(t *testing.T) {
	now := time.Now()
	ca := newTestCertificateAuthority(t)
	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	config := &tls.Config{Certificates: []tls.Certificate{ca.issue(t, "shutdown", true)}}
	clientConfig := &tls.Config{
		RootCAs:    roots,
		ServerName: "127.0.0.1",
		Time:       func() time.Time { return now },
	}

	for _, idle := range []bool{false, true} {
		t.Run(fmt.Sprintf("idle=%t", idle), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := newServer(WSS_SERVER, WithWebsocketServerPath("/ws"),
					WithWebsocketServerReadHeaderTimeout(time.Minute),
					WithWebsocketServerIdleTimeout(time.Minute))
				local, peer := net.Pipe()
				defer func() { _ = peer.Close() }()
				srv.streamListener = &wsPipeListener{conn: local, closed: make(chan struct{})}
				srv.runWSEventLoop(func(Session) error { return errors.New("unexpected upgrade") }, config)
				defer srv.Close()

				client := tls.Client(peer, clientConfig)
				if err := client.HandshakeContext(t.Context()); err != nil {
					t.Fatal(err)
				}
				request := "GET /missing HTTP/1.1\r\n"
				if idle {
					request += "Host: localhost\r\n\r\n"
				}
				if _, err := io.WriteString(client, request); err != nil {
					t.Fatal(err)
				}
				if idle {
					response, err := http.ReadResponse(bufio.NewReader(client), nil)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := io.Copy(io.Discard, response.Body); err != nil {
						t.Fatal(err)
					}
					if err := response.Body.Close(); err != nil {
						t.Fatal(err)
					}
				}

				// The TLS handshake is complete and the peer no longer reads,
				// so sending close_notify now would block on the pipe.
				synctest.Wait()
				start := time.Now()
				srv.Close()
				if elapsed := time.Since(start); elapsed > serverFastFailTimeout {
					t.Fatalf("HTTP shutdown took %v, want at most %v", elapsed, serverFastFailTimeout)
				}
				if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
					t.Fatalf("expected the HTTP transport to be closed, got %v", err)
				}
			})
		})
	}
}

func TestWebsocketServerUpgradedSession(t *testing.T) {
	for _, kind := range []EndPointType{WS_SERVER, WSS_SERVER} {
		t.Run(kind.String(), func(t *testing.T) {
			const timeout = 100 * time.Millisecond
			opts := []ServerOption{WithLocalAddress("127.0.0.1:0"), WithWebsocketServerPath("/ws"),
				WithWebsocketServerReadHeaderTimeout(timeout), WithWebsocketServerIdleTimeout(timeout),
				WithWebsocketServerHandshakeTimeout(timeout)}
			dialer := websocket.Dialer{HandshakeTimeout: 3 * time.Second}
			scheme := "ws"
			if kind == WSS_SERVER {
				scheme = "wss"
				ca := newTestCertificateAuthority(t)
				cert, key := writeTLSPair(t, t.TempDir(), "server", ca.issue(t, "websocket server", true))
				opts = append(opts, WithWebsocketServerCert(cert), WithWebsocketServerPrivateKey(key))
				roots := x509.NewCertPool()
				roots.AddCert(ca.cert)
				dialer.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
			}
			srv := newServer(kind, opts...)
			srv.RunEventLoop(func(ss Session) error {
				ss.SetPkgHandler(wholeBufferReadWriter{})
				ss.SetEventListener(&echoBytesListener{})
				return nil
			})
			defer srv.Close()
			peer, _, err := dialer.Dial(scheme+"://"+srv.Listener().Addr().String()+"/ws", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = peer.Close() }()
			time.Sleep(2 * timeout)
			if err := peer.WriteMessage(websocket.BinaryMessage, []byte("hello")); err != nil {
				t.Fatal(err)
			}
			_ = peer.SetReadDeadline(time.Now().Add(3 * time.Second))
			if _, reply, err := peer.ReadMessage(); err != nil || string(reply) != "hello" {
				t.Fatalf("echo after upgrade deadlines = %q, %v", reply, err)
			}
			srv.Close()
			assertWSCloseFrame(t, peer)
			assertPeerClosed(t, peer.UnderlyingConn(), "Server.Close after WebSocket upgrade")
		})
	}
}

// assertWSCloseFrame checks that the peer's next message is the server's
// normal WebSocket Close frame.
func assertWSCloseFrame(t *testing.T, peer *websocket.Conn) {
	t.Helper()

	_ = peer.SetReadDeadline(time.Now().Add(3 * time.Second))
	var closeErr *websocket.CloseError
	if _, _, err := peer.ReadMessage(); !errors.As(err, &closeErr) || closeErr.Code != websocket.CloseNormalClosure {
		t.Fatalf("expected a normal Close frame from Server.Close, got %v", err)
	}
}

// writeSignalConn reports the first connection write started after arming,
// which is how a test observes a writer blocked on a net.Pipe peer that never
// reads.
type writeSignalConn struct {
	startupDistinctAddrConn
	armed   atomic.Bool
	entered chan struct{}
	once    sync.Once
}

func (c *writeSignalConn) Write(p []byte) (int, error) {
	if c.armed.Load() {
		c.once.Do(func() { close(c.entered) })
	}
	return c.Conn.Write(p)
}

// TestWebsocketServerCloseSkipsStalledWriter: a writer blocked on a peer that
// stopped reading holds Gorilla's write lock, so shutdown can only attempt the
// Close frame. Server.Close() must give up at its budget instead of waiting for
// the writer, and must close the transport so the writer returns.
func TestWebsocketServerCloseSkipsStalledWriter(t *testing.T) {
	const upgrade = "GET /ws HTTP/1.1\r\nHost: localhost\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n"

	srv := newServer(WS_SERVER, WithWebsocketServerPath("/ws"),
		WithWebsocketServerReadHeaderTimeout(time.Minute), WithWebsocketServerIdleTimeout(time.Minute),
		WithWebsocketServerHandshakeTimeout(time.Minute))
	local, peer := net.Pipe()
	defer func() { _ = peer.Close() }()
	stalled := &writeSignalConn{startupDistinctAddrConn: startupDistinctAddrConn{Conn: local}, entered: make(chan struct{})}
	srv.streamListener = &wsPipeListener{conn: stalled, closed: make(chan struct{})}
	sessions := make(chan *gettyWSConn, 1)
	srv.runWSEventLoop(func(ss Session) error {
		ss.SetPkgHandler(wholeBufferReadWriter{})
		ss.SetEventListener(&echoBytesListener{})
		wsConn := ss.(*session).Connection.(*gettyWSConn)
		// Longer than the shutdown budget, so waiting for this writer shows.
		wsConn.SetWriteTimeout(5 * time.Second)
		sessions <- wsConn
		return nil
	}, nil)
	defer srv.Close()

	if _, err := io.WriteString(peer, upgrade); err != nil {
		t.Fatal(err)
	}
	// Drain the 101 response so the upgrade and the session callback finish.
	reader := bufio.NewReader(peer)
	for ended := false; !ended; {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		ended = line == "\r\n"
	}
	var wsConn *gettyWSConn
	select {
	case wsConn = <-sessions:
	case <-time.After(3 * time.Second):
		t.Fatal("session was not created")
	}

	// The send below blocks on the pipe, which the test never drains, so it
	// holds Gorilla's write lock the way a Send to a stalled peer does.
	stalled.armed.Store(true)
	sent := make(chan error, 1)
	go func() {
		_, err := wsConn.Send(make([]byte, 4096))
		sent <- err
	}()
	select {
	case <-stalled.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("the writer did not start")
	}

	closed := make(chan struct{})
	go func() {
		srv.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(4 * time.Second):
		t.Fatal("Close waited for the stalled writer")
	}
	select {
	case <-sent:
	case <-time.After(4 * time.Second):
		t.Fatal("the stalled writer did not return after Close")
	}
	_ = peer.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("expected the transport to be closed without a Close frame, got %v", err)
	}
}

func TestWebsocketServerCloseBoundsConcurrentSessionClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := newServer(WS_SERVER, WithWebsocketServerPath("/ws"))
		local, peer := net.Pipe()
		defer func() { _ = peer.Close() }()
		stalled := &writeSignalConn{startupDistinctAddrConn: startupDistinctAddrConn{Conn: local}, entered: make(chan struct{})}
		srv.streamListener = &wsPipeListener{conn: stalled, closed: make(chan struct{})}
		starting := make(chan Session, 1)
		release := make(chan struct{})
		defer close(release)
		srv.runWSEventLoop(func(ss Session) error {
			ss.SetPkgHandler(wholeBufferReadWriter{})
			ss.SetEventListener(&echoBytesListener{})
			ss.SetWriteTimeout(time.Minute)
			starting <- ss
			<-release
			return nil
		}, nil)
		defer srv.Close()

		dialer := websocket.Dialer{
			NetDialContext: func(context.Context, string, string) (net.Conn, error) { return peer, nil },
		}
		ws, _, err := dialer.Dial("ws://localhost/ws", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ws.Close() }()
		ss := <-starting
		stalled.armed.Store(true)

		start := time.Now()
		closed := make(chan struct{})
		go func() {
			srv.Close()
			close(closed)
		}()
		<-stalled.entered
		synctest.Wait()
		ss.Close() // Extends the pipe's write deadline while the Close frame is blocked.
		<-closed
		if elapsed := time.Since(start); elapsed > serverFastFailTimeout {
			t.Fatalf("Close took %v after Session.Close moved the deadline", elapsed)
		}
		if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Fatalf("expected the WebSocket transport to be closed, got %v", err)
		}
	})
}

type hijackResponseWriter struct {
	header http.Header
	conn   *selfConnectConn
	status int
}

func (w *hijackResponseWriter) Header() http.Header {
	return w.header
}

func (w *hijackResponseWriter) Write(p []byte) (int, error) {
	return len(p), nil
}

func (w *hijackResponseWriter) WriteHeader(status int) {
	w.status = status
}

func (w *hijackResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, bufio.NewReadWriter(bufio.NewReader(w.conn), bufio.NewWriter(w.conn)), nil
}

type selfConnectConn struct {
	writes bytes.Buffer
	addr   net.Addr
	closed bool
}

func (c *selfConnectConn) Read([]byte) (int, error) {
	return 0, io.EOF
}

func (c *selfConnectConn) Write(p []byte) (int, error) {
	return c.writes.Write(p)
}

func (c *selfConnectConn) Close() error {
	c.closed = true
	return nil
}

func (c *selfConnectConn) LocalAddr() net.Addr {
	return c.addr
}

func (c *selfConnectConn) RemoteAddr() net.Addr {
	return c.addr
}

func (c *selfConnectConn) SetDeadline(time.Time) error {
	return nil
}

func (c *selfConnectConn) SetReadDeadline(time.Time) error {
	return nil
}

func (c *selfConnectConn) SetWriteDeadline(time.Time) error {
	return nil
}

// singleAcceptListener hands out one already-built connection and then blocks
// until it is closed, like a real listener with no further clients. Returning
// the same connection on every call would let an accept loop that starts each
// connection asynchronously spin up session startups for one fixture connection.
type singleAcceptListener struct {
	conn     net.Conn
	accepted atomic.Bool
	once     sync.Once
	closed   chan struct{}
}

func newSingleAcceptListener(conn net.Conn) *singleAcceptListener {
	return &singleAcceptListener{conn: conn, closed: make(chan struct{})}
}

func (l *singleAcceptListener) Accept() (net.Conn, error) {
	if l.accepted.CompareAndSwap(false, true) {
		return l.conn, nil
	}
	<-l.closed

	return nil, net.ErrClosed
}

func (l *singleAcceptListener) Close() error {
	l.once.Do(func() { close(l.closed) })

	return nil
}

func (*singleAcceptListener) Addr() net.Addr { return &net.TCPAddr{} }

// Regression test for #123: accept() logged the self-connect and returned
// without closing the connection it had just accepted. The accept loop simply
// continues, so that descriptor leaked for the life of the process.
func TestAcceptClosesSelfConnect(t *testing.T) {
	// one addr for both directions is what makes it a self-connect
	conn := &selfConnectConn{addr: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 65000}}
	srv := newServer(TCP_SERVER)
	srv.streamListener = newSingleAcceptListener(conn)

	ss, err := srv.accept(func(Session) error { return nil })
	if !errors.Is(err, errSelfConnect) {
		t.Fatalf("accept() error = %v, want %v", err, errSelfConnect)
	}
	if ss != nil {
		t.Fatalf("accept() returned session %v for a self-connect", ss)
	}
	if !conn.closed {
		t.Fatal("accept() left the self-connect connection open: the fd is leaked")
	}
}

func TestAcceptSessionPanicLogSummary(t *testing.T) {
	capture := &logLineRecorder{}
	previousLogger := logutil.GetLogger()
	logutil.SetLogger(capture)
	defer logutil.SetLogger(previousLogger)

	srv := newServer(TCP_SERVER)
	defer srv.Close()
	srv.rejections.interval = time.Hour

	for _, message := range []string{"callback panic", "suppressed panic"} {
		local, remote := net.Pipe()
		defer func() { _ = local.Close() }()
		defer func() { _ = remote.Close() }()
		srv.streamListener = newSingleAcceptListener(&startupDistinctAddrConn{Conn: local})

		_, err := srv.accept(func(Session) error { panic(message) })
		if err == nil {
			t.Fatal("accept() lost the callback panic")
		}
	}

	var summary, diagnostic string
	for _, line := range capture.snapshot() {
		if !strings.Contains(line, "rejected connection") {
			continue
		}
		if strings.Contains(line, "suppressed panic") {
			t.Fatalf("suppressed panic was logged: %q", line)
		}
		if strings.Contains(line, "goroutine") {
			diagnostic = line
			continue
		}
		summary = line
	}
	if summary == "" || !strings.Contains(summary, "callback panic") {
		t.Fatalf("missing one-line rejection summary: %q", summary)
	}
	if strings.Contains(summary, "\n") {
		t.Fatalf("rejection summary contains multiple lines: %q", summary)
	}
	if diagnostic == "" || !strings.Contains(diagnostic, "callback panic") {
		t.Fatalf("missing separate panic diagnostic: %q", diagnostic)
	}
}

// Regression test for #125: a udp endpoint's newSession callback returning an
// error used to panic inside the goroutine RunEventLoop spawned, and a panic
// there cannot be recovered by any caller - a transient error in a user callback
// killed the process. It now logs and stops serving, like the tcp accept path.
func TestUDPNewSessionErrorDoesNotPanic(t *testing.T) {
	srv := NewUDPEndPoint(WithLocalAddress("127.0.0.1:0"))
	srv.RunEventLoop(func(Session) error { return errors.New("callback failed") })

	// Close waits for the session goroutine (s.wg), so reaching the end of this
	// test means it did not panic. Before the fix it panicked here and took the
	// whole test binary down.
	srv.Close()

	if !srv.IsClosed() {
		t.Fatal("udp endpoint does not report itself closed")
	}
}

// TestServerSSLRequiresTLSConfigBuilder mirrors the client-side check added for
// #125: a server built with sslEnabled and no tlsConfigBuilder reached a nil
// interface method call inside listenTCP, so a configuration mistake surfaced as
// a segfault raised from the event loop instead of as a message naming the
// missing option.
func TestServerSSLRequiresTLSConfigBuilder(t *testing.T) {
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("NewTCPServer(sslEnabled, no tlsConfigBuilder) did not panic")
		}
		if !strings.Contains(fmt.Sprint(r), "tlsConfigBuilder") {
			t.Fatalf("panic value %v does not name the missing option", r)
		}
	}()

	NewTCPServer(
		WithLocalAddress("127.0.0.1:1"),
		WithServerSslEnabled(true),
	)
}

// TestServerSSLFlagIsOnlyRequiredWhereItIsRead pins the scope of the check
// above: sslEnabled reaches a listener only through listenTCP, which serves tcp,
// ws and wss; the udp endpoint never reads the field, so it must not be refused.
// A ws server does read it, so that combination is still refused, and the message
// has to point at the option that is actually missing.
func TestServerSSLFlagIsOnlyRequiredWhereItIsRead(t *testing.T) {
	NewUDPEndPoint(WithLocalAddress("127.0.0.1:1"), WithServerSslEnabled(true))

	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("NewWSServer(sslEnabled, no tlsConfigBuilder) did not panic")
		}
		if !strings.Contains(fmt.Sprint(r), "WithServerTlsConfigBuilder") {
			t.Fatalf("panic value %v does not name the missing option", r)
		}
	}()

	NewWSServer(WithLocalAddress("127.0.0.1:1"), WithWebsocketServerPath("/ws"), WithServerSslEnabled(true))
}

// callbackProbeReadWriter and callbackProbeListener are the minimum a session
// needs to run: session.run() refuses to start without a package handler and an
// event listener.
type callbackProbeReadWriter struct{}

func (callbackProbeReadWriter) Read(Session, []byte) (any, int, error) { return nil, 0, nil }
func (callbackProbeReadWriter) Write(Session, any) ([]byte, error)     { return []byte{}, nil }

type callbackProbeListener struct{ panicOnOpen bool }

func (l callbackProbeListener) OnOpen(Session) error {
	if l.panicOnOpen {
		panic("OnOpen blew up")
	}
	return nil
}
func (callbackProbeListener) OnClose(Session)        {}
func (callbackProbeListener) OnError(Session, error) {}
func (callbackProbeListener) OnCron(Session)         {}
func (callbackProbeListener) OnMessage(Session, any) {}

type openSignalListener struct {
	callbackProbeListener
	opened chan struct{}
}

func (l *openSignalListener) OnOpen(Session) error {
	close(l.opened)
	return nil
}

// TestUserCallbackPanicsAreContained: both user callbacks run on a goroutine this
// library started, where nothing recovers a panic, so before the fix either one
// took the whole process down - while the same callback on a ws server only
// dropped its own connection. Each panic now closes the connection it belongs to
// and the accept loop keeps serving.
func TestUserCallbackPanicsAreContained(t *testing.T) {
	srv := newServer(TCP_SERVER, WithLocalAddress("127.0.0.1:0"))
	var calls atomic.Int32
	srv.RunEventLoop(func(ss Session) error {
		// Startup runs per connection, so count the connections atomically.
		switch calls.Add(1) {
		case 1:
			panic("newSession callback blew up")
		case 2:
			ss.SetPkgHandler(callbackProbeReadWriter{})
			ss.SetEventListener(callbackProbeListener{panicOnOpen: true})
		default:
			ss.SetPkgHandler(callbackProbeReadWriter{})
			ss.SetEventListener(callbackProbeListener{})
		}

		return nil
	})
	defer srv.Close()
	addr := srv.Listener().Addr().String()

	conn1, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	defer func() { _ = conn1.Close() }()
	assertPeerClosed(t, conn1, "a panic in NewSessionCallback")

	conn2, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial %s after the callback panic: %v", addr, err)
	}
	defer func() { _ = conn2.Close() }()
	assertPeerClosed(t, conn2, "a panic in OnOpen")

	// the accept loop survived both panics, so this connection is served and
	// stays open
	conn3, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial %s after both callback panics: %v", addr, err)
	}
	defer func() { _ = conn3.Close() }()
	_ = conn3.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	if _, err = conn3.Read(make([]byte, 1)); err == nil || !isTimeout(err) {
		t.Fatalf("the third connection was not served: the accept loop stopped (read error %v)", err)
	}
}

// assertPeerClosed fails when the peer kept the connection open, which is what a
// read that times out means.
func assertPeerClosed(t *testing.T, conn net.Conn, who string) {
	t.Helper()

	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err == nil {
		t.Fatalf("connection read a byte after %s", who)
	} else if isTimeout(err) {
		t.Fatalf("the connection is still open after %s", who)
	}
}

func isTimeout(err error) bool {
	if netErr, ok := err.(net.Error); ok {
		return netErr.Timeout()
	}

	return false
}

// persistentAcceptError mimics a lasting accept failure that is not a timeout,
// such as EMFILE/ENFILE when the process runs out of file descriptors.
type persistentAcceptError struct{}

func (persistentAcceptError) Error() string   { return "accept: too many open files" }
func (persistentAcceptError) Timeout() bool   { return false }
func (persistentAcceptError) Temporary() bool { return true }

// errorAcceptListener is a net.Listener whose Accept always fails with a
// non-timeout error, and which counts its calls.
type errorAcceptListener struct {
	calls atomic.Int32
}

func (l *errorAcceptListener) Accept() (net.Conn, error) {
	l.calls.Add(1)
	return nil, persistentAcceptError{}
}

func (l *errorAcceptListener) Close() error { return nil }

func (l *errorAcceptListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4zero, Port: 0}
}

// TestTCPAcceptBacksOffOnPersistentError is the regression test for #130
// defect 1. Accept errors other than a timeout used to take the
// log-and-continue branch, which left delay at 0, so Accept was re-issued at
// full speed - spinning the CPU and flooding the log exactly while the process
// was out of resources. Because gxtime.After's timer wheel is coarse, the test
// counts how many Accept calls a fixed window allows instead of measuring one
// interval: a loop that backs off can only issue a handful of calls in 300ms
// (the first delay is 5ms and doubles from there), while a spinning one re-calls
// Accept as fast as the CPU and the logger allow.
func TestTCPAcceptBacksOffOnPersistentError(t *testing.T) {
	srv := newServer(TCP_SERVER, WithLocalAddress("127.0.0.1:0"))
	listener := &errorAcceptListener{}
	srv.streamListener = listener
	srv.runTCPEventLoop(func(Session) error { return nil })
	defer srv.Close()

	time.Sleep(300 * time.Millisecond)
	calls := int(listener.calls.Load())
	srv.Close()

	assert.GreaterOrEqual(t, calls, 2, "the accept loop stopped retrying")
	assert.LessOrEqual(t, calls, 50,
		"the accept loop made %d Accept calls in 300ms: a persistent non-timeout error is not backed off", calls)
}

// selfConnectAfterErrorsListener establishes listener backoff before accepting
// a self-connect. Its real listener is used for all subsequent accepts.
type selfConnectAfterErrorsListener struct {
	net.Listener
	failures      int
	selfConnect   *selfConnectConn
	selfConnectAt chan time.Time
}

func (l *selfConnectAfterErrorsListener) Accept() (net.Conn, error) {
	if l.failures > 0 {
		l.failures--
		return nil, persistentAcceptError{}
	}
	if l.selfConnect != nil {
		conn := l.selfConnect
		l.selfConnect = nil
		l.selfConnectAt <- time.Now()
		return conn, nil
	}
	return l.Listener.Accept()
}

func TestTCPSelfConnectResetsAcceptBackoff(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()

	// Queue the real client before starting the loop so dialing time is excluded
	// from the measurement. Nine listener errors raise the backoff to one second.
	client, err := net.DialTimeout("tcp", listener.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	selfConnect := &selfConnectConn{addr: listener.Addr()}
	selfConnectAt := make(chan time.Time, 1)
	srv := newServer(TCP_SERVER, WithLocalAddress(listener.Addr().String()))
	srv.streamListener = &selfConnectAfterErrorsListener{
		Listener: listener, failures: 9, selfConnect: selfConnect, selfConnectAt: selfConnectAt,
	}
	opened := make(chan struct{})
	srv.runTCPEventLoop(func(ss Session) error {
		ss.SetPkgHandler(callbackProbeReadWriter{})
		ss.SetEventListener(&openSignalListener{opened: opened})
		return nil
	})
	defer srv.Close()

	var start time.Time
	select {
	case start = <-selfConnectAt:
	case <-time.After(10 * time.Second):
		t.Fatal("accept loop never reached the self-connect")
	}
	select {
	case <-opened:
		if elapsed := time.Since(start); elapsed >= 750*time.Millisecond {
			t.Fatalf("the valid connection opened %v after the self-connect, want no inherited backoff", elapsed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("accept loop never opened the valid connection")
	}
	if !selfConnect.closed {
		t.Fatal("accept loop left the self-connect open")
	}
}

// TestTCPRejectedSessionsDoNotBackOffAccept is the regression test for #192.
// NewSessionCallback rejections belong to one accepted connection, not to the
// listener, so they must not make the next valid client wait through #130's
// exponential accept backoff. They are also rate limited, so a flood of them
// cannot log at the connection rate.
func TestTCPRejectedSessionsDoNotBackOffAccept(t *testing.T) {
	const rejections = 10

	capture := &logLineRecorder{}
	previousLogger := logutil.GetLogger()
	logutil.SetLogger(capture)
	defer logutil.SetLogger(previousLogger)

	// One slot makes the test wait for all rejection reports before OnOpen.
	srv := newServer(TCP_SERVER, WithLocalAddress("127.0.0.1:0"), WithServerMaxConcurrentStartups(1))
	srv.rejections.interval = time.Hour
	opened := make(chan struct{})
	var calls atomic.Int32
	srv.RunEventLoop(func(ss Session) error {
		if calls.Add(1) <= rejections {
			return errors.New("session rejected")
		}
		ss.SetPkgHandler(callbackProbeReadWriter{})
		ss.SetEventListener(&openSignalListener{opened: opened})
		return nil
	})
	defer srv.Close()

	addr := srv.Listener().Addr().String()
	conns := make([]net.Conn, 0, rejections+1)
	defer func() {
		for _, conn := range conns {
			_ = conn.Close()
		}
	}()
	for range rejections {
		conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
		if err != nil {
			t.Fatalf("dial rejected connection: %v", err)
		}
		conns = append(conns, conn)
	}

	start := time.Now()
	good, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial valid connection after rejections: %v", err)
	}
	conns = append(conns, good)
	select {
	case <-opened:
		elapsed := time.Since(start)
		t.Logf("valid connection opened after %v", elapsed)
		if elapsed > 500*time.Millisecond {
			t.Fatalf("valid connection opened after %v, want no accept backoff", elapsed)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("valid connection never opened after %d rejections", rejections)
	}
	if got := calls.Load(); got != rejections+1 {
		t.Fatalf("NewSessionCallback calls = %d, want %d", got, rejections+1)
	}
	var reports int
	for _, line := range capture.snapshot() {
		if strings.Contains(line, "rejected connection") {
			reports++
		}
	}
	if reports != 1 {
		t.Fatalf("rejection log lines = %d for %d rejections in one interval, want 1: %q",
			reports, rejections, capture.snapshot())
	}
}

func TestTCPStartupRejectionsShareLogLimiter(t *testing.T) {
	capture := &logLineRecorder{}
	previousLogger := logutil.GetLogger()
	logutil.SetLogger(capture)
	defer logutil.SetLogger(previousLogger)

	srv := newServer(TCP_SERVER, WithServerTlsHandshakeTimeout(time.Millisecond))
	defer srv.Close()
	srv.rejections.interval = time.Hour

	rejected := func(Session) error { return errors.New("callback rejection") }
	for i := range 3 {
		local, remote := net.Pipe()
		var conn net.Conn = &startupDistinctAddrConn{Conn: local}
		if i < 2 {
			conn = tls.Server(conn, &tls.Config{})
		}
		_, err := srv.startSession(rejected, conn)
		_ = local.Close()
		_ = remote.Close()
		if err == nil {
			t.Fatal("expected startup failure")
		}
	}

	var reports []string
	for _, line := range capture.snapshot() {
		if strings.Contains(line, "rejected connection") {
			reports = append(reports, line)
		}
	}
	if len(reports) != 1 || !strings.Contains(reports[0], "TLS handshake") {
		t.Fatalf("expected a single TLS rejection report, got %q", reports)
	}
}

func TestRejectionLogLimiter(t *testing.T) {
	var limiter rejectionLogLimiter
	limiter.interval = time.Second
	start := time.Unix(0, 0)

	if suppressed, _, ok := limiter.allow(start); !ok || suppressed != 0 {
		t.Fatalf("first rejection: suppressed=%d ok=%v, want it reported at once", suppressed, ok)
	}
	var pending sync.WaitGroup
	for range 5 {
		pending.Go(func() {
			if suppressed, _, ok := limiter.allow(start.Add(time.Millisecond)); ok || suppressed != 0 {
				t.Errorf("rejection inside the interval reported: suppressed=%d ok=%v", suppressed, ok)
			}
		})
	}
	pending.Wait()
	if suppressed, _, ok := limiter.allow(start.Add(time.Second)); !ok || suppressed != 5 {
		t.Fatalf("rejection after the interval: suppressed=%d ok=%v, want the 5 folded ones reported", suppressed, ok)
	}
	if suppressed, total, ok := limiter.allow(start.Add(2 * time.Second)); !ok || suppressed != 0 || total != 8 {
		t.Fatalf("isolated rejection: suppressed=%d total=%d ok=%v, want one report and eight total", suppressed, total, ok)
	}
}

// TestWebsocketServerRequiresPath: an empty path reaches ServeMux.HandleFunc(""),
// which panics - and that registration happens in the goroutine RunEventLoop
// starts, so the process died with "http: invalid pattern" and the caller never
// learned which option was missing.
func TestWebsocketServerRequiresPath(t *testing.T) {
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("newServer(WS_SERVER) without WithWebsocketServerPath did not panic")
		}
		if !strings.Contains(fmt.Sprint(r), "WithWebsocketServerPath") {
			t.Fatalf("panic value %v does not name the missing option", r)
		}
	}()

	newServer(WS_SERVER, WithLocalAddress("127.0.0.1:1"))
}

// TestEventLoopRegistrationIsAtomicWithClose pins the ordering RunEventLoop and
// Close() rely on. RunEventLoop publishes the listener first and used to add to
// s.wg only afterwards, so a Close() landing in between closed done, returned
// from wg.Wait() while the counter was still zero, and had the event loop
// registered behind it - an accept loop outliving the close, and a WaitGroup
// addition racing a Wait. Registration now tests done and increments the counter
// under the lock stop() also takes: a loop registered before Close() is waited
// for, and a closed server refuses to register one.
func TestEventLoopRegistrationIsAtomicWithClose(t *testing.T) {
	srv := newServer(TCP_SERVER)

	if !srv.startEventLoop() {
		t.Fatal("startEventLoop refused to register an event loop on an open server")
	}

	closed := make(chan struct{})
	go func() {
		srv.Close()
		close(closed)
	}()

	select {
	case <-closed:
		t.Fatal("Close() returned while a registered event loop was still running")
	case <-time.After(300 * time.Millisecond):
	}

	srv.wg.Done()

	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close() did not return after the registered event loop finished")
	}

	if srv.startEventLoop() {
		t.Fatal("startEventLoop registered an event loop on a closed server")
	}
}

// errTestUDPCallbackFailure simulates a user NewSessionCallback rejecting the
// UDP session during initialization.
var errTestUDPCallbackFailure = errors.New("test UDP newSession failure")

// TestUDPServerInitFailureStopsServer verifies that a UDP server whose only
// session fails to initialize does not leave the endpoint half-dead: the
// packet listener is closed and IsClosed() reports the shutdown, instead of
// staying false on a socket that can never serve again.
func TestUDPServerInitFailureStopsServer(t *testing.T) {
	server := newServer(UDP_ENDPOINT, WithLocalAddress("127.0.0.1:0"))
	server.RunEventLoop(func(Session) error { return errTestUDPCallbackFailure })

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !server.IsClosed() {
		time.Sleep(10 * time.Millisecond)
	}
	if !server.IsClosed() {
		t.Fatal("UDP init failure left IsClosed() false on a server with a closed listener")
	}
	if _, _, err := server.PacketConn().ReadFrom(make([]byte, 1)); err == nil {
		t.Fatal("packet listener still readable after init failure")
	}

	// Close() after the failure path already stopped the server must be
	// idempotent and must not hang on the exited event loop goroutine.
	done := make(chan struct{})
	go func() {
		server.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close() hung after UDP init failure")
	}
}

type udpEndpointTestCodec struct{}

func (udpEndpointTestCodec) Read(_ Session, data []byte) (any, int, error) {
	return append([]byte(nil), data...), len(data), nil
}

func (udpEndpointTestCodec) Write(_ Session, pkg any) ([]byte, error) {
	return pkg.([]byte), nil
}

type udpEndpointTestListener struct {
	onOpen                        func(Session) error
	onCron                        func(Session)
	opens, closes, errs, messages atomic.Int32
}

func (l *udpEndpointTestListener) OnOpen(s Session) error {
	l.opens.Add(1)
	if l.onOpen != nil {
		return l.onOpen(s)
	}
	return nil
}

func (l *udpEndpointTestListener) OnClose(Session) {
	l.closes.Add(1)
}

func (l *udpEndpointTestListener) OnError(Session, error) {
	l.errs.Add(1)
}

func (l *udpEndpointTestListener) OnCron(s Session) {
	if l.onCron != nil {
		l.onCron(s)
	}
}

func (l *udpEndpointTestListener) OnMessage(Session, any) {
	l.messages.Add(1)
}

func assertUDPEndpointClosed(t *testing.T, srv Server) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !srv.IsClosed() {
		time.Sleep(10 * time.Millisecond)
	}
	if !srv.IsClosed() {
		t.Fatal("UDP endpoint left IsClosed() false after its only session ended")
	}

	pc := srv.(PacketServer).PacketConn()
	buf := make([]byte, 16)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatal("packet listener did not close before shutdown deadline")
		}
		readTimeout := 50 * time.Millisecond
		if remaining < readTimeout {
			readTimeout = remaining
		}
		_ = pc.SetReadDeadline(time.Now().Add(readTimeout))
		_, _, err := pc.ReadFrom(buf)
		if errors.Is(err, net.ErrClosed) {
			break
		}
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			continue
		}
		t.Fatalf("packet listener read returned %v, want net.ErrClosed", err)
	}

	done := make(chan struct{})
	go func() {
		srv.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close() hung after UDP endpoint stopped")
	}
}

// TestUDPServerOnOpenFailureStopsServer verifies that when a UDP endpoint's
// single session fails in OnOpen (returning an error or panicking), the server
// transitions to closed together with the shared packet listener.
func TestUDPServerOnOpenFailureStopsServer(t *testing.T) {
	cases := []struct {
		name   string
		onOpen func(Session) error
	}{
		{
			name: "OnOpen returns error",
			onOpen: func(Session) error {
				return errors.New("test UDP OnOpen failure")
			},
		},
		{
			name: "OnOpen panics",
			onOpen: func(Session) error {
				panic("test UDP OnOpen panic")
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewUDPEndPoint(WithLocalAddress("127.0.0.1:0"))
			defer srv.Close()

			l := &udpEndpointTestListener{onOpen: tc.onOpen}
			srv.RunEventLoop(func(s Session) error {
				s.SetPkgHandler(udpEndpointTestCodec{})
				s.SetEventListener(l)
				return nil
			})

			assertUDPEndpointClosed(t, srv)

			if got := l.opens.Load(); got != 1 {
				t.Fatalf("OnOpen called %d times, want 1", got)
			}
			if got := l.errs.Load(); got != 0 {
				t.Fatalf("OnError called %d times, want 0", got)
			}
			if got := l.closes.Load(); got != 0 {
				t.Fatalf("OnClose called %d times, want 0", got)
			}
		})
	}
}

// TestUDPServerSessionCloseStopsServer verifies that once a started UDP
// endpoint session exits (via Close, Reset, OnOpen closing itself, or OnCron
// panicking), the server transitions to closed together with the shared socket.
func TestUDPServerSessionCloseStopsServer(t *testing.T) {
	t.Run("session Close", func(t *testing.T) {
		srv := NewUDPEndPoint(WithLocalAddress("127.0.0.1:0"))
		defer srv.Close()

		opened := make(chan Session, 1)
		l := &udpEndpointTestListener{
			onOpen: func(s Session) error {
				opened <- s
				return nil
			},
		}
		srv.RunEventLoop(func(s Session) error {
			s.SetPkgHandler(udpEndpointTestCodec{})
			s.SetEventListener(l)
			s.SetReadTimeout(50 * time.Millisecond)
			return nil
		})

		ss := <-opened
		ss.Close()

		assertUDPEndpointClosed(t, srv)

		if got := l.opens.Load(); got != 1 {
			t.Fatalf("OnOpen called %d times, want 1", got)
		}
		if got := l.closes.Load(); got != 1 {
			t.Fatalf("OnClose called %d times, want 1", got)
		}
	})

	t.Run("OnOpen closes session", func(t *testing.T) {
		srv := NewUDPEndPoint(WithLocalAddress("127.0.0.1:0"))
		defer srv.Close()

		l := &udpEndpointTestListener{
			onOpen: func(s Session) error {
				s.Close()
				return nil
			},
		}
		srv.RunEventLoop(func(s Session) error {
			s.SetPkgHandler(udpEndpointTestCodec{})
			s.SetEventListener(l)
			return nil
		})

		assertUDPEndpointClosed(t, srv)
	})

	t.Run("session Reset", func(t *testing.T) {
		srv := NewUDPEndPoint(WithLocalAddress("127.0.0.1:0"))
		defer srv.Close()

		opened := make(chan Session, 1)
		l := &udpEndpointTestListener{
			onOpen: func(s Session) error {
				opened <- s
				return nil
			},
		}
		srv.RunEventLoop(func(s Session) error {
			s.SetPkgHandler(udpEndpointTestCodec{})
			s.SetEventListener(l)
			return nil
		})

		ss := <-opened
		ss.Reset()

		assertUDPEndpointClosed(t, srv)
	})

	t.Run("OnCron panics", func(t *testing.T) {
		srv := NewUDPEndPoint(WithLocalAddress("127.0.0.1:0"))
		defer srv.Close()

		l := &udpEndpointTestListener{
			onCron: func(Session) {
				panic("test UDP OnCron panic")
			},
		}
		srv.RunEventLoop(func(s Session) error {
			s.SetPkgHandler(udpEndpointTestCodec{})
			s.SetEventListener(l)
			s.SetCronPeriod(20)
			return nil
		})

		assertUDPEndpointClosed(t, srv)
	})
}

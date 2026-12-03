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
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// dialSilentTCP completes the TCP handshake with addr and then sends nothing,
// which is what a stalled TLS client does before its ClientHello.
func dialSilentTCP(t *testing.T, addr string) net.Conn {
	t.Helper()

	conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	return conn
}

// newTestTLSServer builds a tls tcp server whose builder requires a client
// certificate, plus the client configuration that satisfies it.
func newTestTLSServer(t *testing.T, opts ...ServerOption) (*server, *tls.Config) {
	t.Helper()

	ca := newTestCertificateAuthority(t)
	certPath, keyPath := writeTLSPair(t, t.TempDir(), "server", ca.issue(t, "tls accept server", true))
	opts = append([]ServerOption{
		WithLocalAddress("127.0.0.1:0"),
		WithServerSslEnabled(true),
		WithServerTlsConfigBuilder(&ServerTlsConfigBuilder{
			ServerKeyCertChainPath: certPath,
			ServerPrivateKeyPath:   keyPath,
		}),
	}, opts...)

	return newServer(TCP_SERVER, opts...), &tls.Config{
		InsecureSkipVerify: true,
		Certificates:       []tls.Certificate{ca.issue(t, "tls accept client", false)},
		MinVersion:         tls.VersionTLS12,
	}
}

// writeOnOpenListener writes a greeting from OnOpen, the pattern that used to
// block on an implicit TLS handshake.
type writeOnOpenListener struct {
	MessageHandler

	opened chan struct{}
}

func (l *writeOnOpenListener) OnOpen(ss Session) error {
	if _, err := ss.WriteBytes([]byte("hello")); err != nil {
		return err
	}
	select {
	case l.opened <- struct{}{}:
	default:
	}

	return nil
}

// TestTLSServerSilentClientDoesNotStallAccept is the regression test for #191.
// tls.Listener.Accept returns a connection whose handshake has not run yet, and
// the first Write in OnOpen used to trigger it with only a write deadline
// armed. A client that completed the TCP handshake and then sent no ClientHello
// therefore held the single accept goroutine for as long as it stayed
// connected, and no other client could be served.
func TestTLSServerSilentClientDoesNotStallAccept(t *testing.T) {
	const handshakeTimeout = 300 * time.Millisecond
	srv, clientConfig := newTestTLSServer(t, WithServerTlsHandshakeTimeout(handshakeTimeout))
	opened := make(chan struct{}, 1)
	srv.RunEventLoop(func(ss Session) error {
		ss.SetPkgHandler(wholeBufferReadWriter{})
		ss.SetEventListener(&writeOnOpenListener{opened: opened})
		return nil
	})
	defer srv.Close()
	addr := srv.Listener().Addr().String()

	silent := dialSilentTCP(t, addr)

	start := time.Now()
	client, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr, clientConfig)
	if err != nil {
		t.Fatalf("a silent TLS client stalled a real client's handshake: %v", err)
	}
	defer func() { _ = client.Close() }()
	select {
	case <-opened:
	case <-time.After(time.Second):
		t.Fatal("OnOpen did not run for a real client while a silent client was connected")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("a real client reached OnOpen after %v while a silent client was connected", elapsed)
	}

	_ = client.SetReadDeadline(time.Now().Add(time.Second))
	greeting := make([]byte, len("hello"))
	if _, err := io.ReadFull(client, greeting); err != nil || string(greeting) != "hello" {
		t.Fatalf("OnOpen write = %q, %v", greeting, err)
	}

	// The silent connection never got a session: its handshake deadline closed
	// it, and the accept loop moved on.
	assertPeerClosed(t, silent, "the TLS handshake deadline")
}

// countingListener counts the connections Accept handed out, so a test can tell
// whether the accept loop kept accepting.
type countingListener struct {
	net.Listener

	accepts atomic.Int32
}

func (l *countingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err == nil {
		l.accepts.Add(1)
	}
	return conn, err
}

// TestTLSServerStartupLimitBoundsSilentClients: every accepted connection holds
// a startup goroutine and a descriptor until its handshake finishes or times
// out, so clients that never send ClientHello would grow both without bound. The
// startup limit makes the accept loop stop accepting while that many are still
// starting; the extra clients wait in the listener backlog instead.
func TestTLSServerStartupLimitBoundsSilentClients(t *testing.T) {
	const (
		limit            = 2
		handshakeTimeout = time.Second
	)
	ca := newTestCertificateAuthority(t)
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener := &countingListener{Listener: raw}
	srv := newServer(TCP_SERVER, WithServerMaxConcurrentStartups(limit),
		WithServerTlsHandshakeTimeout(handshakeTimeout))
	srv.streamListener = tls.NewListener(listener, &tls.Config{
		Certificates: []tls.Certificate{ca.issue(t, "tls accept server", true)},
		MinVersion:   tls.VersionTLS12,
	})
	srv.runTCPEventLoop(func(ss Session) error {
		ss.SetPkgHandler(wholeBufferReadWriter{})
		return nil
	})
	defer srv.Close()
	addr := raw.Addr().String()

	silent := make([]net.Conn, limit+1)
	for i := range silent {
		silent[i] = dialSilentTCP(t, addr)
	}
	// The kernel completes every TCP handshake, but only @limit connections
	// may be accepted while their silent handshakes hold the startup slots.
	deadline := time.Now().Add(3 * time.Second)
	for listener.accepts.Load() < limit && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(handshakeTimeout / 3)
	if got := listener.accepts.Load(); got != limit {
		t.Fatalf("accepts = %d while %d startups were still pending, want the limit %d", got, limit, limit)
	}
	// A handshake deadline frees a slot, and the waiting client is accepted
	// only then; it meets the same deadline.
	for listener.accepts.Load() <= limit && time.Now().Before(deadline.Add(3*time.Second)) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := listener.accepts.Load(); got != limit+1 {
		t.Fatalf("accepts = %d after the handshakes timed out, want the waiting client accepted", got)
	}
	assertPeerClosed(t, silent[limit], "the TLS handshake deadline")
}

// handshakeReadListener reports when the TLS handshake first reads from an
// accepted connection, so a test can wait until the handshake is really running.
type handshakeReadListener struct {
	net.Listener

	read chan<- struct{}
}

func (l *handshakeReadListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}

	return &handshakeReadConn{Conn: conn, read: l.read}, nil
}

type handshakeReadConn struct {
	net.Conn

	read chan<- struct{}
	once sync.Once
}

func (c *handshakeReadConn) Read(p []byte) (int, error) {
	c.once.Do(func() { c.read <- struct{}{} })
	return c.Conn.Read(p)
}

// TestServerCloseInterruptsTLSHandshake: a stalled handshake belongs to the
// server's shutdown, so Close must abort it instead of waiting for its deadline.
func TestServerCloseInterruptsTLSHandshake(t *testing.T) {
	ca := newTestCertificateAuthority(t)
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	handshakeRead := make(chan struct{}, 1)
	// Long enough that only Close can end the handshake in time.
	srv := newServer(TCP_SERVER, WithServerTlsHandshakeTimeout(time.Hour))
	srv.streamListener = tls.NewListener(&handshakeReadListener{Listener: raw, read: handshakeRead},
		&tls.Config{
			Certificates: []tls.Certificate{ca.issue(t, "tls accept server", true)},
			MinVersion:   tls.VersionTLS12,
		})
	srv.runTCPEventLoop(func(ss Session) error {
		ss.SetPkgHandler(wholeBufferReadWriter{})
		return nil
	})
	addr := raw.Addr().String()

	silent := dialSilentTCP(t, addr)
	select {
	case <-handshakeRead:
	case <-time.After(3 * time.Second):
		t.Fatal("the TLS handshake did not start")
	}

	closed := make(chan struct{})
	go func() {
		srv.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("Server.Close waited for a stalled TLS handshake")
	}
	assertPeerClosed(t, silent, "Server.Close during the TLS handshake")
}

// blockingOpenListener holds OnOpen until release is closed and reports each
// entry, so the test can tell whether the accept loop moved on.
type blockingOpenListener struct {
	MessageHandler

	entered chan struct{}
	release <-chan struct{}
}

func (l *blockingOpenListener) OnOpen(Session) error {
	l.entered <- struct{}{}
	<-l.release

	return nil
}

// TestTCPAcceptContinuesWhileOnOpenBlocks covers the other half of #191:
// connection startup must not run on the single accept goroutine, or one slow
// OnOpen - TLS or not - serializes every new connection behind it.
func TestTCPAcceptContinuesWhileOnOpenBlocks(t *testing.T) {
	srv := newServer(TCP_SERVER, WithLocalAddress("127.0.0.1:0"))
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	srv.RunEventLoop(func(ss Session) error {
		ss.SetPkgHandler(wholeBufferReadWriter{})
		ss.SetEventListener(&blockingOpenListener{entered: entered, release: release})
		return nil
	})
	defer func() {
		close(release)
		srv.Close()
	}()
	addr := srv.Listener().Addr().String()

	first := dialSilentTCP(t, addr)
	defer func() { _ = first.Close() }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("the first connection's OnOpen did not run")
	}

	// The first OnOpen is still blocked; a second connection must still be
	// accepted and reach its own OnOpen.
	second, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial %s while OnOpen was blocked: %v", addr, err)
	}
	defer func() { _ = second.Close() }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("a blocked OnOpen stopped the accept loop from serving another connection")
	}
}

// TestServerCloseFromTLSConfigHook is the regression test for the shutdown
// self-wait found in review: GetConfigForClient runs synchronously inside the
// handshake, on the startup goroutine registered in s.wg. If the hook calls
// Close(), Close must not wait for that goroutine to finish the handshake the
// hook itself is blocking.
func TestServerCloseFromTLSConfigHook(t *testing.T) {
	ca := newTestCertificateAuthority(t)
	var srv *server
	hookReturned := make(chan struct{}, 1)
	var sessions atomic.Int32
	config := &tls.Config{
		Certificates: []tls.Certificate{ca.issue(t, "tls accept server", true)},
		MinVersion:   tls.VersionTLS12,
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			srv.Close()
			select {
			case hookReturned <- struct{}{}:
			default:
			}
			return nil, errors.New("config hook closed the server")
		},
	}
	srv = newServer(TCP_SERVER,
		WithLocalAddress("127.0.0.1:0"),
		WithServerSslEnabled(true),
		WithServerTlsConfigBuilder(&listenerTLSConfigBuilder{config: config}),
	)
	srv.RunEventLoop(func(ss Session) error {
		sessions.Add(1)
		ss.SetPkgHandler(wholeBufferReadWriter{})
		return nil
	})
	addr := srv.Listener().Addr().String()

	raw, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	_ = raw.SetDeadline(time.Now().Add(3 * time.Second))
	if err := tls.Client(raw, &tls.Config{InsecureSkipVerify: true}).Handshake(); err == nil {
		t.Fatal("the handshake succeeded although the config hook rejected it")
	}

	select {
	case <-hookReturned:
	case <-time.After(3 * time.Second):
		t.Fatal("Server.Close() from GetConfigForClient did not return")
	}

	// The handshake goroutine must still exit; a Close from outside the hook can
	// return before startup does while the hook is still active, so wait for the
	// startup goroutine explicitly.
	closed := make(chan struct{})
	go func() {
		srv.Close()
		srv.wg.Wait()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("startup did not exit after the TLS config hook returned")
	}
	if got := sessions.Load(); got != 0 {
		t.Fatalf("NewSessionCallback ran %d times after the hook closed the server", got)
	}
	assertPeerClosed(t, raw, "Server.Close from the TLS config hook")
}

// TestTLSServerRecoversConfigHookPanic: a panic in a synchronous TLS config hook
// used to be contained by handlePackage, which ran the handshake on master. Now
// it runs during startup, so the accept path must turn the panic into an error
// for that one connection instead of terminating the process.
func TestTLSServerRecoversConfigHookPanic(t *testing.T) {
	ca := newTestCertificateAuthority(t)
	var calls atomic.Int32
	config := &tls.Config{
		Certificates: []tls.Certificate{ca.issue(t, "tls accept server", true)},
		MinVersion:   tls.VersionTLS12,
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			if calls.Add(1) == 1 {
				panic("TLS config hook blew up")
			}
			return nil, nil
		},
	}
	srv := newServer(TCP_SERVER,
		WithLocalAddress("127.0.0.1:0"),
		WithServerSslEnabled(true),
		WithServerTlsConfigBuilder(&listenerTLSConfigBuilder{config: config}),
	)
	opened := make(chan struct{}, 1)
	srv.RunEventLoop(func(ss Session) error {
		ss.SetPkgHandler(wholeBufferReadWriter{})
		ss.SetEventListener(&writeOnOpenListener{opened: opened})
		return nil
	})
	defer srv.Close()
	addr := srv.Listener().Addr().String()
	clientConfig := &tls.Config{
		InsecureSkipVerify: true,
		Certificates:       []tls.Certificate{ca.issue(t, "tls accept client", false)},
		MinVersion:         tls.VersionTLS12,
	}

	first, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Close() }()
	_ = first.SetDeadline(time.Now().Add(3 * time.Second))
	if err := tls.Client(first, clientConfig).Handshake(); err == nil {
		t.Fatal("the handshake succeeded although the config hook panicked")
	}
	assertPeerClosed(t, first, "a panic in GetConfigForClient")

	// Only that connection was dropped; the accept loop keeps serving.
	second, err := tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second}, "tcp", addr, clientConfig)
	if err != nil {
		t.Fatalf("a config-hook panic stopped the accept loop: %v", err)
	}
	defer func() { _ = second.Close() }()
	select {
	case <-opened:
	case <-time.After(3 * time.Second):
		t.Fatal("OnOpen did not run for the connection after a config-hook panic")
	}
}

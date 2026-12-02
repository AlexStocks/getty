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
	"io"
	"net"
	"sync"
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

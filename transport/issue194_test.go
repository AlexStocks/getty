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
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"reflect"
	"runtime"
	"testing"
	"time"
)

func awaitBatchTest[T any](t *testing.T, result <-chan T) T {
	t.Helper()
	select {
	case v := <-result:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for batch test")
		var zero T
		return zero
	}
}

func TestTCPVectorWriteSelection(t *testing.T) {
	switch runtime.GOOS {
	case "linux", "darwin", "windows":
		if !supportsTCPVectorWrite(&net.TCPConn{}) {
			t.Errorf("direct TCP should use the vector-write fast path on %s", runtime.GOOS)
		}
	case "plan9", "js", "wasip1":
		if supportsTCPVectorWrite(&net.TCPConn{}) {
			t.Errorf("direct TCP should use the fallback lock on %s", runtime.GOOS)
		}
	}
	if supportsTCPVectorWrite(&tls.Conn{}) || supportsTCPVectorWrite(&struct{ net.Conn }{&net.TCPConn{}}) {
		t.Error("only direct TCP connections may use the fast path")
	}
}

type batchLockTestConn struct {
	timeoutAccessorNetConn
	checkLock func(string)
	writes    []int
}

func (c *batchLockTestConn) SetWriteDeadline(time.Time) error {
	c.checkLock("SetWriteDeadline")
	return nil
}

func (c *batchLockTestConn) Write(p []byte) (int, error) {
	c.checkLock("Write")
	c.writes = append(c.writes, len(p))
	return len(p), nil
}

func TestTCPBatchAndSingleUseFallbackLock(t *testing.T) {
	for _, entry := range []string{"WriteBytesArray", "Send batch", "Send single"} {
		t.Run(entry, func(t *testing.T) {
			conn := &batchLockTestConn{}
			ss := newTCPSession(conn, nil).(*session)
			mu := &ss.Connection.(*gettyTCPConn).rawWriteMu
			// Each call is the only possible lock owner. Inspect the lock at
			// the actual transport calls without relying on scheduling.
			conn.checkLock = func(operation string) {
				if mu.TryLock() {
					mu.Unlock()
					t.Errorf("%s ran without the raw write lock", operation)
				}
			}

			batch := [][]byte{[]byte("A"), []byte("BB")}
			want := []int{1, 2}
			var n int
			var err error
			switch entry {
			case "WriteBytesArray":
				n, err = ss.WriteBytesArray(batch...)
			case "Send batch":
				n, err = ss.Send(batch)
			case "Send single":
				n, err = ss.Send([]byte("CCC"))
				want = []int{3}
			}
			if n != 3 || err != nil {
				t.Fatalf("send = (%d, %v), want (3, nil)", n, err)
			}
			if !reflect.DeepEqual(conn.writes, want) {
				t.Fatalf("transport writes = %v, want %v", conn.writes, want)
			}
		})
	}
}

type batchTestWriter struct{}

func (batchTestWriter) Write(_ Session, pkg any) ([]byte, error) {
	return pkg.([]byte), nil
}

func TestTCPBatchSendKeepsFramesContiguous(t *testing.T) {
	ca := newTestCertificateAuthority(t)
	cert := ca.issue(t, "batch test", true)
	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)

	for _, useTLS := range []bool{false, true} {
		for _, codec := range []struct {
			name    string
			install bool
			typ     CompressType
		}{
			{name: "raw"},
			{name: "zip", install: true, typ: CompressZip},
			{name: "snappy", install: true, typ: CompressSnappy},
			{name: "flate-level-0", install: true, typ: CompressNone},
		} {
			t.Run(fmt.Sprintf("tls=%t/%s", useTLS, codec.name), func(t *testing.T) {
				client, peer := newTCPConnPair(t)
				if useTLS {
					client = newGettyTCPConn(tls.Client(client.conn, &tls.Config{
						RootCAs: roots, ServerName: "127.0.0.1",
					}))
					peer = newGettyTCPConn(tls.Server(peer.conn, &tls.Config{
						Certificates: []tls.Certificate{cert},
					}))
				}
				ss := newSession(nil, client)
				ss.SetWriter(batchTestWriter{})
				if codec.install {
					client.SetCompressType(codec.typ)
					peer.SetCompressType(codec.typ)
				}
				checkBatchStream(t, ss, peer)
			})
		}
	}
}

func checkBatchStream(t *testing.T, ss Session, peer *gettyTCPConn) {
	t.Helper()
	const writers, rounds, frameSize = 5, 64, 1024
	// Fixed-size application frames carry a writer ID, sequence and part
	// throughout the payload so splitting a frame destroys its identity.
	frame := func(writer, seq, part int) []byte {
		return bytes.Repeat([]byte(fmt.Sprintf("%d:%03d:%d|", writer, seq, part)), frameSize/8)
	}
	wantNext := make(map[string]string, (writers+1)*rounds)
	for writer := range writers {
		for seq := range rounds {
			first := string(frame(writer, seq, 0))
			wantNext[first] = ""
			if writer == 1 {
				second := string(frame(writer, seq, 1))
				wantNext[first], wantNext[second] = second, ""
			}
		}
	}
	end := bytes.Repeat([]byte{'!'}, frameSize)
	gotCh, readErr := startReceiver(peer, (len(wantNext)+1)*frameSize, 4096)
	start, result := make(chan struct{}), make(chan error, writers)
	for writer := range writers {
		go func() {
			<-start
			for seq := range rounds {
				first := frame(writer, seq, 0)
				want := len(first)
				var n int
				var err error
				switch writer {
				case 0:
					n, err = ss.WriteBytesArray(first[:4], first[4:])
				case 1:
					second := frame(writer, seq, 1)
					want += len(second)
					n, err = ss.Send([][]byte{first, second})
				case 2:
					n, err = ss.WriteBytes(first)
				case 3:
					_, n, err = ss.WritePkg(first, 0)
				case 4:
					n, err = ss.Send(first)
				}
				if n != want || err != nil {
					result <- fmt.Errorf("writer %d frame %d: sent %d/%d bytes: %v", writer, seq, n, want, err)
					return
				}
			}
			result <- nil
		}()
	}
	close(start)
	for range writers {
		if err := awaitBatchTest(t, result); err != nil {
			t.Error(err)
		}
	}
	if t.Failed() {
		return
	}
	if n, err := ss.WriteBytes(end); n != len(end) || err != nil {
		t.Fatalf("send end marker = (%d, %v)", n, err)
	}

	var got []byte
	select {
	case got = <-gotCh:
	case err := <-readErr:
		t.Fatalf("receive batch stream: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out reading batch stream")
	}
	for offset := 0; len(wantNext) > 0; offset += frameSize {
		if len(got) < frameSize {
			t.Fatalf("missing frames at byte %d", offset)
		}
		key := string(got[:frameSize])
		next, ok := wantNext[key]
		if !ok {
			t.Fatalf("corrupt or duplicate frame at byte %d: %.32q", offset, key)
		}
		delete(wantNext, key)
		got = got[frameSize:]
		if next != "" && !bytes.HasPrefix(got, []byte(next)) {
			t.Fatalf("batch interrupted after frame %.8q at byte %d", key, offset)
		}
	}
	if !bytes.Equal(got, end) {
		t.Fatalf("unexpected bytes after all frames: got %d bytes including end marker", len(got))
	}
}

type batchErrorConn struct {
	timeoutAccessorNetConn
	writes int
}

func (c *batchErrorConn) Write(p []byte) (int, error) {
	c.writes++
	if c.writes == 2 {
		return 1, errTestPartialWrite
	}
	return len(p), nil
}

func TestTCPBatchErrorReleasesWriter(t *testing.T) {
	ss := newTCPSession(&batchErrorConn{}, nil).(*session)
	conn := ss.Connection.(*gettyTCPConn)
	batch := [][]byte{[]byte("abc"), []byte("def")}
	if n, err := ss.Send(batch); n != 4 || !errors.Is(err, errTestPartialWrite) {
		t.Fatalf("failed batch = (%d, %v), want (4, %v)", n, err, errTestPartialWrite)
	}
	if conn.writeBytes.Load() != 0 || conn.writePkgNum.Load() != 0 {
		t.Fatal("failed batch advanced send statistics")
	}
	if !ss.IsClosed() {
		t.Fatal("session still open after a partial batch write")
	}
	result := make(chan error, 1)
	go func() {
		n, err := conn.Send(batch)
		if n != 0 || !errors.Is(err, ErrSessionClosed) {
			result <- fmt.Errorf("send after partial write = (%d, %v), want (0, ErrSessionClosed)", n, err)
			return
		}
		result <- nil
	}()
	if err := awaitBatchTest(t, result); err != nil {
		t.Fatal(err)
	}
	fresh := newGettyTCPConn(&timeoutAccessorNetConn{})
	if n, err := newSession(nil, fresh).WriteBytesArray(batch...); n != 6 || err != nil {
		t.Fatalf("reused batch = (%d, %v), want (6, nil)", n, err)
	}
	if got := string(bytes.Join(batch, nil)); got != "abcdef" {
		t.Fatalf("caller's batch changed to %q", got)
	}
	if fresh.writeBytes.Load() != 6 || fresh.writePkgNum.Load() != 2 {
		t.Fatalf("send statistics: bytes=%d packages=%d", fresh.writeBytes.Load(), fresh.writePkgNum.Load())
	}
}

type batchBlockingConn struct {
	net.Conn
	entered chan struct{}
}

func (c *batchBlockingConn) Write(p []byte) (int, error) {
	c.entered <- struct{}{}
	return c.Conn.Write(p)
}

func TestTCPBatchCloseUnblocksWriters(t *testing.T) {
	for _, reset := range []bool{false, true} {
		t.Run(fmt.Sprintf("reset=%t", reset), func(t *testing.T) {
			raw, peer := net.Pipe()
			defer func() { _ = raw.Close() }()
			defer func() { _ = peer.Close() }()
			conn := &batchBlockingConn{Conn: raw, entered: make(chan struct{}, 2)}
			ss := newTCPSession(conn, nil).(*session)
			ss.SetWriteTimeout(time.Minute) // shutdown must end the blocked write
			result := make(chan error, 2)
			go func() {
				_, err := ss.WriteBytesArray([]byte("first"), []byte("second"))
				result <- err
			}()
			awaitBatchTest(t, conn.entered)
			// This signal confirms the second writer has started. It may
			// reach the connection before or after shutdown.
			started := make(chan struct{})
			go func() {
				close(started)
				_, err := ss.WriteBytes([]byte("queued"))
				result <- err
			}()
			awaitBatchTest(t, started)
			if reset {
				if err := awaitBatchTest(t, ss.ResetAsync()); err != nil {
					t.Fatal(err)
				}
			} else {
				done := make(chan struct{})
				go func() {
					ss.CloseConn(0)
					close(done)
				}()
				awaitBatchTest(t, done)
			}
			for range 2 {
				if err := awaitBatchTest(t, result); err == nil {
					t.Fatal("write unexpectedly succeeded without a peer read")
				}
			}
		})
	}
}

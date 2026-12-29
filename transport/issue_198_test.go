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
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

import (
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

import (
	logutil "github.com/AlexStocks/getty/util"
)

func TestWriteBytesLargePayloadCountsOnePackage(t *testing.T) {
	c1, c2 := net.Pipe()
	defer func() { _ = c1.Close() }()
	defer func() { _ = c2.Close() }()

	go func() {
		_, _ = io.Copy(io.Discard, c2)
	}()

	ss := newTCPSession(c1, nil).(*session)

	// 40 KiB (> maxPacketLen 16 KiB) requires 3 chunks on TCP.
	payload1 := make([]byte, 40*1024)
	n, err := ss.WriteBytes(payload1)
	require.NoError(t, err)
	assert.Equal(t, len(payload1), n)
	assert.Equal(t, uint64(1), ss.gettyConn().writePkgNum.Load())
	assert.Equal(t, uint64(len(payload1)), ss.gettyConn().writeBytes.Load())

	// 32 KiB (2 * maxPacketLen: 1 chunk in loop + 1 final chunk) still counts as 1 package.
	payload2 := make([]byte, 2*maxPacketLen)
	n, err = ss.WriteBytes(payload2)
	require.NoError(t, err)
	assert.Equal(t, len(payload2), n)
	assert.Equal(t, uint64(2), ss.gettyConn().writePkgNum.Load())
	assert.Equal(t, uint64(len(payload1)+len(payload2)), ss.gettyConn().writeBytes.Load())
}

func TestWriteBytesLargePayloadPartialFailureCounters(t *testing.T) {
	c1, c2 := net.Pipe()
	defer func() { _ = c1.Close() }()

	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		buf := make([]byte, maxPacketLen)
		_, _ = io.ReadFull(c2, buf)
		_ = c2.Close()
	}()

	ss := newTCPSession(c1, nil).(*session)

	// 40 KiB requires 3 chunks: chunk 1 (16 KiB) succeeds, then the peer closes
	// so chunk 2 fails. writeBytes records the bytes written by the completed
	// chunk, while writePkgNum stays 0 because the logical package did not finish.
	payload := make([]byte, 40*1024)
	n, err := ss.WriteBytes(payload)
	<-readerDone

	require.Error(t, err)
	assert.Equal(t, maxPacketLen, n)
	assert.True(t, ss.IsClosed())
	assert.Equal(t, uint64(maxPacketLen), ss.gettyConn().writeBytes.Load())
	assert.Equal(t, uint64(0), ss.gettyConn().writePkgNum.Load())
}

func TestWSUpgradeFailureLogOmitsRequestSecrets(t *testing.T) {
	capture := &logLineRecorder{}
	prev := logutil.GetLogger()
	logutil.SetLogger(capture)
	defer logutil.SetLogger(prev)

	srv := newServer(WS_SERVER, WithWebsocketServerPath("/ws-health/"))
	defer srv.Close()
	handler := newWSHandler(srv, func(Session) error {
		t.Fatal("an invalid upgrade must not start a session")
		return nil
	})
	handler.HandleFunc("/ws-health/", handler.serveWSRequest)

	transport, peer := net.Pipe()
	t.Cleanup(func() { _ = transport.Close(); _ = peer.Close() })
	req := httptest.NewRequest(http.MethodGet, "http://example.com/ws-health/%0aFAKE", nil)
	req = req.WithContext(context.WithValue(req.Context(), wsServerConnKey{}, transport))
	req.RemoteAddr = "192.0.2.10:54321"
	req.Header.Set("Authorization", "Bearer super-secret-token")
	req.Header.Set("Cookie", "session=secret-cookie-value")

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Empty(t, srv.wsConns, "failed upgrade must unregister the connection")
	assert.True(t, capture.contains("192.0.2.10:54321"), "expected RemoteAddr in log: %v", capture.snapshot())
	assert.True(t, capture.contains(`path:"/ws-health/\nFAKE"`), "expected escaped URL path in log: %v", capture.snapshot())
	assert.False(t, capture.contains("\nFAKE"), "raw newline injected into log: %v", capture.snapshot())
	assert.False(t, capture.contains("super-secret-token"), "Authorization header leaked in log: %v", capture.snapshot())
	assert.False(t, capture.contains("secret-cookie-value"), "Cookie header leaked in log: %v", capture.snapshot())
}

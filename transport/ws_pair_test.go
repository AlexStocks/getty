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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

import (
	"github.com/gorilla/websocket"
)

func newWSTestConnPair(t testing.TB) (server, client *websocket.Conn) {
	t.Helper()
	return dialWSTestPair(t, websocket.Dialer{})
}

func newCompressedWSTestConnPair(t testing.TB) (server, client *websocket.Conn) {
	t.Helper()
	return dialWSTestPair(t, websocket.Dialer{EnableCompression: true})
}

// dialWSTestPair owns the local HTTP server and both upgraded connections.
// Pass the dialer by value so individual tests can gate writes or negotiate
// compression without changing the process-wide default dialer.
func dialWSTestPair(t testing.TB, dialer websocket.Dialer) (server, client *websocket.Conn) {
	t.Helper()
	const timeout = 5 * time.Second
	dialer.HandshakeTimeout = timeout
	upgrader := websocket.Upgrader{EnableCompression: dialer.EnableCompression}
	accepted := make(chan *websocket.Conn)
	done := make(chan struct{})
	defer close(done)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return // Dial reports a failed upgrade.
		}
		// HTTP no longer owns the socket after Upgrade. If dialing or
		// handoff fails, the handler is responsible for closing it.
		select {
		case accepted <- conn:
		case <-done:
			_ = conn.Close()
		}
	}))
	t.Cleanup(srv.Close)
	client, resp, err := dialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		t.Fatalf("dial test websocket: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	select {
	case server = <-accepted:
		t.Cleanup(func() { _ = server.Close() })
	case <-time.After(timeout):
		t.Fatal("test server did not hand over the upgraded websocket")
	}
	return server, client
}

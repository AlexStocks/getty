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
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestMissingSessionConfig(t *testing.T) {
	for _, missing := range []string{"listener", "writer", "both"} {
		t.Run(missing, func(t *testing.T) {
			srv := newServer(TCP_SERVER)
			defer srv.Close()
			s := newTCPSession(&eofDataNetConn{}, srv).(*session)
			closed := make(chan struct{})
			listener := &budgetListener{}
			err := srv.initSession(func(ss Session) error {
				ss.AddCloseCallback("config", "cleanup", func() { close(closed) })
				if missing == "listener" {
					ss.SetWriter(&PackageHandler{})
				}
				if missing == "writer" {
					ss.SetEventListener(listener)
				}
				return nil
			}, s)
			if err == nil || (missing != "both" && !strings.Contains(err.Error(), missing+"=false")) {
				t.Fatalf("missing %s: %v", missing, err)
			}
			waitForReset(t, closed)
			if !s.IsClosed() || s.Conn() != nil || listener.opens.Load() != 0 {
				t.Fatal("invalid session not rejected before OnOpen")
			}
			if err := <-s.ResetAsync(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestMissingClientConfigConsumesAttempts(t *testing.T) {
	c := budgetClient(t, 2)
	var calls atomic.Int32
	c.RunEventLoop(func(Session) error { calls.Add(1); return nil })
	if calls.Load() != 2 || c.sessionNum() != 0 {
		t.Fatalf("attempts=%d pool=%d", calls.Load(), c.sessionNum())
	}
}

func TestMissingUDPConfigStopsEndpoint(t *testing.T) {
	srv := newServer(UDP_ENDPOINT, WithLocalAddress("127.0.0.1:0"))
	defer srv.Close()
	srv.RunEventLoop(func(Session) error { return nil })
	select {
	case <-srv.done:
	case <-time.After(5 * time.Second):
		t.Fatal("UDP endpoint still running")
	}
	srv.Close()
	if _, _, err := srv.PacketConn().ReadFrom(make([]byte, 1)); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("expected closed socket, got %v", err)
	}
}

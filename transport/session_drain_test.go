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
	"io"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"
)

import (
	gxsync "github.com/dubbogo/gost/sync"
)

import (
	lc "github.com/AlexStocks/getty/transport/internal/lifecycle"
)

type drainListener struct {
	recordingEventListener
	message func(Session, string)
	events  chan string
}

func (l *drainListener) OnMessage(s Session, v any) {
	if l.message != nil {
		l.message(s, v.(string))
	}
	l.events <- v.(string)
}

func (l *drainListener) OnClose(Session) { l.events <- "close" }

func (l *drainListener) expect(t *testing.T, want string) {
	t.Helper()
	select {
	case got := <-l.events:
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("waiting for %q", want)
	}
}

// Keep the worker busy until the reader has observed FIN. The queue has
// room for every message, so AddTaskAlways never falls back to a goroutine.
func blockedDrainPool(t *testing.T) (gxsync.GenericTaskPool, func()) {
	t.Helper()
	pool := gxsync.NewTaskPool(gxsync.WithTaskPoolTaskPoolSize(1), gxsync.WithTaskPoolTaskQueueNumber(1), gxsync.WithTaskPoolTaskQueueLength(8))
	entered, gate := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	pool.AddTask(func() { close(entered); <-gate })
	<-entered
	t.Cleanup(func() { release(); pool.Close() })
	return pool, release
}

func startDrainReader(t *testing.T, s *session, l *drainListener) {
	t.Helper()
	s.SetReader(partialFrameReader{5})
	s.SetEventListener(l)
	s.SetWaitTime(time.Minute)
	if !s.lifecycle.BeginOpen() || !s.lifecycle.Activate() {
		t.Fatal("activation failed")
	}
	s.grNum.Add(1)
	s.grWG.Go(s.handlePackage)
	deadline := time.Now().Add(3 * time.Second)
	for s.lifecycle.State() != lc.Draining {
		if s.lifecycle.Stopped() || time.Now().After(deadline) {
			t.Fatalf("expected draining, state=%v", s.lifecycle.State())
		}
		runtime.Gosched()
	}
}

func TestDrainRealFIN(t *testing.T) {
	pool, release := blockedDrainPool(t)
	peer, local := newTCPConnPair(t)
	conn := peer.conn.(*net.TCPConn)
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("final")); err != nil {
		t.Fatal(err)
	}
	if err := conn.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	s := newSession(newServer(TCP_SERVER, WithServerTaskPool(pool)), local)
	l := &drainListener{events: make(chan string, 4), message: func(ss Session, msg string) {
		if _, err := ss.WriteBytes([]byte(msg)); err != nil {
			t.Error(err)
		}
	}}
	startDrainReader(t, s, l)
	if err := heartbeat(0, time.Time{}, &heartbeatContext{session: s, lifecycle: s.lifecycle}); err != ErrSessionClosed {
		t.Error("heartbeat accepted after FIN")
	}
	release()
	l.expect(t, "final")
	l.expect(t, "close")
	reply, err := io.ReadAll(conn)
	if err != nil || string(reply) != "final" {
		t.Fatalf("reply %q: %v", reply, err)
	}
	if err := <-s.ResetAsync(); err != nil {
		t.Fatal(err)
	}
}

func TestDrainCancellation(t *testing.T) {
	for _, mode := range []string{"close", "reset", "pruned-client", "complete"} {
		t.Run(mode, func(t *testing.T) {
			pool, release := blockedDrainPool(t)
			c := newClient(TCP_CLIENT, WithServerAddress("127.0.0.1:1"), WithConnectionNumber(1), WithClientTaskPool(pool))
			defer c.Close()
			s := newTCPSession(&eofDataNetConn{data: []byte("firstfinal")}, c).(*session)
			l := &drainListener{events: make(chan string, 5)}
			c.ssMap[s] = struct{}{}
			startDrainReader(t, s, l)
			switch mode {
			case "close":
				s.Close()
			case "reset":
				s.Reset()
			case "pruned-client":
				if c.sessionNum() != 0 {
					t.Fatal("draining session took an active slot")
				}
				c.Close()
			case "complete":
				release()
				l.expect(t, "first")
				l.expect(t, "final")
			}
			l.expect(t, "close")
			if mode != "reset" {
				if err := <-s.ResetAsync(); err != nil {
					t.Fatal(err)
				}
			}
			s.SetEventListener(l)
			tail := make(chan struct{})
			pool.AddTask(func() { close(tail) })
			release()
			<-tail
			select {
			case v := <-l.events:
				t.Fatalf("late event %q", v)
			default:
			}
		})
	}
}

func TestDrainResetFromMessage(t *testing.T) {
	pool, release := blockedDrainPool(t)
	s := newTCPSession(&eofDataNetConn{data: []byte("final")}, newServer(TCP_SERVER, WithServerTaskPool(pool))).(*session)
	gate := make(chan struct{})
	finish := sync.OnceFunc(func() { close(gate) })
	defer finish()
	result := make(chan (<-chan error), 1)
	l := &drainListener{events: make(chan string, 4), message: func(ss Session, _ string) {
		ss.Reset()
		result <- ss.(AsyncResetter).ResetAsync()
		<-gate
	}}
	startDrainReader(t, s, l)
	release()
	l.expect(t, "close")
	done := <-result
	select {
	case <-done:
		t.Fatal("reset passed active callback")
	default:
	}
	finish()
	l.expect(t, "final")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if s.lifecycle.State() != lc.Detached {
		t.Fatal("not detached")
	}
}

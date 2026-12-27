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
	"sync/atomic"
	"testing"
	"time"
)

import (
	log "github.com/AlexStocks/getty/util"
)

type budgetListener struct {
	recordingEventListener
	opens atomic.Int32
	mode  string
}

var errOpenRejected = errors.New("rejected during open")

func (l *budgetListener) OnOpen(s Session) error {
	l.opens.Add(1)
	switch l.mode {
	case "panic":
		panic(errOpenRejected)
	case "close":
		s.Close()
		return nil
	default:
		return errOpenRejected
	}
}
func (l *budgetListener) configure(s Session) error {
	s.SetEventListener(l)
	s.SetPkgHandler(&PackageHandler{})
	return nil
}

func budgetClient(t testing.TB, attempts int) *client {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	c := newClient(TCP_CLIENT, WithServerAddress(ln.Addr().String()), WithConnectionNumber(1), WithReconnectInterval(int(time.Millisecond)), WithReconnectAttempts(attempts))
	t.Cleanup(c.Close)
	return c
}

func TestOpenFailureUsesAttemptBudget(t *testing.T) {
	const attempts = 2
	for _, mode := range []string{"error", "panic", "close"} {
		t.Run(mode, func(t *testing.T) {
			c := budgetClient(t, attempts)
			l := &budgetListener{mode: mode}
			done := make(chan struct{})
			go func() {
				c.RunEventLoop(func(s Session) error {
					// Stop a broken reconnect loop on its first excess attempt.
					if l.opens.Load() >= attempts {
						c.Close()
						return errOpenRejected
					}
					return l.configure(s)
				})
				close(done)
			}()
			select {
			case <-done:
				if c.IsClosed() || l.opens.Load() != attempts || c.sessionNum() != 0 {
					t.Fatalf("opens=%d exceeded budget=%v pool=%d", l.opens.Load(), c.IsClosed(), c.sessionNum())
				}
			case <-time.After(3 * time.Second):
				t.Fatal("RunEventLoop did not return")
			}
		})
	}
}

// Measure one rejected connection during a running pass. Count secondary
// reconnect requests independently of network and scheduler timing.
func BenchmarkRejectedOpen(b *testing.B) {
	level := log.GetLoggerLevel()
	if err := log.SetLoggerLevel(log.LoggerLevelFatal); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := log.SetLoggerLevel(level); err != nil {
			b.Error(err)
		}
	})
	c := budgetClient(b, 1)
	l := &budgetListener{}
	c.newSession = l.configure
	c.reconnectDone = make(chan struct{})
	var extra int
	b.ReportAllocs()
	for b.Loop() {
		if c.connect() {
			b.Fatal("admitted rejected connection")
		}
		c.Lock()
		if c.reconnectPending {
			extra++
		}
		c.reconnectPending = false
		c.Unlock()
	}
	if int(l.opens.Load()) != b.N {
		b.Fatal("dial failed before OnOpen")
	}
	b.ReportMetric(float64(extra)/float64(b.N), "requeues/op")
}

func TestPendingAdmissionPreservesFIN(t *testing.T) {
	pool, release := blockedDrainPool(t)
	c := newClient(TCP_CLIENT, WithServerAddress("127.0.0.1:1"), WithConnectionNumber(1), WithClientTaskPool(pool))
	defer c.Close()
	s := newTCPSession(&eofDataNetConn{data: []byte("firstfinal")}, c).(*session)
	s.pendingAdmission = true
	s.SetAttribute(sessionClientKey, c)
	s.SetAttribute(ignoreReconnectKey, false)
	l := &drainListener{events: make(chan string, 3)}
	startDrainReader(t, s, l)
	if c.registerCandidate(s) {
		t.Fatal("admitted draining session")
	}
	release()
	l.expect(t, "first")
	l.expect(t, "final")
	l.expect(t, "close")
	if err := <-s.ResetAsync(); err != nil {
		t.Fatal(err)
	}
}

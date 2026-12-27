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
	"fmt"
	"testing"
	"time"
)

func poolCandidate(c *client) *session {
	s := newTCPSession(&eofDataNetConn{}, c).(*session)
	s.lifecycle.BeginOpen()
	s.lifecycle.Activate()
	s.pendingAdmission = true
	return s
}

// Exercise both capacity decisions and the final full check. Exclude
// dialing, callbacks and object creation from this pool maintenance cost.
func BenchmarkPoolFillChecks(b *testing.B) {
	for _, n := range []int{64, 128, 256, 512} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			c := newClient(TCP_CLIENT, WithServerAddress("127.0.0.1:1"), WithConnectionNumber(n))
			sessions := make([]*session, n)
			for i := range sessions {
				sessions[i] = poolCandidate(c)
			}
			b.ReportAllocs()
			for b.Loop() {
				clear(c.ssMap)
				for _, s := range sessions {
					s.pendingAdmission = true
					if c.poolFull() || !c.registerCandidate(s) {
						b.Fatal("rejected free slot")
					}
				}
				if !c.poolFull() {
					b.Fatal("missed full pool")
				}
			}
		})
	}
}

func TestPoolFillDoesNotLockExistingSessions(t *testing.T) {
	c := newClient(TCP_CLIENT, WithServerAddress("127.0.0.1:1"), WithConnectionNumber(3))
	existing := poolCandidate(c)
	if !c.registerCandidate(existing) {
		t.Fatal("first admission failed")
	}
	candidate := poolCandidate(c)
	existing.lock.Lock()
	defer existing.lock.Unlock()
	result := make(chan bool, 1)
	go func() { result <- !c.poolFull() && c.registerCandidate(candidate) }()
	select {
	case ok := <-result:
		if !ok {
			t.Fatal("missed available slot")
		}
	case <-time.After(time.Second):
		t.Fatal("capacity check blocked on unrelated session")
	}
}

func TestPoolFillReclaimsStaleSlotAtCapacity(t *testing.T) {
	c := newClient(TCP_CLIENT, WithServerAddress("127.0.0.1:1"), WithConnectionNumber(2))
	old := closeClientPoolSession(t, c, true)
	if c.poolFull() || !c.registerCandidate(poolCandidate(c)) {
		t.Fatal("missed free slot")
	}
	if c.poolFull() || !c.registerCandidate(poolCandidate(c)) || !c.poolFull() {
		t.Fatal("stale slot counted toward capacity")
	}
	if _, ok := c.ssMap[old]; ok || len(c.ssMap) != 2 {
		t.Fatal("retained detached session")
	}
}

func TestUnderfilledPoolCloseSkipsDetachedSession(t *testing.T) {
	c := newClient(TCP_CLIENT, WithServerAddress("127.0.0.1:1"), WithConnectionNumber(3))
	old := closeClientPoolSession(t, c, true)
	live := poolCandidate(c)
	if !c.registerCandidate(live) {
		t.Fatal("missed free slot")
	}
	c.Close()
	if old.IsClosed() {
		t.Fatal("client closed the replacement generation")
	}
	if !live.IsClosed() {
		t.Fatal("client left active session open")
	}
}

// ResetAsync closes admission before its worker reaches stop.
func TestPoolCloseJoinsClosingGeneration(t *testing.T) {
	c := newClient(TCP_CLIENT, WithServerAddress("127.0.0.1:1"), WithConnectionNumber(3))
	s := poolCandidate(c)
	if !c.registerCandidate(s) {
		t.Fatal("missed free slot")
	}
	s.lifecycle.BeginClose()
	c.Close()
	if !s.IsClosed() {
		t.Fatal("client returned before closing member's done channel")
	}
}

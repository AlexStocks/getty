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
	"testing"
	"time"
)

func BenchmarkContract(b *testing.B) {
	s := newTCPSession(&eofDataNetConn{}, newServer(TCP_SERVER)).(*session)
	s.SetEventListener(&resetContractListener{})
	s.SetReader(wholeFrameReader{})
	b.Run("Dispatch", func(b *testing.B) {
		for b.Loop() {
			s.addTask("a")
		}
	})
	b.Run("Reader", func(b *testing.B) {
		data := []byte("message")
		for b.Loop() {
			s.readPackage(data)
		}
	})
	b.Run("BusyTick", func(b *testing.B) {
		ctx := &heartbeatContext{session: s, lifecycle: s.lifecycle}
		ctx.running.Store(true)
		for b.Loop() {
			_ = heartbeat(0, time.Time{}, ctx)
		}
	})
	b.Run("ReconnectJoined", func(b *testing.B) {
		c := &client{reconnectDone: make(chan struct{})}
		for b.Loop() {
			c.runReconnect()
		}
	})
	b.Run("EmptyStop", func(b *testing.B) {
		for b.Loop() {
			ss := newTCPSession(&eofDataNetConn{}, nil).(*session)
			ss.stop()
			ss.lifecycle.Wait()
		}
	})
	b.Run("Attribute", func(b *testing.B) {
		for b.Loop() {
			s.SetAttribute("key", 1)
			s.GetAttribute("key")
			s.RemoveAttribute("key")
		}
	})
	b.Run("SmallBatch", func(b *testing.B) {
		c := s.Connection.(*gettyTCPConn)
		var batch any = [][]byte{{1}, {2}}
		for b.Loop() {
			if _, _, err := c.writePackage(batch, c.conn, false); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("MixedBatch", func(b *testing.B) {
		c := s.Connection.(*gettyTCPConn)
		var small any = [][]byte{{1}, {2}}
		var large any = make([][]byte, 4096)
		for b.Loop() {
			if _, _, err := c.writePackage(large, c.conn, false); err != nil {
				b.Fatal(err)
			}
			for range 64 {
				if _, _, err := c.writePackage(small, c.conn, false); err != nil {
					b.Fatal(err)
				}
			}
		}
	})
}

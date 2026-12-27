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
	"math"
	"strings"
	"testing"
)

import (
	log "github.com/AlexStocks/getty/util"
)

func TestSessionStatCounterBoundary(t *testing.T) {
	s := newTCPSession(&eofDataNetConn{data: []byte("ab")}, newServer(TCP_SERVER)).(*session)
	c := s.Connection.(*gettyTCPConn)
	c.readBytes.Store(math.MaxUint32)
	c.writeBytes.Store(math.MaxUint32)
	c.readPkgNum.Store(math.MaxUint32)
	c.writePkgNum.Store(math.MaxUint32)

	if n, err := s.Send([]byte("abc")); n != 3 || err != nil {
		t.Fatalf("send = %d, %v", n, err)
	}
	// The final read may return both payload and EOF.
	if n, _ := c.recv(make([]byte, 2)); n != 2 {
		t.Fatalf("read = %d", n)
	}
	c.IncReadPkgNum()
	const want = "Read Bytes: 4294967297, Write Bytes: 4294967298, Read Pkgs: 4294967296, Write Pkgs: 4294967296"
	if got := s.Stat(); !strings.HasSuffix(got, want) {
		t.Fatalf("Stat() = %s, want suffix %s", got, want)
	}
}

func BenchmarkSessionStatAccounting(b *testing.B) {
	prev, level := log.GetLogger(), log.GetLoggerLevel()
	if err := log.SetLoggerLevel(log.LoggerLevelWarn); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := log.SetLoggerLevel(level); err != nil {
			b.Error(err)
		}
		log.SetLogger(prev)
	})
	s := newTCPSession(&eofDataNetConn{}, newServer(TCP_SERVER))
	var payload any = make([]byte, 1024)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := s.Send(payload); err != nil {
			b.Fatal(err)
		}
	}
}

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
	"runtime"
	"testing"
)

import (
	log "github.com/AlexStocks/getty/util"
)

func TestTCPBatchPartialWriteLeavesCallerIntact(t *testing.T) {
	c := newGettyTCPConn(&partialWriteNetConn{prefix: 2})
	p := [][]byte{[]byte("first"), []byte("second")}
	for i := 0; i < 2; i++ {
		if n, err := c.Send(p); n != 2 || err == nil {
			t.Fatalf("Send = %d, %v", n, err)
		}
		if string(p[0]) != "first" || string(p[1]) != "second" {
			t.Fatalf("batch consumed: %q", p)
		}
	}
}

// Run with -cpu=1 to favor reuse of the same sync.Pool entry.
func BenchmarkTCPBatchAfterWarmup(b *testing.B) {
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
	for _, size := range []int{2, 1024, 16384, 65536} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			runtime.GC()
			runtime.GC()
			c := newGettyTCPConn(&eofDataNetConn{})
			warm := make([][]byte, size)
			one := []byte{1}
			for i := range warm {
				warm[i] = one
			}
			if n, err := c.Send(warm); err != nil || n != size {
				b.Fatal(n, err)
			}
			var pair any = warm[:2]
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if n, err := c.Send(pair); err != nil || n != 2 {
					b.Fatal(n, err)
				}
			}
		})
	}
}

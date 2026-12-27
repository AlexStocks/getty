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
	"io"
	"runtime"
	"testing"
)

import (
	log "github.com/AlexStocks/getty/util"
)

type batchPrefixConn struct {
	eofDataNetConn
	prefix int
}

func (c *batchPrefixConn) Write(p []byte) (int, error) {
	return min(len(p), c.prefix), io.ErrShortWrite
}

func TestTCPBatchPartialWriteLeavesCallerIntact(t *testing.T) {
	c := newGettyTCPConn(&batchPrefixConn{prefix: 2})
	p := [][]byte{[]byte("first"), []byte("second")}

	if n, err := c.Send(p); n != 2 || err == nil {
		t.Fatalf("Send = %d, %v", n, err)
	}
	if string(p[0]) != "first" || string(p[1]) != "second" {
		t.Fatalf("batch consumed: %q", p)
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

// Inspect the exact slice returned by each write. A sync.Pool.Get may give
// the test a different entry, especially with the race detector enabled.
func TestRawBatchRestoresScratchAfterPartialFailure(t *testing.T) {
	scratch := make([][]byte, 0, 8)
	slots := scratch[:cap(scratch)]
	p := [][]byte{[]byte("abc"), []byte("def"), []byte("ghi")}
	for _, prefix := range []int{1, 3} {
		n, err := writeRawBatch(&batchPrefixConn{prefix: prefix}, &scratch, p)
		if err == nil || n != int64(prefix) {
			t.Fatalf("partial write = %d, %v", n, err)
		}
		if len(scratch) != 0 || cap(scratch) != len(slots) || &scratch[:1][0] != &slots[0] {
			t.Fatal("scratch did not return to its original start")
		}
		for i, slot := range slots {
			if slot != nil {
				t.Fatalf("slot %d retained payload", i)
			}
		}
	}
	if n, err := writeRawBatch(&eofDataNetConn{}, &scratch, p[:1]); n != 3 || err != nil || slots[0] != nil {
		t.Fatalf("reuse = %d, %v, slot = %q", n, err, slots[0])
	}
}

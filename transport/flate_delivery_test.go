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
	"bytes"
	"compress/flate"
	"math/rand"
	"testing"
	"time"
)

type repeatingFlateConn struct {
	eofDataNetConn
	data []byte
	off  int
}

func (c *repeatingFlateConn) Read(p []byte) (int, error) {
	n := copy(p, c.data[c.off:])
	c.off = (c.off + n) % len(c.data)
	return n, nil
}

func BenchmarkFlateDelivery(b *testing.B) {
	payload := make([]byte, 16<<10)
	rng := rand.New(rand.NewSource(1))
	for i := range payload {
		payload[i] = byte('a' + rng.Intn(16))
	}
	var wire bytes.Buffer
	w, err := flate.NewWriter(&wire, flate.DefaultCompression)
	if err != nil {
		b.Fatal(err)
	}
	if _, err = w.Write(payload); err != nil {
		b.Fatal(err)
	}
	if err = w.Flush(); err != nil {
		b.Fatal(err)
	}
	c := newGettyTCPConn(&repeatingFlateConn{data: wire.Bytes()})
	c.SetCompressType(CompressZip)
	dst := make([]byte, len(payload))
	b.SetBytes(int64(len(payload)))
	for b.Loop() {
		n, err := c.recv(dst)
		if err != nil || n != len(dst) || !bytes.Equal(dst, payload) {
			b.Fatal(n, err)
		}
	}
}

// A decoded block can end before the read-ahead buffer is exhausted.
// The last byte of the next block fragment must start a fresh stall window.
func TestCodecReadByteProgressAcrossBoundary(t *testing.T) {
	r := codecPollingReader{buf: []byte("abc"), end: 3}
	if _, err := r.ReadByte(); err != nil {
		t.Fatal(err)
	}
	r.boundary()
	if r.progress {
		t.Fatal("decoded block still marked in progress")
	}
	r.lastDelivery = time.Time{}
	for _, want := range []byte("bc") {
		if got, err := r.ReadByte(); err != nil || got != want {
			t.Fatal(got, err)
		}
	}
	if !r.progress || r.lastDelivery.IsZero() {
		t.Fatal("no stall window before next fill")
	}
	r.boundary()
	if r.progress {
		t.Fatal("idle poll would be classified as a stall")
	}
}

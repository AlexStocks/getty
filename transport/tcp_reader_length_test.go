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
	"strings"
	"testing"
)

type invalidLengthReader struct {
	length int
	calls  int
}

func (r *invalidLengthReader) Read(Session, []byte) (any, int, error) {
	r.calls++
	if r.calls > 1 {
		// Bound the regression test if the decoder loop reads the same byte again.
		return nil, 0, errTestReadFailure
	}
	return "frame", r.length, nil
}

type readerLengthEventListener struct {
	recordingEventListener
	errors []error
}

func (l *readerLengthEventListener) OnError(_ Session, err error) {
	l.errors = append(l.errors, err)
}

func TestTCPReaderRejectsInvalidPackageLength(t *testing.T) {
	for _, test := range []struct {
		name   string
		length int
	}{
		{name: "zero", length: 0},
		{name: "negative", length: -1},
		{name: "larger than buffer", length: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			conn := &eofDataNetConn{data: []byte("x")}
			ss := newTCPSession(conn, nil).(*session)
			reader := &invalidLengthReader{length: test.length}
			listener := &readerLengthEventListener{}
			ss.SetReader(reader)
			ss.SetEventListener(listener)
			ss.grNum.Add(1)

			ss.handlePackage()

			if reader.calls != 1 {
				t.Errorf("Reader calls = %d, want 1", reader.calls)
			}
			if len(listener.messages) != 0 {
				t.Errorf("OnMessage received %d packages, want 0", len(listener.messages))
			}
			if len(listener.errors) != 1 || !strings.Contains(listener.errors[0].Error(), "invalid package length") {
				t.Errorf("OnError calls = %v, want one invalid package length error", listener.errors)
			}
			if !ss.IsClosed() {
				t.Error("session remains open after decoder returned an invalid package length")
			}
			if conn.reads != 1 {
				t.Errorf("network reads = %d, want 1", conn.reads)
			}
		})
	}
}

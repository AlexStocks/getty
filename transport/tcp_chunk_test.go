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
	"testing"
	"time"
)

type chunkDeadlineConn struct {
	eofDataNetConn
	deadlineErr error
}

func (c *chunkDeadlineConn) SetWriteDeadline(time.Time) error { return c.deadlineErr }

func TestTCPInvalidSendStartsStreamAndPreservesDeadlineError(t *testing.T) {
	deadlineErr := errors.New("deadline rejected")
	c := newGettyTCPConn(&chunkDeadlineConn{deadlineErr: deadlineErr})
	c.SetWriteTimeout(time.Second)
	if _, err := c.Send(123); !errors.Is(err, deadlineErr) {
		t.Errorf("invalid Send returned %v, want deadline error", err)
	}
	if !c.streamStarted {
		t.Error("Send did not freeze compression settings")
	}
}

func TestTCPNilBatchAndSingleAccounting(t *testing.T) {
	c := newGettyTCPConn(&eofDataNetConn{})
	if _, err := c.Send([][]byte(nil)); err != nil || c.writePkgNum.Load() != 0 {
		t.Fatalf("nil batch: %v, packets %d", err, c.writePkgNum.Load())
	}
	if _, err := c.Send([]byte(nil)); err != nil || c.writePkgNum.Load() != 1 {
		t.Fatalf("nil single: %v, packets %d", err, c.writePkgNum.Load())
	}
}

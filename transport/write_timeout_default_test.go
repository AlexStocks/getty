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

func TestWriteTimeoutPreservesConcurrentDefault(t *testing.T) {
	for _, updated := range []time.Duration{3 * time.Second, 7 * time.Second} {
		c := &timeoutTestNetConn{entered: make(chan *timeoutTestCall, 1)}
		s := newTCPSession(c, nil).(*session)
		s.SetWriter(timeoutTestWriter{})
		c.owner = s.Connection.(*gettyTCPConn)
		done := make(chan error, 1)
		go func() { _, _, err := s.WritePkg("x", 3*time.Second); done <- err }()
		call := <-c.entered
		s.SetWriteTimeout(updated)
		during := s.WriteTimeout()
		close(call.release)
		waitForReset(t, done)
		if during != updated {
			t.Fatalf("concurrent default = %v, want %v", during, updated)
		}
		if call.observed != 3*time.Second || s.WriteTimeout() != updated {
			t.Fatalf("temporary %v default %v want %v", call.observed, s.WriteTimeout(), updated)
		}
	}
}

type stopDeadlineConn struct {
	*timeoutTestNetConn
	deadline time.Time
}

func (c *stopDeadlineConn) SetWriteDeadline(d time.Time) error { c.deadline = d; return nil }

func TestStopKeepsShortPacketTimeout(t *testing.T) {
	c := &stopDeadlineConn{timeoutTestNetConn: &timeoutTestNetConn{entered: make(chan *timeoutTestCall, 1)}}
	s := newTCPSession(c, nil).(*session)
	c.owner = s.Connection.(*gettyTCPConn)
	s.SetWriter(timeoutTestWriter{})
	s.SetWriteTimeout(time.Minute)
	done := make(chan error, 1)
	go func() { _, _, err := s.WritePkg("x", time.Second); done <- err }()
	call := <-c.entered
	s.Close()
	deadline := c.deadline
	close(call.release)
	waitForReset(t, done)
	if deadline.After(time.Now().Add(time.Second)) {
		t.Fatal("stop used the longer default for an in-flight packet")
	}
}

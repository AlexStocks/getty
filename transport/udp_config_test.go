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
	"testing"
)

// Cover Send racing with session publication and two setters racing before I/O.
func TestUDPConcurrentConfig(t *testing.T) {
	for _, tc := range []string{"SetSession", "SetCompressType"} {
		t.Run(tc, func(t *testing.T) {
			ln, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ln.Close() }()
			srv := newServer(UDP_ENDPOINT)
			defer srv.Close()
			s := newUDPSession(ln, srv)
			start := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer close(done)
				<-start
				for i := 0; i < 256; i++ {
					if tc == "SetSession" {
						s.SetSession(s)
					} else {
						s.SetCompressType(CompressNone)
					}
				}
			}()
			close(start)
			for i := 0; i < 256; i++ {
				if tc == "SetSession" {
					if _, err := s.Send(UDPContext{Pkg: []byte("test")}); !errors.Is(err, ErrNullPeerAddr) {
						t.Errorf("unexpected UDP endpoint result: %v", err)
						break
					}
				} else {
					s.SetCompressType(CompressNone)
				}
			}
			<-done
		})
	}
}
